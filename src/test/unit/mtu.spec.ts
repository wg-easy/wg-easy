import { expect, test } from 'vitest';

import { vpnDatabaseFixture } from '../helpers/database';

import { generateClientConfig } from '#server/features/vpn/configuration';
import { ClientUpdateSchema } from '#shared/contracts/client';
import { InterfaceUpdateSchema } from '#shared/contracts/interface';
import { UserConfigUpdateSchema } from '#shared/contracts/userConfig';
import { MtuSchema } from '#shared/contracts/validation';

test('accepts automatic MTU or a value from 1024 to 9000', () => {
  expect(MtuSchema.parse(null)).toBeNull();
  for (const mtu of [1024, 9000]) {
    expect(MtuSchema.parse(mtu)).toBe(mtu);
  }
  for (const mtu of [0, 1023, 1400.5, 9001, 'invalid']) {
    expect(MtuSchema.safeParse(mtu).success).toBe(false);
  }
});

test.each([false, true])(
  'client downloads include only an explicit MTU (Amnezia=%s)',
  async (amnezia) => {
    const { store } = await vpnDatabaseFixture();
    const network = await store.interfaces.get();
    const defaults = { ...(await store.userConfigs.get()), defaultMtu: 1420 };
    const client = (await store.clients.get(1))!;
    const download = (mtu: number | null) =>
      generateClientConfig(network, defaults, { ...client, mtu }, { amnezia });

    expect(download(1280)).toContain('\nMTU = 1280\n');
    expect(download(null)).not.toMatch(/^MTU\s*=/m);
  }
);

test('persists automatic MTU for the interface, client and new-client defaults', async () => {
  const { store } = await vpnDatabaseFixture();
  await store.clients.update(1, { mtu: 1280 });
  const network = await store.interfaces.get();
  const client = (await store.clients.get(1))!;
  const defaults = await store.userConfigs.get();
  await store.interfaces.update(
    InterfaceUpdateSchema.parse({
      ...network,
      h1: '5',
      h2: '6',
      h3: '7',
      h4: '8',
      mtu: null,
    })
  );
  await store.clients.update(
    1,
    ClientUpdateSchema.parse({ ...client, mtu: null })
  );
  await store.userConfigs.update(
    UserConfigUpdateSchema.parse({
      ...defaults,
      host: 'vpn.example.com',
      defaultMtu: null,
    })
  );

  expect((await store.interfaces.get()).mtu).toBeNull();
  expect((await store.clients.get(1))?.mtu).toBeNull();
  expect((await store.userConfigs.get()).defaultMtu).toBeNull();
});
