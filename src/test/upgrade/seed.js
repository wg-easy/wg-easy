import { createHash, generateKeyPairSync, randomBytes } from 'node:crypto';
import { copyFile, writeFile } from 'node:fs/promises';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { drizzle } from 'drizzle-orm/libsql';
import { migrate } from 'drizzle-orm/libsql/migrator';
import { expect, test, vi } from 'vitest';

import { setDatabase } from '#db';
import * as schema from '#db/schema';
import { createStore } from '#db/store';
import { generateClientConfig } from '#server/features/vpn/configuration';
import { roles } from '#shared/utils/permissions';

vi.mock('#server/utils/config', () => ({
  WG_ENV: {
    WG_INTERFACE: 'wg0',
    WG_EXECUTABLE: 'wg',
    DISABLE_IPV6: false,
    PORT: '51821',
  },
}));

function keys() {
  const pair = generateKeyPairSync('x25519');
  return {
    privateKey: pair.privateKey
      .export({ format: 'raw-private' })
      .toString('base64'),
    publicKey: pair.publicKey
      .export({ format: 'raw-public' })
      .toString('base64'),
  };
}

test('write a two-client installation using this revision', async () => {
  const file = join(
    process.env.WG_UPGRADE_DIR,
    process.env.WG_PREVIOUS_MANAGER
  );
  const connection = createClient({ url: 'file:' + file + '.db' });
  try {
    const db = drizzle({ client: connection, schema });
    await migrate(db, { migrationsFolder: './server/database/migrations' });
    const store = createStore(db, 'wg0');
    await store.interfaces.update({
      ...keys(),
      ipv4Cidr: '10.8.0.15/24',
      routingTable: '600',
      firewallEnabled: true,
      h1: '15',
      h2: '16',
      h3: '17',
      h4: '18',
      randomTrailers: false,
    });
    await store.userConfigs.update({ host: '2001:db8::1', port: 41500 });
    if (process.env.WG_PREVIOUS_MANAGER === 'quick') {
      await store.userConfigs.update({
        defaultJC: 7.5,
        defaultJMin: 10.5,
        defaultJMax: null,
      });
    }
    await store.hooks.update({
      preUp: '',
      postUp: '',
      preDown: '',
      postDown: '',
    });
    await db.insert(schema.user).values({
      id: 1,
      username: 'admin',
      name: 'Admin',
      role: roles.ADMIN,
      enabled: true,
      totpVerified: false,
    });
    const profiles = {};
    for (const id of [1, 2]) {
      const pair = keys();
      await db.insert(schema.client).values({
        id,
        userId: 1,
        interfaceId: 'wg0',
        name: 'Client ' + id,
        ...(process.env.WG_PREVIOUS_MANAGER === 'quick' && id === 1
          ? { jMin: 10, jMax: 9 }
          : {}),
        enabled: true,
        ipv4Address: id === 1 ? '10.8.0.42' : '10.8.0.11',
        ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:' + (id + 1),
        publicKey: pair.publicKey,
        privateKey: id === 1 ? null : pair.privateKey,
        preSharedKey: id === 1 ? null : randomBytes(32).toString('base64'),
        serverAllowedIps: [],
        persistentKeepalive: id === 1 ? 0 : 25,
        mtu: id === 1 ? null : 1380,
        dns: id === 1 ? null : [],
        allowedIps: id === 1 ? null : ['10.0.0.0/8'],
        preUp: id === 1 ? '' : 'echo first\necho second',
        disableCookies: false,
      });
      await store.oneTimeLinks.save(
        id,
        'fixture' + id,
        '2030-01-01T00:05:00.000Z'
      );
      const client = await store.clients.get(id);
      for (const enableIpv6 of [false, true]) {
        for (const amnezia of [false, true]) {
          const contents = generateClientConfig(
            await store.interfaces.get(),
            await store.userConfigs.get(),
            client,
            { enableIpv6, amnezia }
          );
          profiles[[id, enableIpv6, amnezia].join('-')] = createHash('sha256')
            .update(contents)
            .digest('hex');
        }
      }
    }
    await writeFile(file + '.json', JSON.stringify(profiles));
  } finally {
    connection.close();
  }
  // Capture what was already committed by an administrator's CIDR edit at upgrade.
  await copyFile(file + '.db', file + '-changed.db');
  const changed = createClient({ url: 'file:' + file + '-changed.db' });
  try {
    const store = createStore(drizzle({ client: changed, schema }), 'wg0');
    setDatabase(store);
    const ranges = {
      ipv4Cidr: '10.91.0.0/24',
      ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
    };
    if (process.env.WG_PREVIOUS_MANAGER === 'quick') {
      const { changeCidr } = await import('#server/features/vpn/interface');
      await store.transaction((tx) => changeCidr(tx, ranges));
      expect((await store.clients.get(1))?.ipv4Address).toBe('10.91.0.2');
    } else {
      const { stageCidrs } = await import('#server/features/vpn/lifecycle');
      await stageCidrs(ranges);
      expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    }
    expect((await store.interfaces.get()).ipv4Cidr).toBe(ranges.ipv4Cidr);
  } finally {
    changed.close();
  }
});
