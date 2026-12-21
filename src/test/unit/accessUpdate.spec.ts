import { expect, test } from 'vitest';

import { restartAndVerify, simulatedHost } from '../helpers/simulatedHost';
import { testKey } from '../helpers/wireguardKeys';

import * as clients from '#server/features/vpn/clients';
import * as lifecycle from '#server/features/vpn/lifecycle';
import { roles } from '#shared/utils/permissions';

const admin = { id: 1, role: roles.ADMIN };
const occupy = 'echo 51901 > "$WG_TEST_HOST/occupied"';

test('revoking a failed gateway proposal clears only the routing notice', async () => {
  const { store, driver, control, live } = await simulatedHost();
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  await control('fault', 'read-routes');
  await expect(
    lifecycle.commitClient(admin, (tx) =>
      tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
    )
  ).rejects.toThrow('read-routes');
  expect((await status()).routingRestartReason).toContain('default routes');
  await control('fault');
  await clients.apply(admin, 1, 'disable');
  expect(await live()).toMatchObject({
    generation: driver.original,
    peers: [],
  });
  expect(await status()).toMatchObject({
    restartRequired: false,
    routingRestartReason: undefined,
    syncReason: expect.stringContaining('read-routes'),
  });
  await lifecycle.maintain();
  expect((await status()).syncReason).toBeUndefined();
});

test('disabling a proposed gateway cancels its notice, disabling the serving gateway needs a restart', async () => {
  const { store, driver, live, observe } = await simulatedHost('', {
    gateway: true,
  });
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  const initial = await observe();
  await lifecycle.commitClient(admin, (tx) =>
    tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
  );
  expect((await status()).restartReason).toContain('default routes');
  await lifecycle.maintain();
  await clients.apply(admin, 1, 'disable');
  expect(await live()).toMatchObject({
    generation: driver.original,
    peers: [],
  });
  expect(await observe()).toEqual(initial);
  expect((await status()).restartReason).toBeUndefined();

  await clients.apply(admin, 1, 'enable');
  await lifecycle.restart();
  const serving = await live();
  expect(serving.generation.linkGroup).not.toBe(driver.original.linkGroup);
  expect(serving.peers).toEqual([
    `${driver.key} 0.0.0.0/0 10.8.0.42/32 ${driver.ipv6}/128`,
  ]);
  await clients.apply(admin, 1, 'disable');
  expect(await live()).toEqual({ ...serving, peers: [] });
  expect(await status()).toMatchObject({
    restartRequired: true,
    restartReason: expect.stringContaining('default routes'),
    syncReason: undefined,
  });
});

for (const backend of ['kernel', 'userspace']) {
  test(`${backend} keeps a rotated client disabled across PreDown rejection and retry`, async () => {
    const { driver, control, store, observe, live } = await simulatedHost(
      occupy,
      { backend }
    );
    const original = await observe();
    const rotated = testKey(52);
    const peers = [`${rotated} 10.8.0.42/32 ${driver.ipv6}/128`];
    await control('fault', 'after:peers');
    await expect(
      lifecycle.commit(
        (tx) => tx.clients.update(1, { publicKey: rotated }),
        'peer'
      )
    ).rejects.toMatchObject({
      message: expect.stringContaining('after:peers'),
      outcome: { generation: 'retained', syncPending: true },
    });
    expect((await store.clients.get(1))?.publicKey).toBe(rotated);
    // The driver removed the old key, then lost the reply before adding its replacement.
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers: [],
    });
    await control('fault', 'read-routes');
    await expect(
      lifecycle.commit((tx) => tx.interfaces.update({ port: 51901 }), 'live')
    ).rejects.toThrow('read-routes');
    await lifecycle.stageCidrs({
      ipv4Cidr: '10.91.0.0/24',
      ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
    });
    await control('fault');
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: {
        generation: 'retained',
        ready: false,
        syncPending: true,
        restartRequired: true,
      },
    });
    const rejected = {
      ...original,
      hookRuns: 1,
      ready: false,
      syncPending: true,
      restartRequired: true,
    };
    expect(await observe()).toEqual(rejected);
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers,
    });
    await store.interfaces.update({ mtu: 1280.5 });
    await clients.apply(admin, 1, 'disable');
    expect(await store.clients.get(1)).toMatchObject({
      enabled: false,
      publicKey: rotated,
    });
    expect(await observe()).toEqual(rejected);
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers: [],
    });
    await store.interfaces.update({ mtu: 1400 });
    await lifecycle.maintain();
    expect(await observe()).toEqual({ ...rejected, syncPending: false });
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers: [],
    });
    await driver.step('release');
    await restartAndVerify(driver, []);
  });
}

test('a rebuild cannot silently regrant an earlier key from an unconfirmed rotation', async () => {
  const { store, driver, control, live } = await simulatedHost();
  const first = (await store.clients.get(1))!;
  await control('fault', 'after:peers');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { publicKey: testKey(52) }),
      'peer'
    )
  ).rejects.toThrow('after:peers');
  await control('fault');
  // The saved assignment alone cannot establish that the earlier key was removed.
  await store.clients.insert({
    ...first,
    id: 2,
    ipv4Address: '10.8.0.3',
    ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
  });
  // Force a real observation failure. A disputed assignment alone can be
  // withdrawn and verified without suspending the serving tunnel.
  await control('fault', 'read-device');
  await expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
    status: 503,
    data: { committed: true },
  });
  await control('fault');
  expect((await store.clients.get(1))?.enabled).toBe(false);
  expect(await lifecycle.tunnelReady()).toBe(false);
  expect(await live(false)).toEqual({
    generation: driver.original,
    port: 51820,
    peers: [],
  });
  // A verified, empty peer set can release the earlier key. A rebuild
  // itself cannot grant it, even though client 2 has saved that assignment.
  await lifecycle.maintain();
  expect(await lifecycle.tunnelReady()).toBe(true);
  const rebuilt = await live();
  expect(rebuilt.generation.linkGroup).not.toBe(driver.original.linkGroup);
  expect(rebuilt).toMatchObject({ port: 51820, peers: [] });
  expect((await store.clients.get(2))?.publicKey).toBe(first.publicKey);
  await store.clients.update(2, { publicKey: testKey(53) });
  await lifecycle.maintain();
  expect(await lifecycle.tunnelReady()).toBe(true);
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).syncReason
  ).toBeUndefined();
  expect((await live()).peers).toEqual([
    `${testKey(53)} 10.8.0.3/32 fdcc:ad94:bacf:61a4::cafe:3/128`,
  ]);
});
