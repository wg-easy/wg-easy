import { expect, test, vi } from 'vitest';

import { post, requestEvent } from '../helpers/request';
import { vpnFixture } from '../helpers/vpn';

import getInterface from '#server/api/admin/interface/index.get';
import updateInterface from '#server/api/admin/interface/index.post';
import updateDefaults from '#server/api/admin/userconfig.post';
import createClient from '#server/api/client/index.post';
import updateClient from '#server/api/client/[clientId]/index.post';
import { start, tunnelReady } from '#server/features/vpn/lifecycle';
import { WG_ENV } from '#server/utils/config';
import { clientUpdateSchemas } from '#shared/contracts/client';
import { dualStackInterfaceUpdateSchemas } from '#shared/contracts/interface';
import { userConfigUpdateSchemas } from '#shared/contracts/userConfig';

const { getCurrentUser } = vi.hoisted(() => ({ getCurrentUser: vi.fn() }));
vi.mock('#server/features/identity/session', () => ({ getCurrentUser }));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));

function saveClient(body: unknown) {
  const event = post('client/1', body);
  event.context.params = { clientId: '1' };
  return updateClient(event);
}

async function settingsFixture(kind: typeof WG_ENV.WG_KIND) {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  Object.assign(WG_ENV, { WG_KIND: kind, DISABLE_IPV6: false });
  const { store } = await vpnFixture();
  await store.userConfigs.update({ host: 'vpn.example' });
  await start();
  return store;
}

test('requires a legacy peer to use valid routes, firewall destinations and an endpoint before startup', async () => {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  Object.assign(WG_ENV, { WG_KIND: 'wireguard' });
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
  await expect(saveClient(form)).rejects.toMatchObject({
    status: 400,
  });
  const repaired = {
    serverAllowedIps: ['192.0.2.0/24'],
    allowedIps: ['198.51.100.0/24'],
    firewallIps: ['198.51.100.8:53/udp'],
    serverEndpoint: 'localhost:51820',
  };
  await saveClient({ ...form, ...repaired });
  expect(manager.cold.mock.lastCall?.[0].clients[0]).toMatchObject(repaired);
});

test.each(['wireguard', 'amneziawg'] as const)(
  '%s rejects an empty per-client Allowed IPs override',
  async (kind) => {
    const store = await settingsFixture(kind);
    const form = {
      ...(await store.clients.getPublic(1)),
      allowedIps: [],
    };
    await expect(saveClient(form)).rejects.toMatchObject({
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
  await saveClient({ ...form, name: 'Repaired', jMax: 30 });
  getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
  await expect(saveClient(form)).rejects.toMatchObject({
    status: 403,
  });
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  await expect(saveClient(form)).rejects.toMatchObject({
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
    const dormant = { ...junk, jC: 0, h1: '0', h2: '2147483648' };
    await store.interfaces.update(dormant);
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
    await saveClient({ ...clientForm, name: 'Renamed' });
    await updateDefaults(
      post('admin/userconfig', {
        ...defaultsForm,
        host: 'new.example',
      })
    );

    expect(await store.interfaces.get()).toMatchObject({
      ...dormant,
      port: 52000,
    });
    expect(await store.clients.getPublic(1)).toMatchObject({
      ...junk,
      name: 'Renamed',
    });
    await expect(
      createClient(post('client', { name: 'New client', expiresAt: null }))
    ).resolves.toMatchObject({ success: true });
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
      saveClient({ ...client, persistentKeepalive: 1.5 })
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
        saveClient({ ...client, ...junk }),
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
    const client = (n: number) => saveClient({ ...form, [field]: n });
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

test.each([
  [10, 9, 9, 9],
  [10, null, 10, 11],
  [10.5, 9, 10.5, 11],
  [10.5, null, 0, null],
] as const)(
  'preserves legacy junk sizes (%s, %s) until repaired to (%s, %s)',
  async (min, max, repairedMin, repairedMax) => {
    const store = await settingsFixture('amneziawg');
    await store.clients.update(1, { jMin: min, jMax: max });
    await store.userConfigs.update({ defaultJMin: min, defaultJMax: max });
    const form = { ...(await store.clients.getPublic(1)), name: 'Renamed' };
    const defaults = {
      ...(await store.userConfigs.get()),
      host: 'new.example',
    };
    const client = (jMin: number, jMax: number | null) =>
      saveClient({ ...form, jMin, jMax });
    const config = (defaultJMin: number, defaultJMax: number | null) =>
      updateDefaults(
        post('admin/userconfig', { ...defaults, defaultJMin, defaultJMax })
      );

    await client(min, max);
    await config(min, max);
    expect(await store.clients.getPublic(1)).toMatchObject({
      name: form.name,
      jMin: min,
      jMax: max,
    });
    expect(await store.userConfigs.get()).toMatchObject({
      host: defaults.host,
      defaultJMin: min,
      defaultJMax: max,
    });

    for (const edit of [client, config]) {
      await expect(edit(11, max)).rejects.toMatchObject({ status: 400 });
      await expect(edit(min, 8)).rejects.toMatchObject({ status: 400 });
      await edit(repairedMin, repairedMax);
      getCurrentUser.mockResolvedValueOnce({ id: 2, role: 2 });
      await expect(edit(min, max)).rejects.toMatchObject({ status: 403 });
      await expect(edit(min, max)).rejects.toMatchObject({ status: 400 });
    }
    expect(await store.clients.getPublic(1)).toMatchObject({
      jMin: repairedMin,
      jMax: repairedMax,
    });
    expect(await store.userConfigs.get()).toMatchObject({
      defaultJMin: repairedMin,
      defaultJMax: repairedMax,
    });
  }
);

test('reports invalid junk size bounds and packet defaults before contacting the tunnel manager', async () => {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  Object.assign(WG_ENV, { WG_KIND: 'amneziawg' });
  const { store, manager } = await vpnFixture();
  await store.userConfigs.update({
    defaultJC: 7.5,
    defaultJMin: 20,
    defaultJMax: null,
    defaultI3: 'invalid',
  });
  await start();
  manager.sent.mockClear();
  const create = createClient(
    post('client', { name: 'New client', expiresAt: null })
  );
  await expect(create).rejects.toMatchObject({
    status: 422,
    message: expect.stringContaining('Jmax must be at least Jmin'),
  });
  await expect(create).rejects.toThrow('Jc');
  await expect(create).rejects.toThrow('I3');
  expect(manager.sent).not.toHaveBeenCalled();
  expect(await store.clients.getAll()).toHaveLength(1);
});

test.each([
  ['jC', 0],
  ['jMax', 9],
  ['h1', '0'],
  ['h4', '8-2147483648'],
] as const)(
  'requires repair of unsupported saved AmneziaWG %s before starting or saving',
  async (field, value) => {
    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    Object.assign(WG_ENV, { WG_KIND: 'amneziawg' });
    const { store } = await vpnFixture();
    const valid = {
      jC: 1,
      jMin: 10,
      jMax: 11,
      h1: '5',
      h2: '6',
      h3: '7',
      h4: '8-2147483647',
    };
    const invalid = { ...valid, [field]: value };
    await store.interfaces.update(invalid);
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await start();
    expect(await tunnelReady()).toBe(false);
    const form = await getInterface(
      requestEvent('http://localhost/api/admin/interface')
    );
    expect(form).toMatchObject({
      ...invalid,
      restartReason: expect.stringContaining(field),
    });
    await expect(
      updateInterface(post('admin/interface', { ...form, port: 52001 }))
    ).rejects.toMatchObject({ status: 400 });
    expect(await store.interfaces.get()).toMatchObject({
      ...invalid,
      port: form.port,
    });

    await updateInterface(post('admin/interface', { ...form, ...valid }));
    expect(await store.interfaces.get()).toMatchObject(valid);
    expect(await tunnelReady()).toBe(true);
  }
);
