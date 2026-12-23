import { createHash } from 'node:crypto';
import { copyFile, mkdir, readFile, unlink, writeFile } from 'node:fs/promises';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { drizzle } from 'drizzle-orm/libsql';
import { migrate } from 'drizzle-orm/libsql/migrator';
import { expect, onTestFinished, test, vi } from 'vitest';

import { watchAssignments } from '../helpers/database';
import { profileAddresses } from '../helpers/lifecycleModel';
import { post } from '../helpers/request';
import { simulatedManager } from '../helpers/simulatedManager';

import updateDefaults from '#server/api/admin/userconfig.post';
import updateClient from '#server/api/client/[clientId]/index.post';
import createClientRoute from '#server/api/client/index.post';
import { setDatabase } from '#db';
import * as schema from '#db/schema';
import { createStore } from '#db/store';
import * as vpn from '#server/features/vpn/lifecycle';
import { WG_ENV } from '#server/utils/config';
import { download, redeemOneTimeLink } from '#server/features/vpn/provisioning';
import { roles } from '#shared/utils/permissions';

vi.mock('#server/features/identity/session', () => ({
  getCurrentUser: async () => admin,
}));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));
vi.mock('#server/utils/config', () => ({
  WG_ENV: {
    WG_INTERFACE: 'wg0',
    WG_KIND: 'wireguard',
    PORT: '51821',
    DISABLE_IPV6: false,
  },
}));

const fixtures = process.env.WG_UPGRADE_DIR!;
const admin = { id: 1, role: roles.ADMIN };
const baselines = ['quick', 'native'] as const;

async function upgrade(source: (typeof baselines)[number], changed = false) {
  const host = await simulatedManager();
  Object.assign(WG_ENV, { WG_KIND: 'wireguard', DISABLE_IPV6: false });
  const target = join(host.dir, 'wg-easy.db');
  await copyFile(
    join(fixtures, source + (changed ? '-changed.db' : '.db')),
    target
  );
  const connection = createClient({ url: 'file:' + target });
  const observer = createClient({ url: 'file:' + target });
  onTestFinished(() => {
    observer.close();
    connection.close();
  });
  const db = drizzle({ client: connection, schema });
  await migrate(db, { migrationsFolder: './server/database/migrations' });
  const store = createStore(db, 'wg0');
  setDatabase(store);
  const assignments = await watchAssignments(observer);
  const keys = (
    await observer.execute('SELECT public_key FROM clients_table ORDER BY id')
  ).rows;
  const peers = (first = '10.8.0.42', second = '10.8.0.11') =>
    [first, second].map((address, i) => {
      const ipv6 = WG_ENV.DISABLE_IPV6
        ? ''
        : ` fdcc:ad94:bacf:61a4::cafe:${i + 2}/128`;
      return `${keys[i]!.public_key} ${address}/32${ipv6}`;
    });

  async function expectOffline() {
    expect(await vpn.tunnelReady()).toBe(false);
    await expect(readFile(join(host.dir, 'link.json'))).rejects.toMatchObject({
      code: 'ENOENT',
    });
  }

  async function blockedStart(reason: RegExp) {
    const logs = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      await vpn.start();
    } finally {
      logs.mockRestore();
    }
    await expectOffline();
    expect(vpn.interfaceStatus(await store.interfaces.get())).toMatchObject({
      restartRequired: true,
      restartReason: expect.stringMatching(reason),
    });
  }

  return {
    ...host,
    store,
    assignments,
    peers,
    db,
    blockedStart,
    expectOffline,
  };
}

test('preserves conflicting 15.5 junk sizes but requires valid defaults for new AmneziaWG profiles', async () => {
  const { store, readDevice } = await upgrade('quick');
  Object.assign(WG_ENV, { WG_KIND: 'amneziawg' });
  await vpn.start();
  const rename = post('client/1', {
    ...(await store.clients.getPublic(1)),
    name: 'Renamed',
  });
  rename.context.params = { clientId: '1' };
  await updateClient(rename);
  expect(await store.clients.getPublic(1)).toMatchObject({
    name: 'Renamed',
    jMin: 10,
    jMax: 9,
  });

  const create = () =>
    createClientRoute(post('client', { name: 'New client', expiresAt: null }));
  const defaults = { ...(await store.userConfigs.get()), host: 'new.example' };
  await updateDefaults(post('admin/userconfig', defaults));
  const before = await readDevice();
  await expect(create()).rejects.toMatchObject({
    status: 422,
    message: expect.stringMatching(/Jc.*Jmin.*Jmax must be at least Jmin/),
  });
  expect(await store.userConfigs.get()).toMatchObject({
    host: 'new.example',
    defaultJC: 7.5,
    defaultJMin: 10.5,
    defaultJMax: null,
  });
  expect(await store.clients.getAll()).toHaveLength(2);
  expect(await readDevice()).toEqual(before);

  await updateDefaults(
    post('admin/userconfig', {
      ...defaults,
      defaultJC: 8,
      defaultJMin: 11,
      defaultJMax: 901,
    })
  );
  const { clientId } = await create();
  expect((await readDevice()).peers).toHaveLength(3);
  const { contents } = await download(admin, clientId);
  expect(contents.split('\n')).toEqual(
    expect.arrayContaining(['Jc = 8', 'Jmin = 11', 'Jmax = 901'])
  );
});

const quickFilter = [
  '-N WG_CLIENTS_wg0',
  '-A INPUT -i wg0 -j WG_CLIENTS_wg0',
  '-A FORWARD -i wg0 -j WG_CLIENTS_wg0',
  '-A WG_CLIENTS_wg0 -j DROP',
].join('\n');

test.each(['iptables', 'ip6tables'])(
  'preserves an unmarked filter with two parent chains in %s',
  async (tool) => {
    const {
      control,
      dir,
      readDevice,
      assignments,
      peers,
      blockedStart,
      expectOffline,
    } = await upgrade('quick');
    const before = await assignments();
    await control(tool, quickFilter);
    const reason = new RegExp(
      tool + ' filter chain WG_CLIENTS_wg0.*ownership cannot be verified'
    );
    await blockedStart(reason);
    expect(await readFile(join(dir, tool), 'utf8')).toBe(quickFilter);
    expect(await assignments()).toEqual(before);
    await expect(vpn.restart()).rejects.toThrow(reason);
    await expectOffline();
    expect(await readFile(join(dir, tool), 'utf8')).toBe(quickFilter);
    expect(await assignments()).toEqual(before);

    // Model a clean namespace after operator verification.
    await control(tool);
    await vpn.restart();
    expect(await vpn.tunnelReady()).toBe(true);
    expect((await readDevice()).peers).toEqual(peers());
    for (const table of ['iptables', 'ip6tables']) {
      const owned = await readFile(join(dir, table), 'utf8');
      expect(owned).toMatch(/-A WG_OWNER_\w+ -j WG_CLIENTS_wg0/);
      expect(owned).toContain('-A INPUT -i wg0 -j WG_CLIENTS_wg0');
      expect(owned).toContain('-A FORWARD -i wg0 -j WG_CLIENTS_wg0');
    }
  }
);

test('leaves a foreign owner reference intact without suggesting 15.5 cleanup', async () => {
  const { control, dir, store, blockedStart, assignments } =
    await upgrade('quick');
  const before = await assignments();
  const marked = [
    '-N WG_OWNER_1111111111111111',
    quickFilter,
    '-A WG_OWNER_1111111111111111 -j WG_CLIENTS_wg0',
  ].join('\n');
  await control('iptables', marked);
  await blockedStart(/ownership cannot be verified/);
  expect(
    vpn.interfaceStatus(await store.interfaces.get()).restartReason
  ).not.toContain('15.5');
  expect(await readFile(join(dir, 'iptables'), 'utf8')).toBe(marked);
  expect(await assignments()).toEqual(before);
});

test.each(baselines)(
  '%s CIDR save survives a rejected first start and publishes only outstanding changes on retry',
  async (source) => {
    const { control, readDevice, assignments, peers, blockedStart } =
      await upgrade(source, true);
    const staged = source === 'native';
    const check = async (first: string, second: string, writes: number) => {
      expect(await assignments()).toMatchObject([
        {
          id: 1,
          ipv4: first,
          ipv6: 'fdcc:ad94:bacf:61a4::cafe:2',
          writes,
        },
        {
          id: 2,
          ipv4: second,
          ipv6: 'fdcc:ad94:bacf:61a4::cafe:3',
          writes,
        },
      ]);
      for (const [id, address] of [
        [1, first],
        [2, second],
      ] as const) {
        expect(profileAddresses((await download(admin, id)).contents)).toEqual([
          `Address = ${address}/32, fdcc:ad94:bacf:61a4::cafe:${id + 1}/128`,
        ]);
      }
    };
    const incoming = () =>
      staged
        ? check('10.8.0.42', '10.8.0.11', 0)
        : check('10.91.0.2', '10.91.0.3', 0);
    await incoming();
    await control('occupied', '51820');
    await blockedStart(/listen port/);
    await incoming();

    await control('occupied');
    await vpn.restart();
    expect(await vpn.tunnelReady()).toBe(true);
    const active = await readDevice();
    expect(active.gateways).toContain('10.91.0.1/24');
    expect(active.peers).toEqual(peers('10.91.0.2', '10.91.0.3'));
    await check('10.91.0.2', '10.91.0.3', staged ? 1 : 0);
    await vpn.maintain();
    expect(await readDevice()).toEqual(active);
    await check('10.91.0.2', '10.91.0.3', staged ? 1 : 0);
  }
);

for (const source of baselines) {
  for (const kind of ['wireguard', 'amneziawg'] as const) {
    test.each([false, true])(
      `${source} downloads and issued links match the original ${kind} profiles (IPv6 %s)`,
      async (ipv6) => {
        const { readDevice, peers, assignments } = await upgrade(source);
        Object.assign(WG_ENV, { WG_KIND: kind, DISABLE_IPV6: !ipv6 });
        const before = await assignments();
        await vpn.start();
        expect(await vpn.tunnelReady()).toBe(true);
        const running = await readDevice();
        expect(running.generation.protocol).toBe(kind);
        expect(running.port).toBe(51820);
        expect(running.gateways).toContain('10.8.0.15/24');
        expect(running.peers).toEqual(peers());
        expect(await assignments()).toEqual(before);
        const hashes = JSON.parse(
          await readFile(join(fixtures, source + '.json'), 'utf8')
        );
        // Check the seeded profiles five minutes before the fixture links expire.
        const clock = vi
          .spyOn(Date, 'now')
          .mockReturnValue(Date.parse('2030-01-01T00:00:00Z'));
        onTestFinished(() => {
          clock.mockRestore();
        });
        for (const id of [1, 2]) {
          const expected = hashes[[id, ipv6, kind === 'amneziawg'].join('-')];
          for (const result of [
            await download(admin, id),
            await redeemOneTimeLink('fixture' + id),
          ]) {
            expect(result.isTemplate).toBe(id === 1);
            expect(
              createHash('sha256').update(result.contents).digest('hex')
            ).toBe(expected);
          }
        }
      }
    );
  }
}

test.each([
  ['wg0.json', 'wg0', 1, 'unfinished Node tunnel teardown'],
  ['wg-old.json', 'wg-old', 1, 'unfinished Node tunnel teardown'],
  ['go-hooks-wg-old', 'wg-old', undefined, 'unsupported tunnel journal'],
  ['go-hooks-wg0', 'wg0', 999, 'unsupported tunnel journal'],
] as const)(
  'requires cleanup of %s in the original namespace even on explicit restart',
  async (filename, name, version, problem) => {
    const { dir, assignments, readDevice, peers, blockedStart, expectOffline } =
      await upgrade('native');
    const before = await assignments();
    const path = join(dir, '.wg-easy');
    await mkdir(path, { mode: 0o700 });
    const file = join(path, filename);
    const record = JSON.stringify({
      version,
      name,
      phase: 'deleting',
    });
    await writeFile(file, record, { mode: 0o600 });
    const reason = new RegExp(
      problem +
        ' for ' +
        name +
        '.*originating build.*original network namespace'
    );
    await blockedStart(reason);
    expect(await readFile(file, 'utf8')).toBe(record);
    expect(await assignments()).toEqual(before);
    await expect(vpn.restart()).rejects.toThrow(reason);
    await expectOffline();
    expect(await readFile(file, 'utf8')).toBe(record);
    expect(await assignments()).toEqual(before);

    await expect(readFile(join(path, 'go-link-owner'))).rejects.toMatchObject({
      code: 'ENOENT',
    });

    // The old manager removes the record only after finishing teardown.
    await unlink(file);
    await vpn.restart();
    expect(await vpn.tunnelReady()).toBe(true);
    expect((await readDevice()).peers).toEqual(peers());
    expect(await assignments()).toEqual(before);
  }
);

test.each(['', '{', '{"name":"wg-old","failedDownHook":"PostDown"}'])(
  'requires the originating manager to clear a nonempty hook marker (%j)',
  async (marker) => {
    const { dir, assignments, blockedStart, expectOffline } =
      await upgrade('native');
    const before = await assignments();
    const path = join(dir, '.wg-easy');
    await mkdir(path, { mode: 0o700 });
    const file = join(path, 'failed-post-up');
    await writeFile(file, marker, { mode: 0o600 });

    if (marker) {
      const reason = /hook failure marker.*originating build/;
      await blockedStart(reason);
      await expect(vpn.maintain()).rejects.toThrow(reason);
      await expect(vpn.restart()).rejects.toThrow(reason);
      await expectOffline();
      expect(await readFile(file, 'utf8')).toBe(marker);
      expect(await assignments()).toEqual(before);
      // The old manager can also clear the marker by truncating it.
      await writeFile(file, '');
      await vpn.restart();
    } else {
      await vpn.start();
    }
    expect(await vpn.tunnelReady()).toBe(true);
    expect(await assignments()).toEqual(before);
    await vpn.stop();
    expect(await readFile(file, 'utf8')).toBe('');
  }
);

test('a second manager waits for the volume owner to stop before handoff', async () => {
  const { store, db, readDevice, assignments } = await upgrade('native');
  await vpn.start();
  expect(await vpn.tunnelReady()).toBe(true);
  const serving = await readDevice();
  const before = await assignments();

  // Each store starts a separate Go process against the same volume.
  const next = createStore(db, 'wg0');
  setDatabase(next);
  try {
    await expect(vpn.restart()).rejects.toThrow(
      /another tunnel manager owns this configuration volume/
    );
    expect(await vpn.tunnelReady()).toBe(false);
    expect(await readDevice()).toEqual(serving);
    expect(await assignments()).toEqual(before);
  } finally {
    try {
      await vpn.stop();
    } finally {
      setDatabase(store);
    }
  }
  expect(await vpn.tunnelReady()).toBe(true);
  await vpn.stop();
  setDatabase(next);
  await vpn.restart();
  expect(await vpn.tunnelReady()).toBe(true);
  const active = await readDevice();
  expect(active.generation.linkGroup).not.toBe(serving.generation.linkGroup);
  expect(active.peers).toEqual(serving.peers);
  expect(await assignments()).toEqual(before);
});
