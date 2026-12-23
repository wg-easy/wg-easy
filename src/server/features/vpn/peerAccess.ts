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
  // Keep the union of every unconfirmed snapshot. Only an observed peer
  // set or a targeted removal can narrow it.
  private possible = new Map<number, Set<string>>();
  private pending: PeerIdentity[] = [];

  get removalPending() {
    return this.pending.length > 0;
  }

  // SQLite owns the batch, including any earlier unconfirmed withdrawals.
  // Read it in the same transaction so shutdown and enforcement agree.
  record(tx: Repositories, peers: PeerIdentity[]) {
    const targets = peers.flatMap(({ id, publicKey }) => {
      const keys = new Set([
        canonicalPeerKey(publicKey),
        ...(this.possible.get(id) ?? []),
      ]);
      return [...keys].map((publicKey) => ({ id, publicKey }));
    });
    return tx.peerWithdrawals.record(targets);
  }

  load(pending: PeerIdentity[]) {
    this.pending = pending;
  }

  // A re-enable supersedes only the same client's current key.
  async regrant(tx: Repositories, clients: Saved['clients']) {
    const enabled = new Map(
      clients
        .filter((client) => client.enabled)
        .map(({ id, publicKey }) => [id, canonicalPeerKey(publicKey)])
    );
    const reenabled = this.pending.filter(
      ({ id, publicKey }) => enabled.get(id) === publicKey
    );
    await tx.peerWithdrawals.clear(reenabled);
    return tx.peerWithdrawals.list();
  }

  pendingTransfer() {
    if (!this.removalPending) {
      return;
    }
    const keys = new Set(this.pending.map(({ publicKey }) => publicKey));
    return ({ publicKey }: PeerIdentity) =>
      keys.has(canonicalPeerKey(publicKey));
  }

  private remember(clients: PeerGrant[]) {
    const snapshot = new Map<number, string>();
    for (const client of clients) {
      const key = canonicalPeerKey(client.publicKey);
      const keys = this.possible.get(client.id) ?? new Set<string>();
      keys.add(key);
      this.possible.set(client.id, keys);
      if (client.grantExpiresAt && keys.size > 1) {
        client.previousPublicKeys = [...keys].filter(
          (previous) => previous !== key
        );
      }
      snapshot.set(client.id, key);
    }
    return snapshot;
  }

  begin(intent: Intent) {
    const targets =
      intent === 'revoke' || intent === 'maintain' ? this.pending : [];
    const revokedKeys = targets.length
      ? [...new Set(targets.map(({ publicKey }) => publicKey))]
      : undefined;
    const removed = revokedKeys && fingerprint('removed', revokedKeys);
    let peers: Map<number, string> | undefined;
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
          this.pending = [];
          for (const { id, publicKey } of targets) {
            const keys = this.possible.get(id);
            keys?.delete(publicKey);
            if (!keys?.size) {
              this.possible.delete(id);
            }
          }
          return;
        }
        if (
          success &&
          !revokedKeys &&
          intent !== 'revoke' &&
          peers &&
          outcome.generation !== 'absent' &&
          proof.fingerprint === fingerprint('peers', [...peers.values()])
        ) {
          await withdrawals.clear(this.pending);
          this.pending = [];
          this.possible = new Map(
            [...peers].map(([id, key]) => [id, new Set([key])])
          );
        }
      },
    };
  }
}
