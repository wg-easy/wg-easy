import { expect, test, vi } from 'vitest';

import { requestEvent } from '../helpers/request';
import { vpnFixture } from '../helpers/vpn';

import updateInterface from '#server/api/admin/interface/index.post';
import updateDefaults from '#server/api/admin/userconfig.post';
import updateClient from '#server/api/client/[clientId]/index.post';
import { start } from '#server/features/vpn/lifecycle';
import { WG_ENV } from '#server/utils/config';
import { clientUpdateSchemas } from '#shared/contracts/client';
import { dualStackInterfaceUpdateSchemas } from '#shared/contracts/interface';
import { userConfigUpdateSchemas } from '#shared/contracts/userConfig';

const { getCurrentUser } = vi.hoisted(() => ({ getCurrentUser: vi.fn() }));
vi.mock('#server/features/identity/session', () => ({ getCurrentUser }));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));

function post(path: string, body: unknown) {
  const event = requestEvent(`http://localhost/api/${path}`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(body),
  });
  event.context.params = { clientId: '1' };
  return event;
}

async function settingsFixture(kind: typeof WG_ENV.WG_KIND) {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  WG_ENV.WG_KIND = kind;
  WG_ENV.DISABLE_IPV6 = false;
  const { store } = await vpnFixture();
  await store.userConfigs.update({ host: 'vpn.example' });
  await start();
  return store;
}

test('requires a legacy peer to use valid routes, firewall destinations and an endpoint before startup', async () => {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  WG_ENV.WG_KIND = 'wireguard';
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await store.clients.update(1, {
    serverAllowedIps: ['+192.0.2.0/24', '-192.0.2.1'],
    allowedIps: ['office/255.255.255.0'],
    serverEndpoint: 'vpn_peer:domain # office',
  });
  vi.spyOn(console, 'error').mockImplementation(() => {});
  await start();
  expect(manager.cold).not.toHaveBeenCalled();

  const form = await store.clients.getPublic(1);
  await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
    status: 400,
  });
  const repaired = {
    serverAllowedIps: ['192.0.2.0/24'],
    allowedIps: ['198.51.100.0/24'],
    firewallIps: ['198.51.100.8:53/udp'],
    serverEndpoint: 'localhost:51820',
  };
  await updateClient(post('client/1', { ...form, ...repaired }));
  expect(manager.cold.mock.lastCall?.[0].clients[0]).toMatchObject(repaired);
});

test.each(['wireguard', 'amneziawg'] as const)(
  '%s preserves an existing empty Allowed IPs policy on endpoint repair',
  async (kind) => {
    const store = await settingsFixture(kind);
    await store.clients.update(1, { allowedIps: [] });
    const form = {
      ...(await store.clients.getPublic(1)),
      serverEndpoint: '192.0.2.10:51820',
    };
    await updateClient(post('client/1', form));
    expect(await store.clients.getPublic(1)).toMatchObject({
      allowedIps: [],
      serverEndpoint: form.serverEndpoint,
    });

    await store.clients.update(1, { allowedIps: null });
    await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
      status: 400,
    });
    expect((await store.clients.getPublic(1))?.allowedIps).toBeNull();
  }
);

test('a stale client form cannot undo a newer repair and the owner check runs first', async () => {
  const store = await settingsFixture('wireguard');
  await store.clients.update(1, {
    expiresAt: 'Fri, 01 Jan 2038 00:00:00 GMT',
    jMin: 20,
    jMax: null,
  });
  const form = { ...(await store.clients.getPublic(1)), name: 'Stale edit' };
  await updateClient(post('client/1', { ...form, name: 'Repaired', jMax: 30 }));
  getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
  await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
    status: 403,
  });
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
    status: 400,
    message: 'validation.junkSizeBounds',
  });
  expect(await store.clients.getPublic(1)).toMatchObject({
    name: 'Repaired',
    jMax: 30,
  });
});

test.each(['full', 'common-only'] as const)(
  'WireGuard %s edits preserve dormant AmneziaWG fields from an older database',
  async (form) => {
    const store = await settingsFixture('wireguard');
    const junk = { jMin: 20, jMax: null, i1: 'old signature' };
    await store.interfaces.update(junk);
    await store.clients.update(1, junk);
    await store.userConfigs.update({ defaultJMin: 20, defaultJMax: null });
    const network = await store.interfaces.get();
    const client = (await store.clients.getPublic(1))!;
    const defaults = await store.userConfigs.get();

    const networkForm =
      form === 'full'
        ? network
        : dualStackInterfaceUpdateSchemas.wireguard.parse(network);
    const clientForm =
      form === 'full' ? client : clientUpdateSchemas.wireguard.parse(client);
    const defaultsForm =
      form === 'full'
        ? defaults
        : userConfigUpdateSchemas.wireguard.parse(defaults);
    await updateInterface(
      post('admin/interface', { ...networkForm, port: 52000 })
    );
    await updateClient(post('client/1', { ...clientForm, name: 'Renamed' }));
    await updateDefaults(
      post('admin/userconfig', {
        ...defaultsForm,
        host: 'new.example',
      })
    );

    expect(await store.interfaces.get()).toMatchObject({
      ...junk,
      port: 52000,
    });
    expect(await store.clients.getPublic(1)).toMatchObject({
      ...junk,
      name: 'Renamed',
    });
    expect(await store.userConfigs.get()).toMatchObject({
      defaultJMin: 20,
      defaultJMax: null,
      host: 'new.example',
    });
  }
);

test.each(['wireguard', 'amneziawg'] as const)(
  '%s validates shared fields and enforces the IPv6 MTU minimum in dual-stack mode',
  async (kind) => {
    const store = await settingsFixture(kind);
    const network = await store.interfaces.get();
    const client = await store.clients.getPublic(1);
    const defaults = await store.userConfigs.get();
    await expect(
      updateInterface(post('admin/interface', { ...network, mtu: 1100 }))
    ).rejects.toMatchObject({ status: 400, message: 'validation.ipv6Mtu' });
    await expect(
      updateClient(post('client/1', { ...client, persistentKeepalive: 1.5 }))
    ).rejects.toMatchObject({ status: 400 });
    await expect(
      updateDefaults(post('admin/userconfig', { ...defaults, port: 0 }))
    ).rejects.toMatchObject({ status: 400 });
    WG_ENV.DISABLE_IPV6 = true;
    await updateInterface(post('admin/interface', { ...network, mtu: 1100 }));
    expect((await store.interfaces.get()).mtu).toBe(1100);
  }
);

test.each(['wireguard', 'amneziawg'] as const)(
  '%s persists valid AmneziaWG preparation and rejects newly invalid edits',
  async (kind) => {
    const store = await settingsFixture(kind);
    const expiresAt = 'Fri, 01 Jan 2038 00:00:00 GMT';
    await store.clients.update(1, { expiresAt });
    const network = await store.interfaces.get();
    const client = await store.clients.getPublic(1);
    const defaults = await store.userConfigs.get();

    function updateJunkSizes(jMax: number | null) {
      const junk = { jMin: 20, jMax };
      return [
        updateInterface(post('admin/interface', { ...network, ...junk })),
        updateClient(post('client/1', { ...client, ...junk })),
        updateDefaults(
          post('admin/userconfig', {
            ...defaults,
            defaultJMin: 20,
            defaultJMax: jMax,
          })
        ),
      ];
    }
    await Promise.all(updateJunkSizes(30));
    await Promise.all(
      updateJunkSizes(null).map((request) =>
        expect(request).rejects.toMatchObject({
          status: 400,
          message: 'validation.junkSizeBounds',
        })
      )
    );
    expect(await store.interfaces.get()).toMatchObject({ jMin: 20, jMax: 30 });
    expect(await store.clients.getPublic(1)).toMatchObject({
      jMin: 20,
      jMax: 30,
      expiresAt,
    });
    expect(await store.userConfigs.get()).toMatchObject({
      defaultJMin: 20,
      defaultJMax: 30,
    });
  }
);

test.each([
  ['jC', 'defaultJC', 7],
  ['jMin', 'defaultJMin', 30],
  ['jMax', 'defaultJMax', 1000],
] as const)(
  'only allows fractional %s and %s while unchanged',
  async (field, defaultField, value) => {
    const store = await settingsFixture('amneziawg');
    const legacy = value + 0.5;
    await store.clients.update(1, { jMin: 0, jMax: 1100, [field]: legacy });
    await store.userConfigs.update({
      defaultJMin: 0,
      defaultJMax: 1100,
      [defaultField]: legacy,
    });
    const form = { ...(await store.clients.getPublic(1)), name: 'Renamed' };
    const defaults = {
      ...(await store.userConfigs.get()),
      host: 'new.example',
    };
    const client = (n: number) =>
      updateClient(post('client/1', { ...form, [field]: n }));
    const config = (n: number) =>
      updateDefaults(
        post('admin/userconfig', { ...defaults, [defaultField]: n })
      );

    await client(legacy);
    await config(legacy);
    expect(await store.clients.getPublic(1)).toMatchObject({
      name: form.name,
      [field]: legacy,
    });
    expect(await store.userConfigs.get()).toMatchObject({
      host: defaults.host,
      [defaultField]: legacy,
    });
    for (const edit of [client, config]) {
      await expect(edit(legacy + 1)).rejects.toMatchObject({ status: 400 });
      await edit(value);
      await expect(edit(legacy)).rejects.toMatchObject({ status: 400 });
    }
    expect((await store.clients.getPublic(1))?.[field]).toBe(value);
    expect((await store.userConfigs.get())[defaultField]).toBe(value);
  }
);

test('allows an active AmneziaWG interface to retain legacy values while changing other fields', async () => {
  const store = await settingsFixture('amneziawg');
  await store.interfaces.update({ jC: 0, h1: '0' });
  const network = await store.interfaces.get();
  await updateInterface(
    post('admin/interface', { ...network, port: 52001, s1: 15 })
  );
  expect(await store.interfaces.get()).toMatchObject({
    jC: 0,
    h1: '0',
    port: 52001,
    s1: 15,
  });
  await store.interfaces.update({ jC: 4 });
  await expect(
    updateInterface(post('admin/interface', network))
  ).rejects.toMatchObject({ status: 400 });
});
