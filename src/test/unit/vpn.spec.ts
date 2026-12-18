import { describe, expect, test, vi } from 'vitest';

import { keyPair } from '../helpers/wireguardKeys';
import { vpnFixture } from '../helpers/vpn';

import { WG_ENV } from '#server/utils/config';
import { roles } from '#shared/utils/permissions';
import * as vpn from '#server/features/vpn/lifecycle';
import * as clients from '#server/features/vpn/clients';
import * as settings from '#server/features/vpn/interface';
import * as provisioning from '#server/features/vpn/provisioning';
import * as queries from '#server/features/vpn/queries';
import { ClientQuerySchema } from '#shared/contracts/client';

const admin = { id: 1, role: roles.ADMIN };

describe('VPN operations', () => {
  test.each([-1, 0, 1])(
    'cleans up one-time links at their deadline without changing peer access (offset %i ms)',
    async (offset) => {
      const { store, manager } = await vpnFixture();
      const deadline = Date.parse('2026-10-27T00:00:00Z');
      vi.spyOn(Date, 'now').mockReturnValue(deadline + offset);
      await store.oneTimeLinks.save(
        1,
        'download-token',
        new Date(deadline).toISOString()
      );
      await vpn.start();
      manager.cold.mockClear();
      manager.serving.mockClear();
      const peer = await store.clients.get(1);

      await vpn.maintain();

      const link = await store.oneTimeLinks.getByToken('download-token');
      if (offset < 0) {
        expect(link).toBeDefined();
      } else {
        expect(link).toBeUndefined();
      }
      expect(await store.clients.get(1)).toEqual(peer);
      expect(manager.cold).not.toHaveBeenCalled();
      expect(manager.serving).not.toHaveBeenCalled();
    }
  );

  // The Go manager checks its own wall clock. Keep the fixture in its
  // future while stepping the application's clock across the deadline.
  const day = `${new Date().getUTCFullYear() + 1}-10-27`;
  describe.each([day, `${day}T00:00:00.000Z`, `${day}T02:00:00+02:00`])(
    'expiry represented as %s',
    (expiresAt) => {
      test.each([-1, 0, 1])(
        'startup, listing, enabling, and maintenance agree at deadline offset %i ms',
        async (offset) => {
          const { store, manager } = await vpnFixture();
          vi.spyOn(Date, 'now').mockReturnValue(
            Date.parse(`${day}T00:00:00Z`) + offset
          );
          await store.interfaces.update({ firewallEnabled: true });
          await store.clients.update(1, {
            expiresAt,
            serverAllowedIps: ['192.0.2.0/24'],
          });
          const expired = offset >= 0;

          await vpn.start();
          expect(manager.cold.mock.lastCall?.[0].clients).toHaveLength(
            expired ? 0 : 1
          );
          expect(manager.cold.mock.lastCall?.[0].replyFamilies).toEqual(
            expired ? [] : ['IPv4']
          );
          expect(manager.check).not.toHaveBeenCalled();

          for (const expiry of ['expired', 'expiring'] as const) {
            const result = await queries.list(
              admin,
              ClientQuerySchema.parse({ expiry })
            );
            expect(result.clients.some(({ id }) => id === 1)).toBe(
              expiry === 'expired' ? expired : !expired
            );
          }

          for (const enable of [
            () => clients.apply(admin, 1, 'enable'),
            () => clients.bulk(admin, { action: 'enable', clientIds: [1] }),
          ]) {
            if (expired) {
              await expect(enable()).rejects.toMatchObject({ status: 422 });
            } else {
              await enable();
            }
          }
          await vpn.maintain();
          expect((await store.clients.get(1))?.enabled).toBe(!expired);
        }
      );
    }
  );

  test('keeps CIDR and every address unchanged if allocation fails', async () => {
    const { manager, store } = await vpnFixture();
    const network = await store.interfaces.get();
    const beforeClients = await store.clients.getAll();
    await expect(
      settings.updateCidr(admin, {
        ipv4Cidr: '192.0.2.0/32',
        ipv6Cidr: network.ipv6Cidr,
      })
    ).rejects.toThrow();
    expect(await store.interfaces.get()).toEqual(network);
    expect(await store.clients.getAll()).toEqual(beforeClients);
    expect(manager.cold).not.toHaveBeenCalled();
  });

  test.each([
    ['details', queries.get],
    ['configuration', provisioning.download],
    ['one-time link', provisioning.generateOneTimeLink],
  ] as const)(
    '%s does not disclose whether an unowned client exists',
    async (_name, operation) => {
      const { store, manager } = await vpnFixture();
      await vpn.start();
      manager.cold.mockClear();
      manager.peerStats.mockClear();
      const before = await store.clients.getAll();
      const actor = { id: 2, role: roles.CLIENT };
      for (const id of [1, 999]) {
        await expect(operation(actor, id)).rejects.toMatchObject({
          status: 403,
          statusText: 'Permission denied',
        });
      }
      expect(await store.clients.getAll()).toEqual(before);
      expect(manager.peerStats).not.toHaveBeenCalled();
      expect(manager.cold).not.toHaveBeenCalled();
    }
  );

  test('returns the complete authorized client configuration', async () => {
    const { store } = await vpnFixture();
    const download = await provisioning.download(admin, 1);
    expect(download.filename).toBe('Client.conf');
    expect(download.contents).toContain('PrivateKey = private');
    await store.clients.update(1, { postDown: 'echo café\0echo next' });
    await expect(provisioning.download(admin, 1)).rejects.toThrow(/PostDown/);
  });

  test('rejects unknown one-time links', async () => {
    await vpnFixture();
    await expect(
      provisioning.redeemOneTimeLink("' OR 1=1 --")
    ).rejects.toMatchObject({ status: 404 });
  });

  test('only explicit reissue renews a one-time link for five minutes', async () => {
    const { store } = await vpnFixture();
    const now = Date.now();
    const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
    await provisioning.generateOneTimeLink(admin, 1);
    const [client] = await store.clients.getAll();
    const token = client!.oneTimeLink!.oneTimeLink;

    clock.mockReturnValue(now + 300_000);
    await expect(provisioning.redeemOneTimeLink(token)).rejects.toMatchObject({
      status: 410,
    });

    await provisioning.generateOneTimeLink(admin, 1);
    clock.mockReturnValue(now + 599_999);
    await provisioning.redeemOneTimeLink(token);
    clock.mockReturnValue(now + 600_000);
    await expect(provisioning.redeemOneTimeLink(token)).rejects.toMatchObject({
      status: 410,
    });
  });

  test.each([
    {
      deadline: 'redemption grace period',
      firstDownload: 60_000,
      expiry: 70_000,
    },
    { deadline: 'original lifetime', firstDownload: 299_000, expiry: 300_000 },
  ])(
    'repeated downloads cannot extend the $deadline',
    async ({ firstDownload, expiry }) => {
      const { store } = await vpnFixture();
      const now = Date.now();
      const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
      await provisioning.generateOneTimeLink(admin, 1);
      const [client] = await store.clients.getAll();
      const token = client!.oneTimeLink!.oneTimeLink;

      const expected = await provisioning.download(admin, 1);
      clock.mockReturnValue(now + firstDownload);
      expect(await provisioning.redeemOneTimeLink(token)).toEqual(expected);
      clock.mockReturnValue(now + expiry - 1);
      expect(await provisioning.redeemOneTimeLink(token)).toEqual(expected);
      clock.mockReturnValue(now + expiry);
      await expect(provisioning.redeemOneTimeLink(token)).rejects.toMatchObject(
        {
          status: 410,
        }
      );
    }
  );

  test('initializes keys and AWG parameters before starting the runtime', async () => {
    const { manager, store } = await vpnFixture();
    vi.spyOn(WG_ENV, 'WG_KIND', 'get').mockReturnValue('amneziawg');
    await store.interfaces.update({
      h1: '0',
      h2: '0',
      h3: '0',
      h4: '0',
      privateKey: '---default---',
      publicKey: '---default---',
    });
    await vpn.start();
    expect(await store.interfaces.get()).toMatchObject({
      privateKey: keyPair.privateKey,
      publicKey: keyPair.publicKey,
    });
    const initialized = await store.interfaces.get();
    expect(
      new Set([initialized.h1, initialized.h2, initialized.h3, initialized.h4])
        .size
    ).toBe(4);
    expect(manager.cold.mock.lastCall?.[0].device.amnezia).toMatchObject({
      H1: initialized.h1,
      H2: initialized.h2,
      H3: initialized.h3,
      H4: initialized.h4,
    });
    expect(manager.cold.mock.lastCall?.[0].device.privateKey).toBe(
      keyPair.privateKey
    );
    await vpn.stop();
    expect(manager.close).toHaveBeenCalledOnce();
  });

  test('preserves an explicit zero AmneziaWG header across application starts', async () => {
    const { manager, store } = await vpnFixture();
    vi.spyOn(WG_ENV, 'WG_KIND', 'get').mockReturnValue('amneziawg');
    const headers = { h1: '0', h2: '6', h3: '7', h4: '8' };
    await store.interfaces.update(headers);
    for (let i = 0; i < 2; i++) {
      await vpn.start();
      expect(await store.interfaces.get()).toMatchObject(headers);
      expect(manager.cold).toHaveBeenCalledTimes(i + 1);
      expect(manager.cold.mock.lastCall?.[0].device.amnezia).toMatchObject({
        H1: '0',
        H2: '6',
        H3: '7',
        H4: '8',
      });
      await vpn.stop();
    }
  });

  test('preserves status codes when a client is missing', async () => {
    await vpnFixture();
    await expect(clients.apply(admin, 999, 'disable')).rejects.toMatchObject({
      status: 404,
      message: 'Client not found',
    });
  });
});
