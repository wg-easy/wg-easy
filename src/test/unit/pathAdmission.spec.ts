import { mkdir, readFile, rmdir, unlink, writeFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, onTestFinished, test } from 'vitest';

import { vpnDatabaseFixture } from '../helpers/database';
import { checkSequence, earlyConflict } from '../helpers/lifecycleModel';
import {
  disableInHook,
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';
import { simulatedManager } from '../helpers/simulatedManager';
import { testKey } from '../helpers/wireguardKeys';

import { setDatabase } from '#db';
import { createStore } from '#db/store';
import * as lifecycle from '#server/features/vpn/lifecycle';
import { WG_ENV } from '#server/utils/config';

function ipv4Only() {
  const saved = WG_ENV.DISABLE_IPV6;
  WG_ENV.DISABLE_IPV6 = true;
  onTestFinished(() => {
    WG_ENV.DISABLE_IPV6 = saved;
  });
}

async function readLink(dir: string) {
  return JSON.parse(await readFile(join(dir, 'link.json'), 'utf8'));
}

async function roamedLink(dir: string, peer = 0) {
  const link = await readLink(dir);
  link.Device.Peers[peer].Endpoint = { IP: '198.51.100.8', Port: 51821 };
  return JSON.stringify(link);
}

function repairSnapshot(path: string, key: string, endpoint: string) {
  const snapshot = { namespace: 'simulated', peers: { [key]: endpoint } };
  return writeFile(path, JSON.stringify(snapshot) + '\n  ', { mode: 0o600 });
}

async function snapshotPeers(path: string): Promise<Record<string, string>> {
  return JSON.parse(await readFile(path, 'utf8')).peers;
}

const stagedPath = {
  endpoint: '10.91.0.99:51821',
  uplink: JSON.stringify({ prefix: '10.91.0.99/32', mtu: 1500 }),
  remove: 'cd "$WG_TEST_HOST" && rm .wg-easy/go-learned-wg0 uplink',
};

const secondPeer = {
  id: 2,
  name: 'B',
  publicKey: testKey(79),
  ipv4Address: '10.8.0.3',
  ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
};

test.each([
  ['none', 'wg0', '{'],
  ['preDown', 'wg0', '{'],
  ['postDown', 'wg0', '{'],
  ['postDown', 'wg0', '{"namespace":"simulated","peers":{}}junk'],
  ['postDown', 'wg-old', '{"namespace":"simulated","peers":{}}\n{}'],
] as const)(
  'rejects a corrupt endpoint snapshot before shutdown with hook %s for %s and contents %s',
  async (hook, name, contents) => {
    const { dir, driver, store, observe, live } = await simulatedHost(
      hook === 'preDown' ? 'true' : '',
      {
        noDownHook: hook === 'none',
        postDown: hook === 'postDown' ? 'true' : '',
      }
    );
    const staged = await driver.step('save');
    const snapshot = join(dir, '.wg-easy/go-learned-' + name);
    await writeFile(snapshot, contents, { mode: 0o600 });
    await store.clients.setEnabled([1], false);

    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringMatching(
        new RegExp(`decode endpoint snapshot for ${name}: \\S`)
      ),
      outcome: {
        generation: 'retained',
        ready: true,
        accessConfirmed: true,
        restartRequired: true,
      },
    });
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers: [],
    });
    expect(await observe()).toMatchObject({
      ready: true,
      address: staged.address,
      profile: staged.profile,
      publications: 0,
      hookRuns: 0,
      restartRequired: true,
    });

    expect(await readFile(snapshot, 'utf8')).toBe(contents);
    await unlink(snapshot);
    const next = await driver.step('restart');
    expect(next.generation.linkGroup).not.toBe(driver.original.linkGroup);
    expect(next).toMatchObject({
      port: 51901,
      address: '10.91.0.2',
      peers: [],
      ready: true,
      publications: 1,
      hookRuns: hook === 'none' ? 0 : 1,
      restartRequired: false,
    });
  }
);

const recordAfterDeletion =
  'test ! -e "$WG_TEST_HOST/link.json" && echo gone >> "$WG_TEST_HOST/post"';

test.each([
  ['absent', ''],
  ['no-op', 'true'],
  ['observable', recordAfterDeletion],
] as const)(
  'retains the link when PreDown leaves an unreadable snapshot with %s PostDown',
  async (kind, postDown) => {
    const { dir, driver, control, live, observe } = await simulatedHost(
      disableInHook + ' && mkdir "$WG_TEST_HOST/.wg-easy/go-learned-wg0"',
      { postDown }
    );
    const staged = await driver.step('save');
    await control('post');
    const post = () => readFile(join(dir, 'post'), 'utf8');

    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringMatching(/wg0.*unsafe/),
      outcome: {
        generation: 'retained',
        ready: false,
        accessConfirmed: true,
        restartRequired: true,
      },
    });
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers: [],
    });
    expect(await observe()).toMatchObject(unpublishedAfterDown(staged.profile));
    expect(await post()).toBe('');

    await rmdir(join(dir, '.wg-easy/go-learned-wg0'));
    await restartAndVerify(driver, []);
    expect(await post()).toBe(kind === 'observable' ? 'gone\n' : '');
  }
);

test.each([
  ['immediate retry', 'wg0', false],
  ['maintenance', 'wg0', false],
  ['clean shutdown', 'wg0', false],
  ['clean shutdown', 'wg-old', false],
  ['maintenance', 'wg0', true],
  ['maintenance', 'wg-old', true],
  ['clean shutdown', 'wg0', true],
] as const)(
  'checks a silent peer’s repair after %s (%s, another peer roams=%s)',
  async (action, name, roam) => {
    const { dir, driver, control, store } = await simulatedHost('', {
      learned: roam || name === 'wg-old' ? '198.51.100.9:51821' : '',
    });
    if (roam) {
      await store.clients.insert({
        ...(await store.clients.get(1))!,
        ...secondPeer,
      });
    }
    await driver.step('save');
    const snapshot = join(dir, '.wg-easy/go-learned-' + name);
    await writeFile(snapshot, '{', { mode: 0o600 });
    await expect(lifecycle.restart()).rejects.toThrow(
      'decode endpoint snapshot for ' + name
    );
    await repairSnapshot(snapshot, driver.key, stagedPath.endpoint);
    if (roam) {
      await control('link.json', await roamedLink(dir, 1));
    }
    if (action === 'maintenance') {
      await lifecycle.maintain();
    } else if (action === 'clean shutdown') {
      await lifecycle.stop();
    }

    const current = join(dir, '.wg-easy/go-learned-wg0');
    expect(await snapshotPeers(current)).toEqual({
      [driver.key]: stagedPath.endpoint,
      ...(roam ? { [secondPeer.publicKey]: '198.51.100.8:51821' } : {}),
    });
    await expect(lifecycle.restart()).rejects.toThrow(/conflicting route/);
    await repairSnapshot(current, driver.key, '198.51.100.9:51821');
    await lifecycle.restart();
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test('keeps a silent peer’s endpoint through restart and a later startup conflict', async () => {
  const { endpoint, uplink, remove } = stagedPath;
  const { dir, driver, control, store, observeDevice } = await simulatedHost(
    'true',
    { learned: endpoint }
  );
  await driver.step('save');
  await control('uplink', uplink);
  await restartAndVerify(driver);
  const snapshot = join(dir, '.wg-easy/go-learned-wg0');
  expect(await snapshotPeers(snapshot)).toEqual({ [driver.key]: endpoint });
  await lifecycle.stop();

  // Force verification to preserve the observation before rollback removes
  // the silent device. The next attempt has neither the hook nor the route.
  await store.hooks.update({ postUp: remove });
  await expect(lifecycle.restart()).rejects.toThrow(/conflicting route/);
  expect((await observeDevice()).generation).toBeNull();
  expect(await snapshotPeers(snapshot)).toEqual({ [driver.key]: endpoint });
  await store.hooks.update({ postUp: '' });
  await expect(lifecycle.restart()).rejects.toThrow(/conflicting route/);
});

test('checks a silent peer’s repaired endpoint after PostUp', async () => {
  const { dir, driver, store } = await simulatedHost('', {
    learned: '198.51.100.9:51821',
  });
  await driver.step('save');
  await lifecycle.stop();
  await repairSnapshot(join(dir, 'repair'), driver.key, stagedPath.endpoint);
  await store.hooks.update({
    postUp: 'cd "$WG_TEST_HOST" && mv repair .wg-easy/go-learned-wg0',
  });
  await expect(lifecycle.restart()).rejects.toThrow(/conflicting route/);
  await store.hooks.update({ postUp: '' });
  await expect(lifecycle.restart()).rejects.toThrow(/conflicting route/);
});

test.each(['none', 'preUp', 'postUp'])(
  'retires stale hints when starting without peers (snapshot moved by %s)',
  async (hook) => {
    const { dir, store } = await simulatedHost('', {
      learned: '198.51.100.8:51821',
    });
    await lifecycle.stop();
    const snapshot = join(dir, '.wg-easy/go-learned-wg0');
    expect(await readFile(snapshot, 'utf8')).toContain('198.51.100.8:51821');

    await store.clients.setEnabled([1], false);
    if (hook !== 'none') {
      await store.hooks.update({
        [hook]:
          'cd "$WG_TEST_HOST/.wg-easy" && mv go-learned-wg0 go-learned-wg-old',
      });
    }
    await lifecycle.restart();
    expect(await lifecycle.tunnelReady()).toBe(true);
    await expect(readFile(snapshot)).rejects.toMatchObject({ code: 'ENOENT' });
    await expect(
      readFile(join(dir, '.wg-easy/go-learned-wg-old'))
    ).rejects.toMatchObject({
      code: 'ENOENT',
    });
  }
);

test('keeps a silent peer’s repair when PreDown removes the snapshot at shutdown', async () => {
  const { dir, driver } = await simulatedHost(
    'rm "$WG_TEST_HOST/.wg-easy/go-learned-wg0"',
    { learned: '198.51.100.9:51821' }
  );
  await driver.step('save');
  const snapshot = join(dir, '.wg-easy/go-learned-wg0');
  await repairSnapshot(snapshot, driver.key, stagedPath.endpoint);
  await lifecycle.stop();
  await expect(lifecycle.restart()).rejects.toThrow(/conflicting route/);
});

test('uses the live endpoint after shutdown even if it matches the last save before a repair', async () => {
  const { dir, driver, control } = await simulatedHost('', {
    noDownHook: true,
  });
  await driver.step('save');
  const link = await readLink(dir);
  link.Device.Peers[0].Endpoint = { IP: '10.91.0.99', Port: 51821 };
  await control('link.json', JSON.stringify(link));
  await lifecycle.maintain();

  const snapshot = join(dir, '.wg-easy/go-learned-wg0');
  expect((await snapshotPeers(snapshot))[driver.key]).toBe(stagedPath.endpoint);
  await writeFile(snapshot, '{', { mode: 0o600 });
  await expect(lifecycle.restart()).rejects.toThrow(
    /endpoint snapshot for wg0/
  );
  await repairSnapshot(snapshot, driver.key, '198.51.100.9:51821');
  await lifecycle.stop();
  await expect(lifecycle.restart()).rejects.toThrow(/conflicting route/);
});

test.each([1, 2])(
  'retires a withdrawn peer’s repaired endpoint on shutdown after %i rejected restart attempts',
  async (attempts) => {
    const { dir, driver, store, live } = await simulatedHost();
    await driver.step('save');
    await store.clients.setEnabled([1], false);
    const snapshot = join(dir, '.wg-easy/go-learned-wg0');
    await writeFile(snapshot, '{', { mode: 0o600 });
    for (let attempt = 0; attempt < attempts; attempt++) {
      await expect(lifecycle.restart()).rejects.toThrow(
        /endpoint snapshot for wg0/
      );
      expect((await live()).peers).toEqual([]);
    }
    await repairSnapshot(snapshot, driver.key, stagedPath.endpoint);
    await lifecycle.stop();
    await expect(readFile(snapshot)).rejects.toMatchObject({ code: 'ENOENT' });
  }
);

test.each(['disabled', 'configured', 'configured with a corrupt snapshot'])(
  'retires the last repaired endpoint when its peer is %s',
  async (change) => {
    const corrupt = change === 'configured with a corrupt snapshot';
    const { dir, driver } = await simulatedHost('', {
      learned: corrupt ? '198.51.100.9:51821' : '',
    });
    const snapshot = join(dir, '.wg-easy/go-learned-wg0');
    const repair = () =>
      repairSnapshot(snapshot, driver.key, stagedPath.endpoint);
    const update = () =>
      change === 'disabled'
        ? driver.step('disable')
        : lifecycle.commit(
            (tx) =>
              tx.clients.update(1, { serverEndpoint: '198.51.100.8:51821' }),
            'peer'
          );
    if (corrupt) {
      await writeFile(snapshot, '{', { mode: 0o600 });
      await expect(update()).rejects.toThrow(
        /decode endpoint snapshot for wg0/
      );
      expect(await readFile(snapshot, 'utf8')).toBe('{');
      await repair();
    } else {
      await repair();
      await update();
      await expect(readFile(snapshot)).rejects.toMatchObject({
        code: 'ENOENT',
      });
    }
    await lifecycle.stop();
    await expect(readFile(snapshot)).rejects.toMatchObject({ code: 'ENOENT' });
  }
);

test('uses a repaired snapshot for a silent peer and prefers a fresh observation on retry', async () => {
  const { dir, driver, control } = await simulatedHost(
    'mkdir "$WG_TEST_HOST/.wg-easy/go-learned-wg-old"',
    { postDown: 'true' }
  );
  await driver.step('save');
  await expect(lifecycle.restart()).rejects.toMatchObject({
    message: expect.stringMatching(/wg-old.*unsafe/),
    outcome: { generation: 'retained', ready: false },
  });
  const snapshot = join(dir, '.wg-easy/go-learned-wg-old');
  await rmdir(snapshot);
  await repairSnapshot(snapshot, driver.key, stagedPath.endpoint);
  await expect(lifecycle.restart()).rejects.toThrow(/conflicting route/);
  await control('link.json', await roamedLink(dir));
  await restartAndVerify(driver);
  expect((await readLink(dir)).Device.Peers[0].Endpoint).toBeNull();
  const hints = await snapshotPeers(join(dir, '.wg-easy/go-learned-wg0'));
  expect(hints[driver.key]).toBe('198.51.100.8:51821');
});

test.each(['missing', 'down'])(
  'reports a %s link when a snapshot fails after PreDown',
  async (state) => {
    const change = state === 'missing' ? 'rm link.json' : 'mv down link.json';
    const { dir, driver, control, observeDevice } = await simulatedHost(
      'cd "$WG_TEST_HOST" && mkdir .wg-easy/go-learned-wg0 && ' + change,
      { postDown: recordAfterDeletion }
    );
    await driver.step('save');
    await control(
      'down',
      JSON.stringify({ ...(await readLink(dir)), Up: false })
    );
    await control('post');
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringMatching(/wg0.*unsafe/),
      outcome: {
        generation: state === 'missing' ? 'absent' : 'unknown',
        ready: false,
        restartRequired: true,
      },
    });
    expect(await observeDevice(false)).toMatchObject({
      generation: state === 'missing' ? null : driver.original,
    });
    expect(await readFile(join(dir, 'post'), 'utf8')).toBe('');
    await rmdir(join(dir, '.wg-easy/go-learned-wg0'));
    await restartAndVerify(driver);
    expect(await readFile(join(dir, 'post'), 'utf8')).toBe('gone\n');
  }
);

const corruptSnapshot = `umask 077 && echo '{' > "$WG_TEST_HOST/.wg-easy/go-learned-wg0"`;

test('preserves a corrupt snapshot written by PostUp when starting without peers', async () => {
  const { dir, store } = await simulatedHost();
  await lifecycle.stop();
  await store.clients.setEnabled([1], false);
  await store.hooks.update({ postUp: corruptSnapshot });
  await expect(lifecycle.restart()).rejects.toThrow(
    /decode endpoint snapshot for wg0/
  );
  expect(await readFile(join(dir, '.wg-easy/go-learned-wg0'), 'utf8')).toBe(
    '{\n'
  );
});

test.each([
  ['missing', 'false', null],
  [
    'corrupt',
    corruptSnapshot + ' && false',
    /decode endpoint snapshot for wg0/,
  ],
  [
    'unsafe former',
    'mkdir "$WG_TEST_HOST/.wg-easy/go-learned-wg-old" && false',
    /wg-old.*unsafe/,
  ],
] as const)(
  'finishes teardown and holds for inspection when PreDown fails (snapshot %s)',
  async (kind, preDown, snapshotError) => {
    const { dir, driver, observeDevice } = await simulatedHost(preDown, {
      postDown: recordAfterDeletion,
    });
    await driver.step('save');
    const restart = lifecycle.restart();
    await expect(restart).rejects.toMatchObject({
      message: expect.stringContaining('PreDown failed'),
      outcome: { generation: 'absent', ready: false, inspectionHold: true },
    });
    if (snapshotError) {
      await expect(restart).rejects.toThrow(snapshotError);
    }
    expect((await observeDevice()).generation).toBeNull();
    expect(await readFile(join(dir, 'post'), 'utf8')).toBe('gone\n');
    if (kind === 'corrupt') {
      const path = join(dir, '.wg-easy/go-learned-wg0');
      expect(await readFile(path, 'utf8')).toBe('{\n');
      await unlink(path);
    } else if (kind === 'unsafe former') {
      await rmdir(join(dir, '.wg-easy/go-learned-wg-old'));
    }
    await restartAndVerify(driver);
    expect(await readFile(join(dir, 'post'), 'utf8')).toBe('gone\n');
  }
);

test.each([
  ['maintenance', 'before'],
  ['maintenance', 'during'],
  ['shutdown', 'before'],
  ['shutdown', 'during'],
] as const)(
  'preserves a corrupt snapshot through %s when a peer roams %s PreDown',
  async (action, when) => {
    const before = when === 'before';
    const { dir, driver, control, live, observeDevice } = await simulatedHost(
      before
        ? 'true'
        : 'cd "$WG_TEST_HOST" && mv roamed link.json && ' + corruptSnapshot,
      { postDown: recordAfterDeletion }
    );
    const staged = await driver.step('save');
    await control(before ? 'link.json' : 'roamed', await roamedLink(dir));
    await control('post');
    const snapshot = join(dir, '.wg-easy/go-learned-wg0');
    if (before) {
      await writeFile(snapshot, '{\n', { mode: 0o600 });
    }
    const failure = /decode endpoint snapshot for wg0/;
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringMatching(failure),
      outcome: { generation: 'retained', ready: before },
    });
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers: staged.peers,
    });
    if (action === 'shutdown') {
      await expect(lifecycle.stop()).rejects.toThrow(
        'Tunnel manager exited (1)'
      );
      expect((await observeDevice()).generation).toBeNull();
    } else {
      await expect(lifecycle.maintain()).rejects.toThrow(failure);
      expect((await live()).generation).toEqual(driver.original);
    }
    expect(await readFile(snapshot, 'utf8')).toBe('{\n');
    await expect(lifecycle.restart()).rejects.toThrow(failure);
    expect(await readFile(join(dir, 'post'), 'utf8')).toBe(
      action === 'shutdown' ? 'gone\n' : ''
    );
    await repairSnapshot(snapshot, driver.key, '198.51.100.9:51821');
    await restartAndVerify(driver);
    expect(await readFile(join(dir, 'post'), 'utf8')).toBe('gone\n');
    expect((await snapshotPeers(snapshot))[driver.key]).toBe(
      action === 'shutdown' ? '198.51.100.9:51821' : '198.51.100.8:51821'
    );
  }
);

test.each([
  'roaming',
  'silent',
  'roaming during PreDown',
  'roaming during failed PreDown',
])(
  'recovers a peer after repairing a rename on a reopened volume (%s)',
  async (peer) => {
    const failedHook = peer === 'roaming during failed PreDown';
    const duringHook = failedHook || peer === 'roaming during PreDown';
    const { dir, control, interruptStats } = await simulatedManager();
    const { db, store } = await vpnDatabaseFixture(
      'file:' + join(dir, 'wg-easy.db')
    );
    const first = (await store.clients.get(1))!;
    await store.clients.insert({ ...first, ...secondPeer });
    await control('runs');
    const runs = () => readFile(join(dir, 'runs'), 'utf8');
    await store.hooks.update({
      preUp: '',
      postUp: '',
      preDown: duringHook
        ? 'cd "$WG_TEST_HOST" && echo pre >> runs && mv roamed link.json && mkdir .wg-easy/go-learned-wg-new' +
          (failedHook ? ' && false' : '')
        : 'echo pre >> "$WG_TEST_HOST/runs"',
      postDown:
        'test ! -e "$WG_TEST_HOST/link.json" && echo gone >> "$WG_TEST_HOST/runs"',
    });
    await lifecycle.start();
    if (peer !== 'silent') {
      await control(duringHook ? 'roamed' : 'link.json', await roamedLink(dir));
    }
    await interruptStats();
    await lifecycle.stop();
    await store.hooks.update({ preDown: '', postDown: '' });
    await store.interfaces.update({ name: 'wg-new' });
    WG_ENV.WG_INTERFACE = 'wg-new';
    setDatabase(createStore(db, 'wg-new'));
    onTestFinished(() => {
      WG_ENV.WG_INTERFACE = 'wg0';
    });
    const target = join(dir, '.wg-easy/go-learned-wg-new');
    if (!duringHook) {
      await writeFile(target, '{', { mode: 0o600 });
    }
    const restart = lifecycle.restart();
    await expect(restart).rejects.toThrow(/wg-new: \S/);
    expect(await lifecycle.tunnelReady()).toBe(false);
    if (failedHook) {
      await expect(restart).rejects.toMatchObject({
        message: expect.stringContaining('PreDown failed'),
        outcome: { generation: 'absent', inspectionHold: true },
      });
      expect(await runs()).toBe('pre\ngone\n');
      await lifecycle.stop();
      await rmdir(target);
    } else if (duringHook) {
      expect(await runs()).toBe('pre\n');
      await expect(lifecycle.stop()).rejects.toThrow(
        'Tunnel manager exited (1)'
      );
      expect(await runs()).toBe('pre\ngone\n');
      await rmdir(target);
    } else {
      expect(await runs()).toBe('');
      expect(await readFile(target, 'utf8')).toBe('{');
      await lifecycle.stop();
      // The inherited device can disappear before the next process opens the volume.
      await unlink(join(dir, 'link.json'));
    }
    await repairSnapshot(target, secondPeer.publicKey, '198.51.100.9:51821');
    await lifecycle.restart();
    expect(await lifecycle.tunnelReady()).toBe(true);
    expect(await runs()).toBe('pre\ngone\n');
    expect((await readLink(dir)).Device.Name).toBe('wg-new');
    expect(await snapshotPeers(target)).toEqual({
      ...(peer === 'silent' ? {} : { [first.publicKey]: '198.51.100.8:51821' }),
      [secondPeer.publicKey]: '198.51.100.9:51821',
    });
  }
);

test.each(['warm restart', 'cold start', 'cold start with PreUp'])(
  '%s uses one DNS answer for both peer ports and the route MTU',
  async (scenario) => {
    const warm = scenario === 'warm restart';
    const { dir, driver, control, store, observe } = await simulatedHost(
      warm ? 'test "$(cat "$WG_TEST_HOST/dns")" = 10.91.0.77' : '',
      { automaticMTU: true }
    );
    await driver.step('save');
    if (!warm) {
      await lifecycle.stop();
    }
    await store.clients.update(1, { serverEndpoint: 'peer.test:51821' });
    await store.clients.insert({
      ...(await store.clients.get(1))!,
      ...secondPeer,
      serverEndpoint: 'peer.test:51822',
    });
    // Only the second peer uses this narrow uplink. A second lookup would
    // send either peer into the replacement tunnel's connected pool.
    await control(
      'uplink',
      JSON.stringify({ prefix: '198.51.100.77/32', peerPort: 51822, mtu: 1450 })
    );
    await control('next-dns', '10.91.0.77');
    if (scenario === 'cold start with PreUp') {
      await control('dns');
      await store.hooks.update({
        preUp:
          'test ! -s "$WG_TEST_HOST/dns" && echo 198.51.100.77 > "$WG_TEST_HOST/dns"',
      });
    } else {
      await control('dns', '198.51.100.77');
    }
    if (warm) {
      await lifecycle.restart();
    } else {
      await lifecycle.start();
    }
    expect(await readFile(join(dir, 'dns'), 'utf8')).toBe('10.91.0.77');
    expect(await observe()).toMatchObject({
      ready: true,
      publications: 1,
      hookRuns: 1,
    });
    const link = await readLink(dir);
    expect(link.Addresses).toContain('10.91.0.1/24');
    expect(link.Device.Peers).toMatchObject([
      { Endpoint: { IP: '198.51.100.77', Port: 51821 } },
      { Endpoint: { IP: '198.51.100.77', Port: 51822 } },
    ]);
    expect(link.MTU).toBe(1390);
    expect(
      (await readFile(join(dir, 'wg0.conf'), 'utf8')).match(/^Endpoint = .+$/gm)
    ).toEqual(['Endpoint = peer.test:51821', 'Endpoint = peer.test:51822']);
  }
);

test("checks a global endpoint's zone against the selected replacement driver", async () => {
  // A primary interface name cannot occupy all 16 bytes of IFNAMSIZ.
  const missingZone = 'wg-absent-fixture';
  const { driver, control, store, dir } = await simulatedHost('', {
    backend: 'userspace',
    rejectMessage: missingZone,
  });
  await control('driver', 'kernel');
  const staged = await driver.step('save');
  // The endpoint is already saved when the first restart reads SQLite.
  await store.clients.update(1, {
    serverEndpoint: `[2001:db8::1%${missingZone}]:51821`,
  });
  const endpoint = async () => (await readLink(dir)).Device.Peers[0].Endpoint;
  const serving = {
    generation: driver.original,
    port: 51820,
    peers: staged.peers,
    address: staged.address,
    profile: staged.profile,
    gateways: staged.gateways,
    publications: 0,
    hookRuns: 0,
    ready: true,
    restartRequired: true,
  };
  await expect(driver.step('restart')).resolves.toMatchObject({
    ...serving,
    rejected: true,
    syncPending: true,
  });
  expect(await endpoint()).toBeNull();
  // The serving userspace driver can apply the endpoint without the zone.
  await expect(driver.step('maintain')).resolves.toMatchObject({
    ...serving,
    syncPending: false,
  });
  const applied = { IP: '2001:db8::1', Port: 51821 };
  expect(await endpoint()).toMatchObject(applied);
  await expect(driver.step('restart')).resolves.toMatchObject({
    ...serving,
    rejected: true,
    syncPending: true,
  });
  await control('driver', 'userspace');
  await restartAndVerify(driver);
  expect(await endpoint()).toMatchObject(applied);
});

test.each([
  { seed: 12, phase: 'preDown' },
  { seed: 13, phase: 'postDown' },
] as const)(
  'retains a silent peer hint after $phase removes its journal and host route',
  async ({ phase, seed }) => {
    await checkSequence(seed, earlyConflict, async () => {
      const { endpoint, uplink, remove } = stagedPath;
      const { driver, dir, control } = await simulatedHost(
        phase === 'preDown' ? remove : '',
        {
          postDown: phase === 'postDown' ? remove : '',
          learned: endpoint,
          rejectMessage: 'conflicting route',
        }
      );
      await control('uplink', uplink);
      return {
        ...driver,
        conflict: phase,
        async step(action) {
          if (action === 'release') {
            await control('uplink', uplink);
          }
          const result = await driver.step(action);
          const link = await readLink(dir);
          expect(link.Device.Peers[0].Endpoint).toBeNull();
          if (result.publications) {
            const hints = await snapshotPeers(
              join(dir, '.wg-easy/go-learned-wg0')
            );
            expect(hints[driver.key]).toBe(endpoint);
          }
          return result;
        },
      };
    });
  }
);

test.each(['preDown', 'postDown'])(
  'rechecks the IPv4 path selected by the staged port after %s',
  async (phase) => {
    ipv4Only();
    const endpoint = '198.51.100.77:51821';
    const uplink = (mtu: number) =>
      JSON.stringify({
        prefix: '198.51.100.77/32',
        port: 51901,
        peerPort: 51821,
        mtu,
      });
    const narrow = `echo '${uplink(100)}' > "$WG_TEST_HOST/uplink"`;
    const retained = phase === 'preDown';
    const { dir, driver, control, observe } = await simulatedHost(
      retained ? narrow : '',
      {
        postDown: retained ? '' : narrow,
        rejectMessage: 'automatic MTU',
        automaticMTU: true,
      }
    );
    await lifecycle.commit(
      (tx) => tx.clients.update(1, { serverEndpoint: endpoint }),
      'peer'
    );
    async function expectTransport(mtu: number) {
      const link = await readLink(dir);
      expect(link.Device.Peers[0].Endpoint).toMatchObject({
        IP: '198.51.100.77',
        Port: 51821,
      });
      expect(link.MTU).toBe(mtu);
    }
    const original = await driver.step('save');
    await expectTransport(1440);

    // Repairing a snapshot under a former name must still leave the
    // hook free to change the route on the next attempt.
    const snapshot = join(dir, '.wg-easy/go-learned-wg-old');
    await mkdir(snapshot);
    await expect(lifecycle.restart()).rejects.toThrow(/wg-old.*unsafe/);
    expect(await observe()).toMatchObject({ ready: true, hookRuns: 0 });
    await rmdir(snapshot);

    let generation: typeof driver.original | undefined;
    for (let attempt = 0; attempt < 2; attempt++) {
      const current = await driver.step('restart');
      expect(current).toMatchObject({
        rejected: true,
        ready: !retained,
        address: '10.8.0.42',
        publications: 0,
        profile: original.profile,
        peers: original.peers,
        port: 51820,
        hookRuns: 1,
        restartRequired: true,
      });
      generation ??= current.generation;
      expect(current.generation).toEqual(generation);
      expect(generation.index === driver.original.index).toBe(retained);
      await expectTransport(1440);
    }
    await control('uplink', uplink(1450));
    const result = await driver.step('restart');
    expect(result).toMatchObject({
      rejected: false,
      ready: true,
      port: 51901,
      peers: [driver.key + ' 10.91.0.2/32'],
      address: '10.91.0.2',
      profile: ['Address = 10.91.0.2/32'],
      publications: 1,
      hookRuns: 1,
      restartRequired: false,
    });
    expect(result.generation.index).not.toBe(generation!.index);
    await expectTransport(1390);
  }
);

test('exposes a narrow uplink when the serving IPv4 pool departs and permits PreUp repair', async () => {
  ipv4Only();
  const { dir, driver, control, store } = await simulatedHost('', {
    rejectMessage: 'automatic MTU',
  });
  // Finish the only down hook so the hidden uplink is knowable before teardown.
  await lifecycle.restart();
  const original = await driver.step('save');
  const route = (mtu: number) => JSON.stringify({ prefix: '10.8.0.0/16', mtu });
  await control('uplink', route(100));
  await store.clients.update(1, { serverEndpoint: '10.8.0.77:51821' });
  await store.interfaces.update({ mtu: null });
  for (let attempt = 0; attempt < 2; attempt++) {
    expect(await driver.step('restart')).toMatchObject({
      rejected: true,
      ready: true,
      generation: original.generation,
      port: 51820,
      peers: original.peers,
      address: '10.8.0.42',
      profile: original.profile,
      publications: 0,
      hookRuns: 1,
    });
    const link = await readLink(dir);
    expect(link.Addresses).toEqual(['10.8.0.1/24']);
    expect(link.MTU).toBe(1420);
  }
  await store.hooks.update({
    preUp: `echo '${route(1450)}' > "$WG_TEST_HOST/uplink"`,
  });
  const next = await driver.step('restart');
  expect(next.generation.index).not.toBe(original.generation.index);
  expect(next).toMatchObject({
    rejected: false,
    ready: true,
    port: 51901,
    address: '10.91.0.2',
    publications: 1,
    peers: [driver.key + ' 10.91.0.2/32'],
    profile: ['Address = 10.91.0.2/32'],
  });
  const link = await readLink(dir);
  expect(link.Addresses).toEqual(['10.91.0.1/24']);
  expect(link.MTU).toBe(1390);
});
