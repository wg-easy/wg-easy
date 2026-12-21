import { int, primaryKey, sqliteTable, text } from 'drizzle-orm/sqlite-core';

// Client IDs are never reused. This record must survive deletion of the client.
export const peerWithdrawal = sqliteTable(
  'peer_withdrawals_table',
  {
    id: int('client_id').notNull(),
    publicKey: text('public_key').notNull(),
  },
  (table) => [primaryKey({ columns: [table.id, table.publicKey] })]
);
