import { fileURLToPath } from 'node:url';

import { createClient } from '@libsql/client';
import { drizzle } from 'drizzle-orm/libsql';
import { readMigrationFiles } from 'drizzle-orm/migrator';
import { onTestFinished } from 'vitest';

import { testKey, testKeyPair } from './wireguardKeys';

import * as schema from '#db/schema';
import { createStore } from '#db/store';
import { setDatabase } from '#db';
import { roles } from '#shared/utils/permissions';

const migrations = readMigrationFiles({
  migrationsFolder: fileURLToPath(
    new URL('../../server/database/migrations', import.meta.url)
  ),
}).flatMap((migration) => migration.sql);

export async function databaseFixture(url = ':memory:') {
  const connection = createClient({ url });
  onTestFinished(() => connection.close());
  const db = drizzle({ client: connection, schema });
  await connection.migrate(migrations);
  await connection.execute('PRAGMA foreign_keys = ON');
  const store = createStore(db, 'wg0');
  await store.interfaces.update(testKeyPair(90));
  setDatabase(store);
  return { db, connection, store };
}

export async function vpnDatabaseFixture(url?: string) {
  const { db, store } = await databaseFixture(url);
  await db.insert(schema.user).values({
    id: 1,
    username: 'admin',
    name: 'Admin',
    role: roles.ADMIN,
    enabled: true,
    totpVerified: false,
  });
  await db.insert(schema.client).values({
    id: 1,
    userId: 1,
    interfaceId: 'wg0',
    name: 'Client',
    ipv4Address: '10.8.0.2',
    ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:2',
    privateKey: 'private',
    publicKey: testKey(31),
    serverAllowedIps: [],
    persistentKeepalive: 0,
    enabled: true,
  });
  return { db, store };
}
