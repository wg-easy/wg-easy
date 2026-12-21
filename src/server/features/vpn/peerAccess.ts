import { createHash } from 'node:crypto';

import type {
  DataResponse,
  Intent,
  LifecycleOutcome,
  PeerGrant,
} from './tunnelManager';
import type { Saved } from './tunnelSettings';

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
  private pending = new Map<number, PeerIdentity>();

  get removalPending() {
    return this.pending.size > 0;
  }

  defer(peers: PeerIdentity[]) {
    for (const { id, publicKey } of peers) {
      this.pending.set(id, { id, publicKey });
    }
  }

  // Maintenance retries every deferred identity, including deleted rows,
  // even when new expirations turn the pass into a revoke request.
  maintenanceTargets(expired: PeerIdentity[] = []) {
    return [...this.pending.values(), ...expired];
  }

  // An old key can now serve a different, active client. A fresh peer-set
  // proof can resolve that transfer before expiry targets the old owner.
  needsTransferSync(expired: PeerIdentity[]) {
    if (!this.previous.size || this.removalPending) {
      return false;
    }
    const ids = new Set(expired.map(({ id }) => id));
    const earlier = new Set<string>();
    for (const id of ids) {
      for (const key of this.previous.get(id) ?? []) {
        earlier.add(key);
      }
    }
    return this.requested
      .entries()
      .some(([id, key]) => !ids.has(id) && earlier.has(key));
  }

  private keys({ id, publicKey }: PeerIdentity) {
    const requested = this.requested.get(id);
    return [
      canonicalPeerKey(publicKey),
      ...(requested ? [requested] : []),
      ...(this.previous.get(id) ?? []),
    ];
  }

  pendingTransfer() {
    if (!this.removalPending) {
      return;
    }
    const keys = new Map<string, Set<number>>();
    for (const peer of this.pending.values()) {
      for (const key of this.keys(peer)) {
        const owners = keys.get(key) ?? new Set<number>();
        owners.add(peer.id);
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
    // Explicit re-enable supersedes a pending removal even on a failed
    // write. Keep rotation history until a verified response arrives.
    for (const id of this.pending.keys()) {
      if (next.has(id)) {
        this.pending.delete(id);
      }
    }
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
  begin(intent: Revocation | { kind: Exclude<Intent, 'revoke'> }) {
    const targets =
      intent.kind === 'revoke'
        ? intent.peers
        : intent.kind === 'maintain'
          ? this.maintenanceTargets()
          : [];
    const revokedKeys = targets.length
      ? [...new Set(targets.flatMap((peer) => this.keys(peer)))]
      : undefined;
    const removed = revokedKeys && fingerprint('removed', revokedKeys);
    const targetIds = targets.map((target) => target.id);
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
      finish: (outcome: LifecycleOutcome | undefined, success: boolean) => {
        const proof = outcome?.accessProof;
        if (
          !outcome?.accessConfirmed ||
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
          for (const id of targetIds) {
            this.pending.delete(id);
            this.previous.delete(id);
          }
          if (intent.kind === 'revoke') {
            intent.confirmed = true;
          }
          return;
        }
        if (
          success &&
          intent.kind !== 'revoke' &&
          peers &&
          outcome.generation !== 'absent' &&
          proof.fingerprint === fingerprint('peers', peers)
        ) {
          this.previous.clear();
          this.pending.clear();
        }
      },
    };
  }
}
