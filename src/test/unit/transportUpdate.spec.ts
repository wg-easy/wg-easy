import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test, vi } from 'vitest';

import { vpnDatabaseFixture } from '../helpers/database';
import { simulatedManager } from '../helpers/simulatedManager';
import { testKey } from '../helpers/wireguardKeys';

import * as clients from '#server/features/vpn/clients';
import { roles } from '#shared/utils/permissions';
import * as lifecycle from '#server/features/vpn/lifecycle';

vi.mock('#server/utils/config', () => ({
  WG_ENV: {
    WG_INTERFACE: 'wg0',
    WG_KIND: 'amneziawg',
    PORT: '51821',
    DISABLE_IPV6: false,
  },
}));

test.each(['kernel', 'userspace'])(
  '%s couples the MTU to a transport reset while applying peer edits',
  async (backend) => {
    const { dir, readDevice } = await simulatedManager(backend);
    const { store } = await vpnDatabaseFixture('file:' + join(dir, 'wg.db'));
    await store.hooks.update({ postUp: '', postDown: '' });
    await store.interfaces.update({ h1: '5', h2: '6', h3: '7', h4: '8' });
    await lifecycle.start();
    const before = await readDevice();
    const observe = async () => {
      const { Device } = JSON.parse(
        await readFile(join(dir, 'link.json'), 'utf8')
      );
      return {
        ...(await readDevice()),
        padding: Device.S4,
        protectionKey: Device.HeaderProtectionKey?.some(Boolean)
          ? Buffer.from(Device.HeaderProtectionKey).toString('base64')
          : null,
        status: lifecycle.interfaceStatus(await store.interfaces.get()),
      };
    };
    await lifecycle.commit(
      (tx) =>
        tx.interfaces.update({
          mtu: 1360,
          s1: 32,
          s2: 24,
          s3: 16,
          s4: 16,
          headerProtectionKey: testKey(89),
        }),
      'live'
    );
    expect(await observe()).toMatchObject({
      ...before,
      mtu: 1360,
      padding: 16,
      protectionKey: testKey(89),
      status: { restartRequired: false },
    });

    const reset = () =>
      lifecycle.commit(async (tx) => {
        await tx.interfaces.update({
          mtu: 1380,
          s4: 12,
          headerProtectionKey: null,
        });
        await tx.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
      }, 'live');
    const kernel = backend === 'kernel';
    const peers = [
      `${testKey(31)} 10.8.0.2/32 192.0.2.0/24 fdcc:ad94:bacf:61a4::cafe:2/128`,
    ];
    await reset();
    const saved = await observe();
    expect(saved).toMatchObject({
      ...before,
      peers,
      mtu: kernel ? 1360 : 1380,
      padding: kernel ? 16 : 12,
      protectionKey: kernel ? testKey(89) : null,
      status: { restartRequired: kernel, syncReason: undefined },
    });
    await reset();
    await lifecycle.maintain();
    expect(await observe()).toEqual(saved);
    const admin = { id: 1, role: roles.ADMIN };
    await lifecycle.commitClient(admin, (tx) =>
      tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
    );
    const staged = await observe();
    expect(staged.status.restartReason).toContain('default routes');
    if (kernel) {
      expect(staged.status.restartReason).toContain('AmneziaWG');
    }
    await clients.apply(admin, 1, 'disable');
    const withdrawn = { ...saved, peers: [] };
    expect(await observe()).toEqual(withdrawn);
    await lifecycle.maintain();
    expect(await observe()).toEqual(withdrawn);
    expect(await store.clients.get(1)).toMatchObject({
      enabled: false,
      ipv4Address: '10.8.0.2',
    });
    await lifecycle.restart();
    const active = await observe();
    expect(active.generation.linkGroup).not.toBe(before.generation.linkGroup);
    expect(active).toMatchObject({
      peers: [],
      mtu: 1380,
      padding: 12,
      protectionKey: null,
      status: { restartRequired: false, syncReason: undefined },
    });
  }
);
