import { sql } from 'drizzle-orm';

import { peerWithdrawal } from './schema';

import type { DBExecutor } from '#db/types';

export class PeerWithdrawalRepository {
  constructor(private readonly db: DBExecutor) {}

  list() {
    return this.db.select().from(peerWithdrawal);
  }

  async record(peers: (typeof peerWithdrawal.$inferInsert)[]) {
    // A bulk withdrawal can include several keys per client after rotations.
    // Bound the number of SQL parameters in each statement.
    for (let offset = 0; offset < peers.length; offset += 400) {
      await this.db
        .insert(peerWithdrawal)
        .values(peers.slice(offset, offset + 400))
        .onConflictDoNothing();
    }
    // Verify the whole batch before committing the client edit. A trigger
    // can skip an insert without rejecting the statement.
    const pending = await this.list();
    const recorded = new Set(
      pending.map(({ id, publicKey }) => `${id}:${publicKey}`)
    );
    if (
      peers.some(({ id, publicKey }) => !recorded.has(`${id}:${publicKey}`))
    ) {
      throw new Error('Could not record all peer withdrawals.');
    }
    return pending;
  }

  async clear(peers: (typeof peerWithdrawal.$inferSelect)[]) {
    if (peers.length) {
      const keys = peers.map(({ id, publicKey }) => [id, publicKey]);
      await this.db.delete(peerWithdrawal).where(
        sql`(${peerWithdrawal.id}, ${peerWithdrawal.publicKey}) IN
            (SELECT value ->> 0, value ->> 1 FROM json_each(${JSON.stringify(keys)}))`
      );
    }
  }
}
