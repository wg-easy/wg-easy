import { chmod, mkdir, readFile, stat } from 'node:fs/promises';
import { dirname, join } from 'node:path';

import { expect, test } from 'vitest';

import { restartAndVerify, simulatedHost } from '../helpers/simulatedHost';
import { testKey } from '../helpers/wireguardKeys';

import * as lifecycle from '#server/features/vpn/lifecycle';

const endpoint = '198.51.100.1:51820';
const site = '192.0.2.9/32';
const hookConfig = (dir: string) =>
  join(dir, '.wg-easy', 'down-configs', 'wg0.conf');
const capture = 'cp "$CONFIG_FILE" "$WG_TEST_HOST/served.conf"';
const record = (phase: string) =>
  `echo "$CONFIG_FILE" >> "$WG_TEST_HOST/paths" && cp "$CONFIG_FILE" "$WG_TEST_HOST/${phase}"`;

test('all four hooks share a private configuration until teardown', async () => {
  const { dir } = await simulatedHost('', { noDownHook: true });
  const file = hookConfig(dir);
  const folder = dirname(file);
  const absent = () =>
    expect(stat(file)).rejects.toMatchObject({ code: 'ENOENT' });
  await absent();
  await lifecycle.commit(
    (tx) =>
      tx.hooks.update({
        preUp: record('preUp'),
        postUp: record('postUp'),
        preDown: record('preDown'),
        postDown: record('postDown'),
      }),
    'live'
  );
  await absent();
  await lifecycle.restart();
  const read = (name: string) => readFile(join(dir, name), 'utf8');
  const original = await read('wg0.conf');
  expect((await stat(folder)).mode & 0o777).toBe(0o700);
  expect((await stat(file)).mode & 0o777).toBe(0o600);
  for (const phase of ['preUp', 'postUp']) {
    expect(await read(phase)).toBe(original);
  }
  await lifecycle.commit(
    (tx) => tx.clients.update(1, { serverAllowedIps: [site] }),
    'peer'
  );
  const verified = await read('wg0.conf');
  expect(verified).toContain(site);
  await lifecycle.stop();
  expect((await read('paths')).trim().split('\n')).toEqual(Array(4).fill(file));
  for (const phase of ['preDown', 'postDown']) {
    expect(await read(phase)).toBe(verified);
  }
  expect(await read('wg0.conf')).toBe(verified);
  await absent();
});

test('PostDown keeps the armed commands after PreDown and drops a withdrawn peer', async () => {
  const { dir, driver } = await simulatedHost(
    record('before') + ' && echo 51901 > "$WG_TEST_HOST/occupied"',
    { postDown: record('after') }
  );
  await driver.step('save');
  expect(await driver.step('restart')).toMatchObject({
    rejected: true,
    ready: false,
  });
  expect((await driver.step('disable')).peers).toEqual([]);
  await lifecycle.stop();
  const before = await readFile(join(dir, 'before'), 'utf8');
  expect(before).toContain(driver.key);
  const after = await readFile(join(dir, 'after'), 'utf8');
  expect(after).toBe(before.split('# Client: ')[0]);
  expect(await readFile(join(dir, 'paths'), 'utf8')).toBe(
    (hookConfig(dir) + '\n').repeat(2)
  );
});

test('a retained link keeps the input removed by PreDown absent through retry', async () => {
  const { dir, driver, control } = await simulatedHost(
    'rm "$CONFIG_FILE" && echo 51901 > "$WG_TEST_HOST/occupied"',
    {
      postDown:
        'echo "$CONFIG_FILE" >> "$WG_TEST_HOST/post"; test ! -e "$CONFIG_FILE"',
    }
  );
  await driver.step('save');
  await expect(lifecycle.restart()).rejects.toMatchObject({
    outcome: { generation: 'retained', ready: false },
  });
  const file = hookConfig(dir);
  await expect(stat(file)).rejects.toMatchObject({ code: 'ENOENT' });
  await lifecycle.maintain();
  await control('occupied');
  await restartAndVerify(driver);
  expect(await readFile(join(dir, 'post'), 'utf8')).toBe(file + '\n');
});

test('keeps a healthy link when a new hook cannot use its private directory', async () => {
  const { dir, driver, store } = await simulatedHost('', {
    noDownHook: true,
    rejectMessage: 'unsafe hook',
  });
  const serving = await driver.step('save');
  await store.hooks.update({
    postUp: 'test -s "$CONFIG_FILE" && echo ran >> "$WG_TEST_HOST/runs"',
  });
  const folder = dirname(hookConfig(dir));
  await mkdir(folder);
  await chmod(folder, 0o710);
  try {
    for (let attempt = 0; attempt < 2; attempt++) {
      expect(await driver.step('restart')).toEqual({
        ...serving,
        rejected: true,
        syncPending: true,
      });
    }
  } finally {
    await chmod(folder, 0o700);
  }
  await restartAndVerify(driver);
});

test('retries failed cleanup after the last PreDown without replaying it', async () => {
  const { dir, driver, store } = await simulatedHost(
    'chmod 0710 "$(dirname "$CONFIG_FILE")"'
  );
  const serving = await driver.step('save');
  await store.hooks.update({ postUp: 'test -s "$CONFIG_FILE"' });
  const file = hookConfig(dir);
  const folder = dirname(file);
  try {
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringContaining('unsafe hook'),
      outcome: { generation: 'retained', ready: false },
    });
    expect((await stat(folder)).mode & 0o777).toBe(0o710);
    expect(await readFile(file, 'utf8')).toContain(driver.key);
  } finally {
    await chmod(folder, 0o700);
  }
  expect(await driver.step('maintain')).toEqual({
    ...serving,
    ready: false,
    hookRuns: 1,
  });
  await expect(stat(file)).rejects.toMatchObject({ code: 'ENOENT' });
  await restartAndVerify(driver);
});

test('a startup-only hook releases its private file after activation', async () => {
  const { dir, store } = await simulatedHost('', { noDownHook: true });
  await store.hooks.update({
    postUp:
      'test -s "$CONFIG_FILE" && echo "$CONFIG_FILE" > "$WG_TEST_HOST/path"',
  });
  await lifecycle.restart();
  const privateFile = hookConfig(dir);
  expect(await readFile(join(dir, 'path'), 'utf8')).toBe(privateFile + '\n');
  await expect(stat(privateFile)).rejects.toMatchObject({ code: 'ENOENT' });
});

async function installedDefaults(dir: string) {
  return (
    JSON.parse(await readFile(join(dir, 'link.json'), 'utf8')).Defaults ?? {}
  );
}

async function partialUpdate() {
  const host = await simulatedHost('', { postDown: capture });
  const { driver, control, store, observe, live, dir } = host;
  const before = await driver.step('save');
  await control('fault', 'after:peers');
  await expect(
    lifecycle.commit(
      (tx) =>
        tx.clients.update(1, {
          serverAllowedIps: [site],
          serverEndpoint: endpoint,
        }),
      'peer'
    )
  ).rejects.toMatchObject({
    message: expect.stringContaining('after:peers'),
    outcome: {
      operation: 'apply',
      generation: 'retained',
      ready: true,
      syncPending: true,
      restartRequired: true,
    },
  });
  await control('fault');
  const grants = [`${driver.key} 10.8.0.42/32 ${site} ${driver.ipv6}/128`];
  async function checkServing(syncPending: boolean, restartRequired = true) {
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers: grants,
    });
    const link = JSON.parse(await readFile(join(dir, 'link.json'), 'utf8'));
    expect(link.Addresses).toEqual([
      '10.8.0.1/24',
      'fdcc:ad94:bacf:61a4::cafe:1/112',
    ]);
    expect(await observe()).toMatchObject({
      address: '10.8.0.42',
      publications: 0,
      profile: before.profile,
      ready: true,
      hookRuns: 0,
      syncPending,
      restartRequired,
    });
  }
  await checkServing(true);
  const read = (file: string) => readFile(join(dir, file), 'utf8');
  return {
    ...host,
    checkServing,
    read,
    status: async () => lifecycle.interfaceStatus(await store.interfaces.get()),
  };
}

test('PostDown sees the verified live edit and its armed cleanup settings after a lost peer acknowledgement', async () => {
  const { driver, read, store } = await partialUpdate();
  const network = await store.interfaces.get();
  await lifecycle.stop();
  const served = (await read('served.conf')).split('\n');
  expect(served.includes('PrivateKey = ' + network.privateKey)).toBe(true);
  for (const line of [
    'ListenPort = 51820',
    'Table = auto',
    'PostDown = echo ran >> "$WG_TEST_HOST/runs" && ' + capture,
    'PublicKey = ' + driver.key,
    'Endpoint = ' + endpoint,
    `AllowedIPs = 10.8.0.42/32, ${driver.ipv6}/128, ${site}`,
  ]) {
    expect(served.includes(line), line).toBe(true);
  }
  const saved = await read('wg0.conf');
  expect(saved.includes('ListenPort = 51901\n')).toBe(true);
  expect(saved.includes(capture)).toBe(false);
});

test('keeps the previous shutdown snapshot when the serving routes cannot be verified', async () => {
  const { control, read } = await partialUpdate();
  const nextEndpoint = '198.51.100.2:51820';
  await control('fault', 'read-routes');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { serverEndpoint: nextEndpoint }),
      'peer'
    )
  ).rejects.toThrow('read-routes');
  await control('fault');
  await lifecycle.stop();
  expect((await read('served.conf')).includes('Endpoint = ' + endpoint)).toBe(
    true
  );
  expect((await read('wg0.conf')).includes('Endpoint = ' + nextEndpoint)).toBe(
    true
  );
});

test('retries a failed live save after a rejected restart without activating the staged allocation', async () => {
  const { control, status, checkServing, driver } = await partialUpdate();
  await control('occupied', '51901');
  expect((await driver.step('restart')).rejected).toBe(true);
  await checkServing(true);
  const rejected = await status();
  expect(rejected.syncReason).toContain('after:peers');
  expect(rejected.restartReason).toContain('listen port');
  await lifecycle.maintain();
  await checkServing(false);
  expect((await status()).restartReason).toBe(rejected.restartReason);
  await driver.step('release');
  await restartAndVerify(driver, [
    `${driver.key} 10.91.0.2/32 ${site} ${driver.ipv6}/128`,
  ]);
});

test('withdrawing a rejected proposal clears only its notice even when the live retry fails', async () => {
  const { control, status, checkServing, driver, store } =
    await partialUpdate();
  await control('occupied', '51901');
  expect((await driver.step('restart')).rejected).toBe(true);
  expect((await status()).restartReason).toContain('listen port');
  await control('fault', 'read-routes');
  const save = (port: number, ipv4Cidr: string) =>
    lifecycle.commit((tx) => tx.interfaces.update({ port, ipv4Cidr }), 'live');
  const serving = lifecycle.runningSettings(await store.interfaces.get());
  await expect(save(51820, serving.ipv4Cidr)).rejects.toThrow('read-routes');
  await checkServing(true, false);
  expect((await status()).restartReason).toBeUndefined();
  // Re-staging the same fields is a new proposal, with no restart rejection yet.
  await expect(save(51901, '10.91.0.0/24')).rejects.toThrow('read-routes');
  expect((await status()).restartReason).toBeUndefined();
  await checkServing(true);
  await control('fault');
  await lifecycle.maintain();
  await checkServing(false);
});

test('editing the staged subnet in SQLite forgets that proposal’s restart reason without running a live retry', async () => {
  const { control, status, checkServing, driver, store } =
    await partialUpdate();
  await control('occupied', '51901');
  expect((await driver.step('restart')).rejected).toBe(true);
  const { ipv4Cidr, ipv6Cidr } = await store.interfaces.get();
  await lifecycle.stageCidrs({ ipv4Cidr: '10.92.0.0/24', ipv6Cidr });
  await lifecycle.stageCidrs({ ipv4Cidr, ipv6Cidr });
  expect((await status()).restartReason).toBeUndefined();
  await checkServing(true);
});

test('a failed endpoint save cannot delay rotation or lose a withdrawal across worker loss', async () => {
  const { driver, control, store, readDevice, observeDevice, observe, dir } =
    await simulatedHost(capture, { protocol: 'amneziawg' });
  const first = (await store.clients.get(1))!;
  const second = testKey(79);
  const ipv6 = 'fdcc:ad94:bacf:61a4::cafe:3';
  const sitePeer = `${second} 10.8.0.3/32 ${ipv6}/128`;
  await lifecycle.commit(async (tx) => {
    await tx.interfaces.update({ s4: 32, mtu: 1280 });
    await tx.clients.insert({
      ...first,
      id: 2,
      name: 'B',
      publicKey: second,
      ipv4Address: '10.8.0.3',
      ipv6Address: ipv6,
    });
  }, 'live');
  const serving = await readDevice();
  expect(serving).toMatchObject({
    generation: driver.original,
    mtu: 1420,
    padding: 0,
    peers: [`${driver.key} 10.8.0.42/32 ${driver.ipv6}/128`, sitePeer],
  });
  const saved = await readFile(join(dir, 'wg0.conf'), 'utf8');
  expect(saved.match(/^(MTU|S4) = .+$/gm)).toEqual(['MTU = 1280', 'S4 = 32']);
  await control('dns');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(2, { serverEndpoint: 'peer.test:51820' }),
      'peer'
    )
  ).rejects.toThrow('no such host');
  const rotated = testKey(52);
  expect(await driver.step('lostRotation')).toMatchObject({
    ...serving,
    peers: [sitePeer],
    savedKey: rotated,
    syncPending: true,
  });
  await control('dns', '198.51.100.1');
  await control(
    'uplink',
    JSON.stringify({ prefix: '198.51.100.0/24', mtu: 1350 })
  );
  await expect(lifecycle.maintain()).rejects.toThrow('serving MTU 1420');
  expect((await readDevice()).endpoint).toBeUndefined();
  await control('uplink');
  await lifecycle.maintain();
  expect(await readDevice()).toMatchObject({
    ...serving,
    endpoint,
    peers: [sitePeer, `${rotated} 10.8.0.42/32 ${driver.ipv6}/128`],
  });
  expect(await observe()).toMatchObject({
    hookRuns: 0,
    ready: true,
    restartRequired: true,
    syncPending: false,
  });
  expect(await driver.step('lostRevoke')).toMatchObject({
    ...serving,
    peers: [sitePeer],
    enabled: false,
    ready: false,
    syncPending: true,
  });
  // The replacement worker first proves removal. Only a separate
  // startup can activate the saved transport.
  await lifecycle.maintain();
  expect((await observeDevice()).generation).toBeNull();
  const served = await readFile(join(dir, 'served.conf'), 'utf8');
  expect(served.match(/^PublicKey = .+$/gm)).toEqual(['PublicKey = ' + second]);
  expect(served.match(/^(MTU|S4) = .+$/gm)).toEqual(['MTU = 1420']);
  await lifecycle.maintain();
  expect(await readDevice()).toMatchObject({
    mtu: 1280,
    padding: 32,
    peers: [sitePeer],
    endpoint,
  });
  expect(await observe()).toMatchObject({
    hookRuns: 1,
    ready: true,
    restartRequired: false,
    syncPending: false,
  });
});

test('a staged gateway leaves site grants live and its withdrawal preserves a failed site retry', async () => {
  const { control, live, observe, driver, store } = await simulatedHost();
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  const save = (routingTable: string, serverAllowedIps: string[]) =>
    lifecycle.commit(async (tx) => {
      await tx.interfaces.update({ routingTable });
      await tx.clients.update(1, { serverAllowedIps });
    }, 'live');
  const original = await observe();
  await save('123', [site, '0.0.0.0/0', '::/0']);
  await lifecycle.maintain();
  const serving = {
    generation: driver.original,
    port: 51820,
    peers: [`${driver.key} 10.8.0.42/32 ${site} ${driver.ipv6}/128`],
  };
  expect(await live()).toEqual(serving);
  expect(await observe()).toEqual({ ...original, restartRequired: true });
  expect((await status()).restartReason).toContain('default routes');
  await control('fault', 'read-routes');
  await expect(save('auto', [site])).rejects.toThrow('read-routes');
  expect(await status()).toMatchObject({
    restartRequired: false,
    restartReason: undefined,
    syncReason: expect.stringContaining('read-routes'),
  });
  await control('fault');
  await lifecycle.maintain();
  expect(await live()).toEqual(serving);
  expect(await observe()).toEqual(original);
});

test('moves a gateway on the serving table while another family and network wait', async () => {
  const { driver, store, readDevice, observe, control, dir } =
    await simulatedHost('', { gateway: true, filtering: true });
  const first = (await store.clients.get(1))!;
  const second = testKey(79);
  await lifecycle.commit(async (tx) => {
    await tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] });
    await tx.clients.insert({
      ...first,
      id: 2,
      publicKey: second,
      name: 'B',
      ipv4Address: '10.8.0.3',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    });
  }, 'peer');
  await lifecycle.restart();
  const active = await readDevice();
  expect(active.peers).toContain(
    `${driver.key} 0.0.0.0/0 10.8.0.42/32 ${driver.ipv6}/128`
  );
  const original = await observe();
  const move = (routingTable: string, sites: string[]) =>
    lifecycle.commit(async (tx) => {
      await tx.interfaces.update({ routingTable, port: 51901, device: 'eth9' });
      await tx.clients.update(1, { serverAllowedIps: [site] });
      await tx.clients.update(2, { serverAllowedIps: sites });
    }, 'live');
  const moved = {
    ...active,
    peers: [
      `${driver.key} 10.8.0.42/32 ${site} ${driver.ipv6}/128`,
      `${second} 0.0.0.0/0 10.8.0.3/32 fdcc:ad94:bacf:61a4::cafe:3/128`,
    ],
  };
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  await control('default-table', '601');
  await move('601', ['0.0.0.0/0', '::/0']);
  expect(await readDevice()).toEqual(moved);
  expect(await installedDefaults(dir)).toEqual({ '0.0.0.0/0': 600 });
  expect(await status()).toMatchObject({
    restartReason: expect.stringContaining('default routes'),
    pendingFields: ['port', 'device'],
    syncReason: undefined,
  });
  await lifecycle.maintain();
  expect(await installedDefaults(dir)).toEqual({ '0.0.0.0/0': 600 });
  await move('600', ['0.0.0.0/0']);
  expect(await status()).toMatchObject({
    restartReason: undefined,
    pendingFields: ['port', 'device'],
    syncReason: undefined,
  });
  await lifecycle.maintain();
  expect(await readDevice()).toEqual(moved);
  expect(await installedDefaults(dir)).toEqual({ '0.0.0.0/0': 600 });
  expect(await observe()).toEqual({ ...original, restartRequired: true });
});

test('Table=off leaves default grants live under operator routing', async () => {
  const { driver, store, readDevice, observe, dir } = await simulatedHost();
  const original = await observe();
  await lifecycle.commit(async (tx) => {
    await tx.interfaces.update({ routingTable: 'off' });
    await tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0', '::/0'] });
  }, 'live');
  const grants = {
    generation: driver.original,
    peers: [`${driver.key} 0.0.0.0/0 10.8.0.42/32 ::/0 ${driver.ipv6}/128`],
  };
  expect(await readDevice()).toMatchObject(grants);
  expect(await installedDefaults(dir)).toEqual({});
  await lifecycle.maintain();
  expect(await readDevice()).toMatchObject(grants);
  expect(await installedDefaults(dir)).toEqual({});
  expect(await observe()).toEqual(original);
  await store.interfaces.update({ mtu: 1280.5 });
  expect(await driver.step('expire')).toMatchObject({
    generation: driver.original,
    address: '10.8.0.42',
    publications: 0,
    peers: [],
  });
});

test.each(['preDown', 'postDown'] as const)(
  '%s uses serving addresses while the public export keeps the saved pools after rejection',
  async (phase) => {
    const block = [
      'if test -e "$WG_TEST_HOST/link.json"; then echo up; else echo absent; fi > "$WG_TEST_HOST/link-at-hook"',
      record('served.conf'),
      'echo 51901 > "$WG_TEST_HOST/occupied"',
    ].join(' && ');
    const { dir, driver, control, store, readDevice, observe } =
      await simulatedHost(phase === 'preDown' ? block : '', {
        postDown: phase === 'postDown' ? block : '',
      });
    const read = async (file: string) =>
      (await readFile(join(dir, file), 'utf8'))
        .split('\n')
        .filter((line) =>
          /^(Address|ListenPort|PreUp|AllowedIPs) =/.test(line)
        );
    const original = await read('wg0.conf');
    const preUp = (pool: string) =>
      `echo ${pool} && ${record('pre.conf')} && cp "$WG_TEST_HOST/wg0.conf" "$WG_TEST_HOST/public-at-start"`;
    const { profile } = await driver.step('save');
    await lifecycle.commit(
      (tx) =>
        tx.hooks.update({
          preUp: preUp('{{ipv4Cidr}}'),
          postUp: record('startup.conf'),
        }),
      'live'
    );
    const server = [
      'Address = 10.91.0.1/24, fdcc:ad94:bacf:61a4::cafe:1/112',
      'ListenPort = 51901',
      'PreUp = ' + preUp('10.91.0.0/24'),
    ];
    const saved = [...server, `AllowedIPs = 10.8.0.42/32, ${driver.ipv6}/128`];
    expect(await read('wg0.conf')).toEqual(saved);
    const retained = phase === 'preDown';
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: {
        generation: retained ? 'retained' : 'restored',
        ready: !retained,
      },
    });
    const serving = await readDevice();
    expect(await readFile(join(dir, 'link-at-hook'), 'utf8')).toBe(
      retained ? 'up\n' : 'absent\n'
    );
    expect(serving.generation.linkGroup === driver.original.linkGroup).toBe(
      retained
    );
    expect(serving.gateways).toContain('10.8.0.1/24');
    expect(await observe()).toMatchObject({
      address: '10.8.0.42',
      profile,
      publications: 0,
      hookRuns: 1,
    });
    expect((await store.interfaces.get()).ipv4Cidr).toBe('10.91.0.0/24');
    expect(await read('served.conf')).toEqual(original);
    expect(await read('wg0.conf')).toEqual(saved);
    if (!retained) {
      const restored = [
        'Address = 10.8.0.1/24, fdcc:ad94:bacf:61a4::cafe:1/112',
        'ListenPort = 51820',
        'PreUp = ' + preUp('10.8.0.0/24'),
        `AllowedIPs = 10.8.0.42/32, ${driver.ipv6}/128`,
      ];
      expect(await read('pre.conf')).toEqual(restored);
      expect(await read('startup.conf')).toEqual(restored);
      expect(await read('public-at-start')).toEqual(saved);
    }
    await control('occupied');
    const active = await restartAndVerify(driver);
    expect(active.generation.linkGroup).not.toBe(serving.generation.linkGroup);
    const proposed = [
      ...server,
      `AllowedIPs = 10.91.0.2/32, ${driver.ipv6}/128`,
    ];
    expect(await read('pre.conf')).toEqual(proposed);
    expect(await read('startup.conf')).toEqual(proposed);
    expect(await read('public-at-start')).toEqual(saved);
    expect(await read('wg0.conf')).toEqual(proposed);
    const file = hookConfig(dir);
    expect(
      (await readFile(join(dir, 'paths'), 'utf8')).trim().split('\n')
    ).toEqual(Array(retained ? 3 : 5).fill(file));
  }
);
