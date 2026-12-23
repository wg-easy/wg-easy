import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test, vi } from 'vitest';

import { post } from '../helpers/request';
import { simulatedHost } from '../helpers/simulatedHost';

import updateInterface from '#server/api/admin/interface/index.post';
import * as clients from '#server/features/vpn/clients';
import { InterfaceUpdateSchema } from '#shared/contracts/interface';
import { roles } from '#shared/utils/permissions';
import * as lifecycle from '#server/features/vpn/lifecycle';

vi.mock('#server/features/identity/session', () => ({
  getCurrentUser: async () => ({ id: 1, role: roles.ADMIN }),
}));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));

function saveInterface(body: unknown) {
  return updateInterface(post('admin/interface', body));
}

test('a departing PostUp MTU override stays with the serving transport', async () => {
  const { store, readDevice } = await simulatedHost('', {
    protocol: 'amneziawg',
    automaticMTU: true,
    noDownHook: true,
  });
  await lifecycle.commit(
    (tx) =>
      tx.hooks.update({
        postUp: `cd "$WG_TEST_HOST" && sed 's/"MTU":1420/"MTU":1400/' link.json > changed && mv changed link.json`,
      }),
    'live'
  );
  await lifecycle.restart();
  const serving = await readDevice();
  expect(serving).toMatchObject({ mtu: 1400, padding: 0 });
  await lifecycle.commit((tx) => tx.hooks.update({ postUp: '' }), 'live');
  const settings = InterfaceUpdateSchema.parse(await store.interfaces.get());
  await expect(
    lifecycle.commitInterface({ ...settings, s4: 160 })
  ).rejects.toThrow(/below the IPv6 minimum.*explicit MTU/);
  expect(await store.interfaces.get()).toMatchObject({ s4: settings.s4 });
  await lifecycle.commitInterface({ ...settings, s4: 64 });
  expect(await readDevice()).toEqual(serving);
  await lifecycle.restart();
  expect(await readDevice()).toMatchObject({ mtu: 1356, padding: 64 });
});

test.each(['kernel', 'userspace'])(
  '%s stages S4 and its MTU while applying peer edits',
  async (backend) => {
    const { store, driver, control, readDevice, dir } = await simulatedHost(
      '',
      {
        protocol: 'amneziawg',
        backend,
        noDownHook: true,
      }
    );
    const before = await readDevice();
    const observe = async () => ({
      ...(await readDevice()),
      status: lifecycle.interfaceStatus(await store.interfaces.get()),
    });
    const settings = InterfaceUpdateSchema.parse(await store.interfaces.get());
    const save = (s4: number | null, mtu: number | null) =>
      lifecycle.commitInterface({ ...settings, s4, mtu });
    const initial = await observe();
    await save(0, before.mtu);
    expect(await observe()).toEqual(initial);
    await save(null, 1360);
    const serving = await observe();
    expect(serving).toMatchObject({
      ...before,
      mtu: 1360,
      padding: 0,
      status: { restartRequired: false },
    });
    await save(0, null);
    expect(await observe()).toMatchObject({
      ...before,
      mtu: 1420,
      status: { restartRequired: false },
    });
    await save(null, 1360);
    await save(16, 1380);
    await lifecycle.maintain();
    expect(await observe()).toMatchObject({
      ...before,
      mtu: 1360,
      padding: 0,
      status: {
        restartReason: expect.stringContaining('AmneziaWG'),
        syncReason: undefined,
      },
    });
    await control('fault', 'read-routes');
    await expect(save(null, 1360)).rejects.toThrow('read-routes');
    await control('fault');
    const admin = { id: 1, role: roles.ADMIN };
    await clients.apply(admin, 1, 'disable');
    expect((await observe()).status).toMatchObject({
      restartRequired: false,
      restartReason: undefined,
      syncReason: expect.stringContaining('read-routes'),
    });
    await lifecycle.maintain();
    await clients.apply(admin, 1, 'enable');
    expect(await observe()).toEqual(serving);
    await save(16, null);
    await lifecycle.commit(
      (tx) =>
        tx.hooks.update({
          preDown: 'cp "$CONFIG_FILE" "$WG_TEST_HOST/served.conf"',
        }),
      'live'
    );
    await lifecycle.restart();
    const active = await observe();
    expect(active.generation.linkGroup).not.toBe(before.generation.linkGroup);
    expect(active).toMatchObject({
      mtu: 1404,
      padding: 16,
      status: { restartRequired: false, syncReason: undefined },
    });

    const reset = () =>
      lifecycle.commit(async (tx) => {
        await tx.interfaces.update({
          mtu: 1380,
          s4: null,
        });
        await tx.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
      }, 'live');
    const peers = [
      `${driver.key} 10.8.0.42/32 192.0.2.0/24 ${driver.ipv6}/128`,
    ];
    await reset();
    const saved = await observe();
    expect(saved).toMatchObject({
      ...active,
      peers,
      status: { restartRequired: true, syncReason: undefined },
    });
    await reset();
    await lifecycle.maintain();
    expect(await observe()).toEqual(saved);
    await lifecycle.commitClient(admin, (tx) =>
      tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
    );
    const staged = await observe();
    expect(staged.status.restartReason).toContain('default routes');
    expect(staged.status.restartReason).toContain('AmneziaWG');
    await clients.apply(admin, 1, 'disable');
    const withdrawn = { ...saved, peers: [] };
    expect(await observe()).toEqual(withdrawn);
    await lifecycle.maintain();
    expect(await observe()).toEqual(withdrawn);
    expect(await store.clients.get(1)).toMatchObject({
      enabled: false,
      ipv4Address: '10.8.0.42',
    });
    const exported = await readFile(join(dir, 'wg0.conf'), 'utf8');
    expect(exported.match(/^(MTU|S4) = .+$/gm)).toEqual(['MTU = 1380']);
    await lifecycle.restart();
    const served = await readFile(join(dir, 'served.conf'), 'utf8');
    expect(served.match(/^(MTU|S4) = .+$/gm)).toEqual(['S4 = 16']);
    const cleared = await observe();
    expect(cleared.generation.linkGroup).not.toBe(active.generation.linkGroup);
    expect(cleared).toMatchObject({
      peers: [],
      mtu: 1380,
      padding: 0,
      status: { restartRequired: false, syncReason: undefined },
    });
  }
);

async function changingEndpoint(
  pathMtu: number,
  protocol: 'amneziawg' | 'wireguard' = 'amneziawg'
) {
  const host = await simulatedHost('', {
    protocol,
    serverEndpoint: 'peer.test:51821',
    dns: '198.51.100.76',
  });
  await host.control(
    'uplink',
    JSON.stringify({ prefix: '198.51.100.77/32', mtu: pathMtu })
  );
  await host.control('dns', '198.51.100.77');
  await host.control('next-dns', '198.51.100.78');
  return host;
}

test.each([
  { mtu: 1400, s4: null, liveMtu: 1400 },
  { mtu: 1440, s4: 16, liveMtu: 1420 },
  { mtu: null, s4: 0, liveMtu: 1420 },
])(
  'AmneziaWG save with MTU $mtu and S4=$s4 applies the first DNS answer per snapshot',
  async ({ mtu, s4, liveMtu }) => {
    // This path fits the serving MTU exactly. Staged S4 and MTU must wait.
    const { readDevice, store } = await changingEndpoint(1480);
    const form = { ...(await store.interfaces.get()), mtu, s4 };
    await saveInterface(form);
    expect(await readDevice()).toMatchObject({
      endpoint: '198.51.100.77:51821',
      mtu: liveMtu,
      padding: 0,
    });
    await saveInterface({ ...form, port: 51901 });
    expect(await readDevice()).toMatchObject({
      endpoint: '198.51.100.78:51821',
    });
  }
);

test('a firewall-only probe leaves the first DNS answer for the live update', async () => {
  const { readDevice, store } = await changingEndpoint(1480, 'wireguard');
  await saveInterface({
    ...(await store.interfaces.get()),
    firewallEnabled: true,
  });
  expect(await readDevice()).toMatchObject({ endpoint: '198.51.100.77:51821' });
});

test('padded automatic MTU ignores a disabled peer still on the device', async () => {
  const { readDevice, store } = await simulatedHost('', {
    protocol: 'amneziawg',
    serverEndpoint: '198.51.100.1:51821',
  });
  const serving = await readDevice();
  const saved = await store.interfaces.get();
  await store.clients.setEnabled([1], false);

  // S4=145 would fit the stale IPv4 path. The empty proposal needs IPv6 headroom.
  await expect(saveInterface({ ...saved, mtu: null, s4: 145 })).rejects.toThrow(
    /S4=145.*below the IPv6 minimum/
  );
  expect(await store.interfaces.get()).toEqual(saved);
  expect(await readDevice()).toEqual(serving);

  await saveInterface({ ...saved, mtu: null, s4: 140 });
  expect(await store.interfaces.get()).toMatchObject({ mtu: null, s4: 140 });
  expect(await readDevice()).toMatchObject({ peers: [], padding: 0 });
});

test('padded automatic MTU checks the proposed path before saving and resolves the live snapshot separately', async () => {
  const { control, readDevice, store } = await changingEndpoint(1360);
  const serving = await readDevice();
  const saved = await store.interfaces.get();
  const form = { ...saved, mtu: null, s4: 32 };
  await expect(saveInterface(form)).rejects.toThrow(
    /S4=32.*below the IPv6 minimum/
  );
  expect(await store.interfaces.get()).toEqual(saved);
  expect(await readDevice()).toEqual(serving);

  await control('next-dns', '198.51.100.79');
  await saveInterface(form);
  expect(await readDevice()).toEqual({
    ...serving,
    endpoint: '198.51.100.79:51821',
  });
});
