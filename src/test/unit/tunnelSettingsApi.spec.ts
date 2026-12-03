import { expect, test, vi } from 'vitest';

import { requestEvent } from '../helpers/request';
import { vpnFixture } from '../helpers/vpn';

import updateInterface from '#server/api/admin/interface/index.post';
import updateDefaults from '#server/api/admin/userconfig.post';
import updateClient from '#server/api/client/[clientId]/index.post';
import { start } from '#server/features/vpn/lifecycle';
import { WG_ENV } from '#server/utils/config';

vi.mock('#server/features/identity/session', () => ({
  getCurrentUser: () => ({ id: 1, role: 1 }),
}));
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
  WG_ENV.WG_KIND = kind;
  WG_ENV.DISABLE_IPV6 = false;
  const { store } = await vpnFixture();
  await store.userConfigs.update({ host: 'vpn.example' });
  await start();
  return store;
}

test('WireGuard edits preserve dormant AmneziaWG fields from an older database', async () => {
  const store = await settingsFixture('wireguard');
  const junk = { jMin: 20, jMax: null, i1: 'old signature' };
  await store.interfaces.update(junk);
  await store.clients.update(1, junk);
  await store.userConfigs.update({ defaultJMin: 20, defaultJMax: null });
  const network = await store.interfaces.get();
  const client = await store.clients.getPublic(1);
  const defaults = await store.userConfigs.get();

  await updateInterface(
    post('admin/interface', { ...network, port: 52000, jMin: null })
  );
  await updateClient(
    post('client/1', { ...client, name: 'Renamed', i1: undefined })
  );
  await updateDefaults(
    post('admin/userconfig', {
      ...defaults,
      host: 'new.example',
      defaultJMax: 10,
    })
  );

  expect(await store.interfaces.get()).toMatchObject({ ...junk, port: 52000 });
  expect(await store.clients.getPublic(1)).toMatchObject({
    ...junk,
    name: 'Renamed',
  });
  expect(await store.userConfigs.get()).toMatchObject({
    defaultJMin: 20,
    defaultJMax: null,
    host: 'new.example',
  });
});

test.each(['wireguard', 'amneziawg'] as const)(
  '%s validates shared fields and enforces the IPv6 MTU minimum in dual-stack mode',
  async (kind) => {
    const store = await settingsFixture(kind);
    const network = await store.interfaces.get();
    const client = await store.clients.getPublic(1);
    const defaults = await store.userConfigs.get();
    await expect(
      updateInterface(post('admin/interface', { ...network, mtu: 1100 }))
    ).rejects.toMatchObject({ status: 400 });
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
  '%s accepts complete API edits that configure AmneziaWG',
  async (kind) => {
    const store = await settingsFixture(kind);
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
    if (kind === 'amneziawg') {
      await Promise.all(
        updateJunkSizes(null).map((request) =>
          expect(request).rejects.toMatchObject({ status: 400 })
        )
      );
    }
    await Promise.all(updateJunkSizes(30));
    expect(await store.interfaces.get()).toMatchObject({ jMin: 20, jMax: 30 });
    expect(await store.clients.getPublic(1)).toMatchObject({
      jMin: 20,
      jMax: 30,
    });
    expect(await store.userConfigs.get()).toMatchObject({
      defaultJMin: 20,
      defaultJMax: 30,
    });
  }
);
