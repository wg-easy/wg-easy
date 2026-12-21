import { createHash } from 'node:crypto';

import type {
  DataResponse,
  Intent,
  TerminalOutcome,
  PeerGrant,
} from './tunnelManager';
import type { Saved } from './tunnelSettings';

import type { Repositories } from '#db/store';

export type PeerIdentity = Pick<Saved['clients'][number], 'id' | 'publicKey'>;
export type Revocation = {
  kind: 'revoke';
  peers: PeerIdentity[];
  confirmed: boolean;
};

const publicKeyPattern = /^[A-Za-z0-9+/]{43}=$/;

// WireGuard accepts legacy base64 padding bits and ignores CR/LF.
function canonicalPeerKey(key: string) {
  const compact = key.replace(/[\r\n]/g, '');
  return publicKeyPattern.test(compact)
    ? Buffer.from(compact, 'base64').toString('base64')
    : key;
}

// Match network/access_proof.go. Invalid legacy text cannot be a device
// key, but it can occur in an old row being deleted.
function fingerprint(kind: 'removed' | 'peers', keys: string[]) {
  const valid = keys.filter((key) => publicKeyPattern.test(key));
  if (kind === 'peers' && valid.length !== keys.length) {
    return;
  }
  return createHash('sha256')
    .update(kind + '\n' + valid.sort().join('\n'))
    .digest('hex');
}

// Keep possible live keys across failed updates and manager reconnections.
// Deleted identities cannot be reconstructed from a later SQLite snapshot.
export class PeerAccess {
  private requested = new Map<number, string>();
  private previous = new Map<number, Set<string>>();
  private pending = new Map<number, Set<string>>();

  get removalPending() {
    return this.pending.size > 0;
  }

  // Freeze the exact identities. A later settings read can change which
  // keys are plausible for a client, even during the same intent.
  private targets(peers: PeerIdentity[]) {
    return peers.flatMap((peer) =>
      [...new Set(this.keys(peer))].map((publicKey) => ({
        id: peer.id,
        publicKey,
      }))
    );
  }

  // Persist before the edit commits. Defer in memory only after a failed
  // attempt, so the first grant read can still verify a key transfer.
  async record(tx: Repositories, peers: PeerIdentity[]) {
    const targets = this.targets(peers);
    await tx.peerWithdrawals.record(targets);
    return targets;
  }

  defer(peers: PeerIdentity[]) {
    for (const { id, publicKey } of peers) {
      const keys = this.pending.get(id) ?? new Set<string>();
      keys.add(publicKey);
      this.pending.set(id, keys);
    }
  }

  // An explicit grant supersedes only this client's current key. An
  // earlier rotation may still be disputed by a different owner.
  regranted(clients: Saved['clients']) {
    return clients.flatMap(({ id, publicKey, enabled }) => {
      const key = canonicalPeerKey(publicKey);
      return enabled && this.pending.get(id)?.has(key)
        ? [{ id, publicKey: key }]
        : [];
    });
  }

  release(peers: PeerIdentity[]) {
    for (const { id, publicKey } of peers) {
      const keys = this.pending.get(id);
      keys?.delete(publicKey);
      if (!keys?.size) {
        this.pending.delete(id);
      }
    }
  }

  // Maintenance retries every deferred identity, including deleted rows,
  // even when new expirations turn the pass into a revoke request.
  maintenanceTargets(expired: PeerIdentity[] = []) {
    return [
      ...this.pending
        .entries()
        .flatMap(([id, keys]) =>
          [...keys].map((publicKey) => ({ id, publicKey }))
        ),
      ...this.targets(expired),
    ];
  }

  // An old key can now serve a different, active client. A fresh peer-set
  // proof can resolve that transfer before expiry targets the old owner.
  transferCandidates(expired: PeerIdentity[]) {
    if (!this.previous.size || this.removalPending) {
      return;
    }
    const current = new Map(
      expired.map(({ id, publicKey }) => [id, canonicalPeerKey(publicKey)])
    );
    const earlier = this.targets(expired).filter(
      ({ id, publicKey }) => current.get(id) !== publicKey
    );
    const keys = new Set(earlier.map(({ publicKey }) => publicKey));
    if (
      this.requested
        .entries()
        .some(([id, key]) => !current.has(id) && keys.has(key))
    ) {
      return earlier;
    }
  }

  private keys({ id, publicKey }: PeerIdentity) {
    const requested = this.requested.get(id);
    return [
      canonicalPeerKey(publicKey),
      ...(requested ? [requested] : []),
      ...(this.previous.get(id) ?? []),
      ...(this.pending.get(id) ?? []),
    ];
  }

  pendingTransfer() {
    if (!this.removalPending) {
      return;
    }
    const keys = new Map<string, Set<number>>();
    for (const [id, pending] of this.pending) {
      for (const key of pending) {
        const owners = keys.get(key) ?? new Set<number>();
        owners.add(id);
        keys.set(key, owners);
      }
    }
    return ({ id, publicKey }: PeerIdentity) => {
      const owners = keys.get(canonicalPeerKey(publicKey));
      return !!owners && (owners.size > 1 || !owners.has(id));
    };
  }

  private remember(clients: PeerGrant[]) {
    const next = new Map(
      clients.map(({ id, publicKey }) => [id, canonicalPeerKey(publicKey)])
    );
    for (const [id, key] of this.requested) {
      if (next.get(id) !== key) {
        const keys = this.previous.get(id) ?? new Set<string>();
        keys.add(key);
        this.previous.set(id, keys);
      }
    }
    this.requested = next;
    // A rotation or transfer can expire before it reaches the device.
    // Only the manager can check which assignment actually took effect.
    for (const client of clients) {
      const previous = this.previous.get(client.id);
      if (client.grantExpiresAt && previous?.size) {
        client.previousPublicKeys = [...previous];
      }
    }
    return [...next.values()];
  }

  // Capture the exact targets before sending an intent. Subsequent data
  // requests can change the set of possible live keys during that intent.
  begin(
    intent:
      | Revocation
      | { kind: Exclude<Intent, 'revoke'>; transfers?: PeerIdentity[] }
  ) {
    const targets =
      intent.kind === 'revoke'
        ? intent.peers
        : intent.kind === 'maintain'
          ? this.maintenanceTargets()
          : [];
    const revokedKeys = targets.length
      ? [...new Set(targets.map(({ publicKey }) => publicKey))]
      : undefined;
    const removed = revokedKeys && fingerprint('removed', revokedKeys);
    let peers: string[] | undefined;
    return {
      revokedKeys,
      sent: (data: DataResponse) => {
        if ('grants' in data) {
          // Fallback grants can omit a conflicting assignment. A retry must
          // still check the targeted removal before accepting that transfer.
          const keys = this.remember(data.grants.clients);
          peers = this.removalPending ? undefined : keys;
        } else if ('serving' in data) {
          peers = this.remember(data.serving.clients);
        } else if ('cold' in data) {
          peers = this.remember(data.cold.clients);
        } else if ('replacement' in data) {
          peers = this.remember(data.replacement.clients);
        }
      },
      finish: async (
        withdrawals: Repositories['peerWithdrawals'],
        outcome: TerminalOutcome,
        success: boolean
      ) => {
        const proof = outcome.accessProof;
        if (
          !outcome.accessConfirmed ||
          outcome.generation === 'unknown' ||
          !proof
        ) {
          return;
        }
        if (proof.kind === 'removed') {
          // A route or export error does not invalidate a verified removal.
          if (!removed || proof.fingerprint !== removed) {
            return;
          }
          await withdrawals.clear(targets);
          this.release(targets);
          for (const { id, publicKey } of targets) {
            this.previous.get(id)?.delete(publicKey);
            if (this.requested.get(id) === publicKey) {
              this.requested.delete(id);
            }
          }
          if (intent.kind === 'revoke') {
            intent.confirmed = true;
          }
          return;
        }
        if (
          success &&
          !revokedKeys &&
          intent.kind !== 'revoke' &&
          peers &&
          outcome.generation !== 'absent' &&
          proof.fingerprint === fingerprint('peers', peers)
        ) {
          await withdrawals.clear(
            intent.transfers ?? this.maintenanceTargets()
          );
          this.previous.clear();
          this.pending.clear();
        }
      },
    };
  }
}
