import { mkdir, readFile, rmdir, unlink, writeFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, onTestFinished, test } from 'vitest';

import { checkSequence, earlyConflict } from '../helpers/lifecycleModel';
import { restartAndVerify, simulatedHost } from '../helpers/simulatedHost';
import { testKey } from '../helpers/wireguardKeys';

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

test.each([
  ['none', '{', /wg0.*unexpected EOF/],
  ['preDown', '{', /wg0.*unexpected EOF/],
  ['postDown', '{', /wg0.*unexpected EOF/],
  ['postDown', '{"namespace":"simhost","peers":{}}junk', /wg0.*trailing data/],
] as const)(
  'rejects a corrupt endpoint snapshot before shutdown with hook %s and contents %s',
  async (hook, contents, cause) => {
    const { dir, driver, store, observe, live } = await simulatedHost(
      hook === 'preDown' ? 'true' : '',
      {
        noDownHook: hook === 'none',
        postDown: hook === 'postDown' ? 'true' : '',
      }
    );
    const staged = await driver.step('save');
    const snapshot = join(dir, '.wg-easy/go-learned-wg0');
    await writeFile(snapshot, contents, { mode: 0o600 });
    await store.clients.setEnabled([1], false);

    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringMatching(cause),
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
      id: 2,
      name: 'B',
      publicKey: testKey(79),
      ipv4Address: '10.8.0.3',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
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
      const endpoint = '10.91.0.99:51821';
      const route = JSON.stringify({ prefix: '10.91.0.99/32', mtu: 1500 });
      const remove = 'cd "$WG_TEST_HOST" && rm .wg-easy/go-learned-wg0 uplink';
      const { driver, dir, control } = await simulatedHost(
        phase === 'preDown' ? remove : '',
        {
          postDown: phase === 'postDown' ? remove : '',
          learned: endpoint,
          rejectMessage: 'conflicting route',
        }
      );
      await control('uplink', route);
      return {
        ...driver,
        conflict: phase,
        async step(action) {
          if (action === 'release') {
            await control('uplink', route);
          }
          const result = await driver.step(action);
          const link = await readLink(dir);
          expect(link.Device.Peers[0].Endpoint).toBeNull();
          if (result.publications) {
            const hints = JSON.parse(
              await readFile(join(dir, '.wg-easy/go-learned-wg0'), 'utf8')
            );
            expect(hints.peers[driver.key]).toBe(endpoint);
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
