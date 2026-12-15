import { expect, test } from 'vitest';

import { simulatedHost } from '../helpers/simulatedHost';
import { testKey } from '../helpers/wireguardKeys';

import * as clients from '#server/features/vpn/clients';
import * as lifecycle from '#server/features/vpn/lifecycle';
import { roles } from '#shared/utils/permissions';

const admin = { id: 1, role: roles.ADMIN };
const occupy = 'echo 51901 > "$WG_TEST_HOST/occupied"';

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
    const next = await driver.step('restart');
    expect(next.generation.linkGroup).not.toBe(driver.original.linkGroup);
    expect(next).toMatchObject({
      port: 51901,
      address: '10.91.0.2',
      publications: 1,
      hookRuns: 1,
      ready: true,
      restartRequired: false,
      syncPending: false,
      peers: [],
    });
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
  await expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
    status: 503,
    data: { committed: true },
  });
  expect((await store.clients.get(1))?.enabled).toBe(false);
  expect(await lifecycle.tunnelReady()).toBe(false);
  expect(await live(false)).toEqual({
    generation: driver.original,
    port: 51820,
    peers: [],
  });
  await expect(lifecycle.maintain()).rejects.toThrow('removal');
  expect(await lifecycle.tunnelReady()).toBe(false);
  await store.clients.update(2, { publicKey: testKey(53) });
  await lifecycle.maintain();
  expect(await lifecycle.tunnelReady()).toBe(true);
  expect((await live()).peers).toEqual([
    `${testKey(53)} 10.8.0.3/32 fdcc:ad94:bacf:61a4::cafe:3/128`,
  ]);
});
