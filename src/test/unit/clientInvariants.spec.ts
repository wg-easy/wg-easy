import { describe, expect, onTestFinished, test } from 'vitest';

import { testKeyPair } from '../helpers/wireguardKeys';
import { vpnFixture } from '../helpers/vpn';

import * as vpn from '#server/features/vpn/lifecycle';
import * as clients from '#server/features/vpn/clients';
import * as settings from '#server/features/vpn/interface';
import { roles } from '#shared/utils/permissions';
import { ClientUpdateSchema } from '#shared/contracts/client';
import { InterfaceCidrUpdateSchema } from '#shared/contracts/interface';
import { WG_ENV } from '#server/utils/config';

const admin = { id: 1, role: roles.ADMIN };

describe('client access and addresses', () => {
  test('rejects expired edits and creation without saving or applying them', async () => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, { enabled: false, expiresAt: '2000-01-01' });
    const before = await store.clients.get(1);
    await expect(
      clients.update(
        admin,
        1,
        ClientUpdateSchema.parse({ ...before, enabled: true })
      )
    ).rejects.toMatchObject({ status: 422 });
    await expect(
      clients.create(admin, { name: 'Expired', expiresAt: '2000-01-01' })
    ).rejects.toMatchObject({ status: 422 });
    expect(await store.clients.get(1)).toEqual(before);
    expect(await store.clients.getAll()).toHaveLength(1);
    expect(manager.applyTunnel).not.toHaveBeenCalled();
    expect(manager.startTunnel).not.toHaveBeenCalled();
  });

  test.each([null, '2099-01-01'])(
    'allows expiration to be corrected while enabling (%s)',
    async (expiresAt) => {
      const { store } = await vpnFixture();
      await store.clients.update(1, {
        enabled: false,
        expiresAt: '2000-01-01',
      });
      await clients.update(
        admin,
        1,
        ClientUpdateSchema.parse({
          ...(await store.clients.get(1)),
          enabled: true,
          expiresAt,
        })
      );
      expect(await store.clients.get(1)).toMatchObject({
        enabled: true,
        expiresAt,
      });
    }
  );

  test('allows editing a disabled expired client', async () => {
    const { store } = await vpnFixture();
    await clients.update(
      admin,
      1,
      ClientUpdateSchema.parse({
        ...(await store.clients.get(1)),
        enabled: false,
        expiresAt: '2000-01-01',
        name: 'Archived',
      })
    );
    expect(await store.clients.get(1)).toMatchObject({
      enabled: false,
      name: 'Archived',
    });
  });

  test.each([
    ['ipv4Address', '10.8.0.0'],
    ['ipv4Address', '10.8.0.1'],
    ['ipv4Address', '10.8.0.255'],
    ['ipv6Address', 'fdcc:ad94:bacf:61a4:0:0:cafe:1'],
  ])('rejects reserved address %s=%s', async (field, address) => {
    const { store, manager } = await vpnFixture();
    const before = await store.clients.get(1);
    await expect(
      clients.update(
        admin,
        1,
        ClientUpdateSchema.parse({ ...before, [field]: address })
      )
    ).rejects.toMatchObject({ status: 422 });
    expect(await store.clients.get(1)).toEqual(before);
    expect(manager.applyTunnel).not.toHaveBeenCalled();
    expect(manager.startTunnel).not.toHaveBeenCalled();
  });

  test('normalizes edits and checks duplicates against legacy IPv6 spelling', async () => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, {
      ipv6Address: 'FDCC:AD94:BACF:61A4:0:0:CAFE:2',
    });
    const id = await clients.create(admin, { name: 'Second', expiresAt: null });
    expect((await store.clients.get(id))?.ipv6Address).toBe(
      'fdcc:ad94:bacf:61a4::cafe:3'
    );
    manager.applyTunnel.mockClear();
    await expect(
      clients.update(
        admin,
        id,
        ClientUpdateSchema.parse({
          ...(await store.clients.get(id)),
          ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:2',
        })
      )
    ).rejects.toMatchObject({ status: 409 });
    expect(manager.applyTunnel).not.toHaveBeenCalled();
    await clients.update(
      admin,
      1,
      ClientUpdateSchema.parse(await store.clients.get(1))
    );
    expect((await store.clients.get(1))?.ipv6Address).toBe(
      'fdcc:ad94:bacf:61a4::cafe:2'
    );
  });

  test('serializes competing address assignments', async () => {
    const { store } = await vpnFixture();
    const id = await clients.create(admin, { name: 'Second', expiresAt: null });
    const results = await Promise.allSettled(
      [1, id].map(async (clientId) =>
        clients.update(
          admin,
          clientId,
          ClientUpdateSchema.parse({
            ...(await store.clients.get(clientId)),
            ipv4Address: '10.8.0.10',
          })
        )
      )
    );
    expect(
      results.filter((result) => result.status === 'fulfilled')
    ).toHaveLength(1);
    expect(
      results.filter((result) => result.status === 'rejected')
    ).toMatchObject([{ reason: { status: 409 } }]);
  });
});

describe('CIDR changes', () => {
  test.each([
    '::2/120',
    'fe80::/64',
    '::ffff:127.0.0.1/128',
    '::ffff:e000:1/128',
  ])('accepts assignable IPv6 gateway %s', (ipv6Cidr) => {
    expect(
      InterfaceCidrUpdateSchema.safeParse({ ipv4Cidr: '10.8.0.0/24', ipv6Cidr })
        .success
    ).toBe(true);
  });

  test.each(['::/120', '0:0:0:0:0:0:0:1/120', 'FF02::10/120'])(
    'preserves client addresses across a rejected IPv6 gateway %s and allows a repair',
    async (ipv6Cidr) => {
      const { store, manager } = await vpnFixture();
      await vpn.start();
      const peers = await store.clients.getAll();
      const original = await store.interfaces.get();
      const cidrs = { ipv4Cidr: '10.91.0.0/24', ipv6Cidr };
      await expect(settings.updateCidr(admin, cidrs)).rejects.toThrow();
      expect(await store.interfaces.get()).toEqual(original);

      // Old versions accepted these pools. Restart must reject them before
      // recovery removes the working interface or commits the new addresses.
      await store.interfaces.update(cidrs);
      manager.recover.mockClear();
      manager.startTunnel.mockClear();
      await expect(vpn.restart()).rejects.toMatchObject({
        status: 422,
        message: 'Invalid saved address pools: ipv6Cidr',
      });
      expect(manager.recover).not.toHaveBeenCalled();
      expect(manager.startTunnel).not.toHaveBeenCalled();
      expect(await store.clients.getAll()).toEqual(peers);

      await settings.updateCidr(admin, { ...cidrs, ipv6Cidr: 'fd91::/64' });
      await vpn.restart();
      expect(await store.clients.get(1)).toMatchObject({
        ipv4Address: '10.91.0.2',
        ipv6Address: 'fd91::2',
      });
      expect(manager.startTunnel).toHaveBeenCalledOnce();
    }
  );

  test('starts and edits IPv4-only settings with an unused multicast IPv6 pool', async () => {
    const { store, manager } = await vpnFixture();
    const disabled = WG_ENV.DISABLE_IPV6;
    WG_ENV.DISABLE_IPV6 = true;
    onTestFinished(() => {
      WG_ENV.DISABLE_IPV6 = disabled;
    });
    const ipv6Cidr = 'ff02::10/120';
    await store.interfaces.update({ ipv6Cidr });
    await vpn.start();
    expect(manager.startTunnel).toHaveBeenCalledWith(
      expect.objectContaining({ disableIpv6: true })
    );
    await settings.updateCidr(admin, { ipv4Cidr: '10.91.0.0/24', ipv6Cidr });
    await vpn.restart();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.91.0.2');
  });

  test('rejects a pending IPv6 subnet too small for the existing peers', async () => {
    const { store, manager } = await vpnFixture();
    await clients.create(admin, { name: 'Second', expiresAt: null });
    const network = await store.interfaces.get();
    const peers = await store.clients.getAll();
    manager.applyTunnel.mockClear();
    manager.startTunnel.mockClear();

    await expect(
      settings.updateCidr(admin, {
        ipv4Cidr: '192.0.2.0/29',
        ipv6Cidr: 'fd00::/126',
      })
    ).rejects.toThrow('Maximum number of clients reached');

    expect(await store.interfaces.get()).toEqual(network);
    expect(await store.clients.getAll()).toEqual(peers);
    expect(manager.applyTunnel).not.toHaveBeenCalled();
    expect(manager.startTunnel).not.toHaveBeenCalled();
  });

  test('uses the running pool for edits and keeps enough space for every peer after a cold start', async () => {
    const { store, manager } = await vpnFixture();
    await vpn.start();
    const ipv6Cidr = (await store.interfaces.get()).ipv6Cidr;
    manager.applyTunnel.mockClear();
    await settings.updateCidr(admin, { ipv4Cidr: '192.0.2.0/30', ipv6Cidr });
    expect(manager.applyTunnel).not.toHaveBeenCalled();
    await clients.update(
      admin,
      1,
      ClientUpdateSchema.parse({
        ...(await store.clients.get(1)),
        ipv4Address: '10.8.0.10',
      })
    );
    await expect(
      clients.create(admin, { name: 'Second', expiresAt: null })
    ).rejects.toMatchObject({
      status: 422,
      message: expect.stringContaining('192.0.2.0/30'),
    });
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.10');

    await vpn.stop();
    await vpn.start();
    expect((await store.clients.get(1))?.ipv4Address).toBe('192.0.2.2');
    expect((await settings.get(admin)).restartRequired).toBe(false);
  });

  test('allows the former gateway as a client address but rejects the current gateway', async () => {
    const { store, manager } = await vpnFixture();
    const before = await store.clients.get(1);
    await settings.updateCidr(
      admin,
      InterfaceCidrUpdateSchema.parse({
        ipv4Cidr: '10.8.0.15/24',
        ipv6Cidr: 'fdcc:ad94:bacf:61a4::cafe:f/112',
      })
    );
    await vpn.restart();
    expect(await store.clients.get(1)).toMatchObject({
      ipv4Address: before!.ipv4Address,
      ipv6Address: before!.ipv6Address,
    });
    const id = await clients.create(admin, { name: 'Second', expiresAt: null });
    const created = (await store.clients.get(id))!;
    expect(created).toMatchObject({
      ipv4Address: '10.8.0.1',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:1',
    });
    await clients.update(
      admin,
      id,
      ClientUpdateSchema.parse({ ...created, name: 'Edited' })
    );
    const edited = await store.clients.get(id);
    expect(edited?.name).toBe('Edited');
    manager.applyTunnel.mockClear();

    for (const addresses of [
      { ipv4Address: '10.8.0.15' },
      { ipv6Address: 'FDCC:AD94:BACF:61A4:0:0:CAFE:F' },
    ]) {
      await expect(
        clients.update(
          admin,
          id,
          ClientUpdateSchema.parse({
            ...edited,
            ...addresses,
          })
        )
      ).rejects.toMatchObject({ status: 422 });
    }
    expect(await store.clients.get(id)).toEqual(edited);
    expect(manager.applyTunnel).not.toHaveBeenCalled();
  });

  test('moves a client off a new gateway even when the pool is full', async () => {
    const { store } = await vpnFixture();
    await settings.updateCidr(admin, {
      ipv4Cidr: '10.8.0.0/30',
      ipv6Cidr: 'fdcc:ad94:bacf:61a4::cafe:0/126',
    });
    await settings.updateCidr(admin, {
      ipv4Cidr: '10.8.0.2/30',
      ipv6Cidr: 'fdcc:ad94:bacf:61a4::cafe:2/126',
    });
    await vpn.restart();
    expect(await store.clients.get(1)).toMatchObject({
      ipv4Address: '10.8.0.1',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:1',
    });

    await settings.updateCidr(admin, {
      ipv4Cidr: '10.8.0.0/30',
      ipv6Cidr: 'fdcc:ad94:bacf:61a4::cafe:0/126',
    });
    await vpn.restart();
    expect(await store.clients.get(1)).toMatchObject({
      ipv4Address: '10.8.0.2',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:2',
    });
  });

  test('shrinks a fully occupied address pool without needing an extra address', async () => {
    const { store } = await vpnFixture();
    const network = await store.interfaces.get();
    await settings.updateCidr(admin, {
      ipv4Cidr: '10.8.0.0/30',
      ipv6Cidr: network.ipv6Cidr,
    });
    await vpn.restart();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.2');
    expect((await store.interfaces.get()).ipv4Cidr).toBe('10.8.0.0/30');
  });

  test('reassigns out-of-range peers while preserving addresses that still fit', async () => {
    const { store, keys } = await vpnFixture();
    await store.clients.update(1, { ipv4Address: '10.8.0.200' });
    const id = await clients.create(admin, { name: 'Second', expiresAt: null });
    keys.generateKeyPair.mockResolvedValueOnce(testKeyPair(95));
    const third = await clients.create(admin, {
      name: 'Third',
      expiresAt: null,
    });
    const ipv6Cidr = (await store.interfaces.get()).ipv6Cidr;
    await settings.updateCidr(admin, { ipv4Cidr: '10.8.0.0/29', ipv6Cidr });
    await vpn.restart();
    expect((await store.clients.get(id))?.ipv4Address).toBe('10.8.0.2');
    expect((await store.clients.get(third))?.ipv4Address).toBe('10.8.0.3');
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.4');
  });

  test('reassigns IPv6 addresses reserved by a narrower network', async () => {
    const { store } = await vpnFixture();
    await store.clients.update(1, {
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:5',
    });
    await settings.updateCidr(admin, {
      ipv4Cidr: '10.8.0.0/24',
      ipv6Cidr: 'fdcc:ad94:bacf:61a4::cafe:4/126',
    });
    await vpn.restart();
    expect((await store.clients.get(1))?.ipv6Address).toBe(
      'fdcc:ad94:bacf:61a4::cafe:6'
    );
  });
});
