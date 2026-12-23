import { readFile, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { inspect } from 'node:util';

import { eq } from 'drizzle-orm';
import { beforeEach, describe, expect, test, vi } from 'vitest';

import { recordManager } from '../helpers/tunnelManager';
import { requestEvent } from '../helpers/request';
import { databaseFixture } from '../helpers/database';
import {
  keyPair,
  testKey,
  testKeyPair,
  mockWireGuardKeys,
  expectNoKeyGeneration,
} from '../helpers/wireguardKeys';

import { getDatabase } from '#db';
import {
  commitClient,
  maintain,
  restart,
  start,
  stop,
  tunnelReady,
} from '#server/features/vpn/lifecycle';
import * as vpnInterface from '#server/features/vpn/interface';
import { roles } from '#shared/utils/permissions';
import * as schema from '#db/schema';
import { ClientRepository } from '#db/repositories/client/repository';
import bulkAction from '#server/api/client/bulk.post';
import createClientRoute from '#server/api/client/index.post';
import updateClient from '#server/api/client/[clientId]/index.post';
import enableClient from '#server/api/client/[clientId]/enable.post';
import disableClient from '#server/api/client/[clientId]/disable.post';
import deleteClient from '#server/api/client/[clientId]/index.delete';
import rotateKeyPair from '#server/api/client/[clientId]/rotateKeyPair.post';
import setKeyMode from '#server/api/client/[clientId]/keyMode.put';

const { getCurrentUser } = vi.hoisted(() => ({
  getCurrentUser: vi.fn(),
}));

vi.mock('#server/features/identity/session', () => ({ getCurrentUser }));
vi.mock('#server/utils/config', () => ({
  OLD_ENV: {},
  WG_ENV: { WG_KIND: 'wireguard', WG_INTERFACE: 'wg0', PORT: '51821' },
}));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));
let manager: Awaited<ReturnType<typeof recordManager>>;
let keys: ReturnType<typeof mockWireGuardKeys>;

let clients: ClientRepository;
let db: Awaited<ReturnType<typeof databaseFixture>>['db'];

function request(action: string, clientIds: unknown[]) {
  return bulkAction(
    requestEvent('http://localhost/api/client/bulk', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ action, clientIds }),
    })
  );
}

function clientEvent(clientId = 1, body?: unknown) {
  const event = requestEvent(`http://localhost/api/client/${clientId}`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  event.context.params = { clientId: String(clientId) };
  return event;
}

beforeEach(async () => {
  vi.resetAllMocks();

  keys = mockWireGuardKeys();
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  ({ db } = await databaseFixture());
  manager = await recordManager();
  await db.insert(schema.user).values(
    [1, 2].map((id) => ({
      id,
      username: `user-${id}`,
      name: `User ${id}`,
      role: id,
      totpVerified: false,
      enabled: true,
    }))
  );
  await db.insert(schema.client).values(
    [1, 2, 3].map((id) => ({
      id,
      userId: id === 3 ? 1 : 2,
      interfaceId: 'wg0',
      name: `Client ${id}`,
      ipv4Address: `10.8.0.${id + 1}`,
      ipv6Address: `fd00::${id}`,
      privateKey: `private-${id}`,
      publicKey: testKey(30 + id),
      serverAllowedIps: [],
      persistentKeepalive: 0,
      enabled: true,
    }))
  );
  clients = new ClientRepository(db);
  await start();
  keys.generateKeyPair.mockClear();
});

describe.each([
  ['enable', enableClient],
  ['disable', disableClient],
  ['delete', deleteClient],
] as const)('individual client %s', (action, mutate) => {
  test('allows the owner and synchronizes the changed state', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await db
      .update(schema.client)
      .set({ enabled: false })
      .where(eq(schema.client.id, 1));
    expect(await mutate(clientEvent())).toEqual({ success: true });
    const changed = await clients.get(1);
    if (action === 'delete') {
      expect(changed).toBeUndefined();
    } else {
      expect(changed?.enabled).toBe(action === 'enable');
    }
    expect((await clients.get(2))?.enabled).toBe(true);
    expect(manager.serving).toHaveBeenCalledOnce();
    const peers = manager.serving.mock.lastCall?.[0].clients;
    expect(peers?.some((p) => p.publicKey === testKey(31))).toBe(
      action === 'enable'
    );
    expect(manager.serving.mock.lastCall?.[0].name).toBe('wg0');
  });

  test('rejects another owner before changing or synchronizing anything', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    const before = await clients.get(3);
    await expect(mutate(clientEvent(3))).rejects.toMatchObject({
      status: 403,
    });
    expect(await clients.get(3)).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();
    expectNoKeyGeneration();
  });

  test('reports a missing client to an administrator without synchronizing', async () => {
    await expect(mutate(clientEvent(999))).rejects.toMatchObject({
      status: 404,
    });
    expect(manager.serving).not.toHaveBeenCalled();
    expectNoKeyGeneration();
  });

  test('does not disclose a missing client to a non-owner', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await expect(mutate(clientEvent(999))).rejects.toMatchObject({
      status: 403,
    });
    expect(manager.serving).not.toHaveBeenCalled();
    expectNoKeyGeneration();
  });
});

describe('client mutation sequencing', () => {
  test('an administrator sees a committed rotation and the sync diagnostic', async () => {
    manager.servingReply.mockRejectedValueOnce(
      Object.assign(new Error('Conflicting route'), { status: 409 })
    );
    await expect(rotateKeyPair(clientEvent())).rejects.toMatchObject({
      status: 409,
      message: 'Change saved. Conflicting route',
      data: { committed: true },
    });
    expect(await clients.get(1)).toMatchObject(keyPair);
  });

  test.each(['edit', 'rotate', 'enable'] as const)(
    'reports a saved owner %s without returning tunnel diagnostics',
    async (operation) => {
      getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
      const diagnostic = 'Site 192.0.2.0/24 conflicts with endpoint 192.0.2.44';
      if (operation === 'enable') {
        await clients.setEnabled([1, 2], false);
      }
      manager.servingReply.mockRejectedValueOnce(
        Object.assign(new Error(diagnostic), {
          status: 409,
          data: { endpoint: '192.0.2.44' },
        })
      );
      const result =
        operation === 'edit'
          ? updateClient(
              clientEvent(1, { ...(await clients.get(1)), name: 'Edited' })
            )
          : operation === 'rotate'
            ? rotateKeyPair(clientEvent())
            : request('enable', [1, 2]);
      const failure = await result.catch((error: unknown) => error);
      expect(failure).toMatchObject({
        status: 409,
        message:
          'Change saved. The tunnel could not apply the client settings.',
        data: { committed: true },
      });
      expect(inspect(failure, { depth: null })).not.toContain('192.0.2.');
      if (operation === 'enable') {
        expect((await clients.get(1))?.enabled).toBe(true);
        expect((await clients.get(2))?.enabled).toBe(true);
      } else {
        expect(await clients.get(1)).toMatchObject(
          operation === 'edit' ? { name: 'Edited' } : keyPair
        );
      }
      expect(
        await vpnInterface.get({ id: 1, role: roles.ADMIN })
      ).toMatchObject({
        syncReason: diagnostic,
      });
    }
  );

  test('keeps global validation diagnostics private when an owner change rolls back', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await clients.update(3, { serverEndpoint: 'invalid' });
    const before = await clients.get(1);
    const failure = await updateClient(
      clientEvent(1, { ...before, name: 'Edited' })
    ).catch((error: unknown) => error);
    expect(failure).toMatchObject({
      status: 422,
      message: 'The tunnel could not validate the client settings.',
      data: undefined,
    });
    expect(inspect(failure, { depth: null })).not.toContain('client 3');
    expect(await clients.get(1)).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();
  });

  test.each([
    { generation: 'retained' as const, accessConfirmed: false },
    { generation: 'unknown' as const, accessConfirmed: true },
    { accessProof: undefined },
    { accessProof: { kind: 'peers', fingerprint: 'a'.repeat(64) } },
  ])(
    'requires proof on the serving generation for a committed disable (%j)',
    async (result) => {
      manager.servingReply.mockImplementationOnce(async ({ outcome }) => {
        Object.assign(outcome, result);
      });
      await expect(disableClient(clientEvent())).rejects.toMatchObject({
        status: 503,
        data: { committed: true },
      });
      expect((await clients.get(1))?.enabled).toBe(false);
      expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
        testKey(31),
      ]);
      expect(manager.peerStats).not.toHaveBeenCalled();
    }
  );

  test.each(['success', 'error'])(
    'does not confirm a deletion with a different removal proof on %s',
    async (reply) => {
      await disableClient(clientEvent(2));
      const other = manager.servingReply.mock.lastCall![0].outcome.accessProof;
      expect(other?.kind).toBe('removed');
      manager.servingReply.mockImplementationOnce(async ({ outcome }) => {
        outcome.accessProof = other;
        if (reply === 'error') {
          throw Object.assign(new Error('Unrelated export failed'), {
            outcome,
          });
        }
      });
      await expect(deleteClient(clientEvent())).rejects.toMatchObject({
        status: 503,
        data: { committed: true },
      });
      expect(await clients.get(1)).toBeUndefined();
      expect((await manager.live()).peers).toHaveLength(1);
      await maintain();
      expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
        testKey(31),
      ]);
      await maintain();
      expect(manager.begin.mock.lastCall?.[0].revokedKeys).toBeUndefined();
    }
  );

  test('reports pending owner revocations with the committed count', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    manager.servingReply.mockRejectedValueOnce(
      new Error('Other peer endpoint 192.0.2.44')
    );
    const failure = await request('disable', [1, 2]).catch(
      (error: unknown) => error
    );
    expect(failure).toMatchObject({
      status: 503,
      message: 'Change saved. Live access removal is pending.',
      data: { committed: true, result: 2 },
    });
    expect(inspect(failure, { depth: null })).not.toContain('192.0.2.44');
    expect(manager.peerStats).not.toHaveBeenCalled();
    expect((await clients.get(1))?.enabled).toBe(false);
    expect((await clients.get(2))?.enabled).toBe(false);
  });

  test.each([false, true])(
    'reports a deletion during hook repair according to confirmed link absence (%s)',
    async (confirmed) => {
      await getDatabase().hooks.update({ preUp: 'false' });
      await expect(restart()).rejects.toMatchObject({
        outcome: { generation: 'absent', inspectionHold: true },
      });
      const status = () => vpnInterface.get({ id: 1, role: roles.ADMIN });
      const hold = (await status()).restartReason;
      expect(hold).toContain('PreUp');
      if (!confirmed) {
        await manager.control('fault', 'lookup');
      }
      const deletion = deleteClient(clientEvent());
      if (confirmed) {
        await expect(deletion).resolves.toEqual({ success: true });
      } else {
        await expect(deletion).rejects.toMatchObject({
          status: 503,
          data: { committed: true },
        });
      }
      expect(await clients.get(1)).toBeUndefined();
      expect(manager.begin.mock.lastCall?.[0]).toMatchObject({
        intent: 'revoke',
        revokedKeys: [testKey(31)],
      });
      if (!confirmed) {
        await expect(maintain()).rejects.toThrow('pending reconciliation');
        expect((await status()).syncReason).toContain('removal is pending');
        await manager.control('fault');
        await maintain();
        expect(manager.reply.mock.lastCall?.[0].outcome).toMatchObject({
          accessConfirmed: true,
          accessProof: { kind: 'removed' },
          inspectionHold: true,
        });
      }
      expect(await status()).toMatchObject({
        restartReason: hold,
        syncReason: undefined,
      });
      expect(manager.cold).toHaveBeenCalledOnce();
    }
  );

  test.each(['single', 'bulk'] as const)(
    'rejects expired %s enables before any effects',
    async (mode) => {
      await db
        .update(schema.client)
        .set({ enabled: false, expiresAt: '2000-01-01' })
        .where(eq(schema.client.id, 1));
      await expect(
        mode === 'single' ? enableClient(clientEvent()) : request('enable', [1])
      ).rejects.toMatchObject({ status: 422 });
      expect((await clients.get(1))?.enabled).toBe(false);
      expect(manager.serving).not.toHaveBeenCalled();
      expectNoKeyGeneration();
    }
  );

  test('waits for synchronization before reporting success', async () => {
    let finishSync!: () => void;
    const syncing = new Promise<void>((resolve) => {
      finishSync = resolve;
    });
    manager.servingReply.mockImplementationOnce(async () => {
      await syncing;
    });
    let completed = false;
    const result = disableClient(clientEvent()).then((response) => {
      completed = true;
      return response;
    });
    try {
      await vi.waitFor(() => expect(manager.serving).toHaveBeenCalledOnce());
      expect((await clients.get(1))?.enabled).toBe(false);
      expect(completed).toBe(false);
    } finally {
      finishSync();
      await result;
    }
    expect(await result).toEqual({ success: true });
  });

  test('keeps a committed revocation when Go cannot finish applying it', async () => {
    manager.servingReply.mockRejectedValueOnce(new Error('Conflicting route'));
    await expect(disableClient(clientEvent())).rejects.toMatchObject({
      status: 503,
      message: expect.stringContaining(
        'Live access removal is pending. Conflicting route'
      ),
      data: { committed: true },
    });
    expect((await clients.get(1))?.enabled).toBe(false);
  });

  test('combines pending withdrawals without forgetting an unrelated rotation', async () => {
    manager.servingReply.mockRejectedValueOnce(
      new Error('Lost peer update reply')
    );
    await expect(rotateKeyPair(clientEvent())).rejects.toThrow();
    keys.generateKeyPair.mockResolvedValueOnce(testKeyPair(51));
    manager.servingReply.mockRejectedValueOnce(
      new Error('Lost peer update reply')
    );
    await expect(rotateKeyPair(clientEvent(2))).rejects.toThrow();
    manager.servingReply.mockRejectedValueOnce(
      new Error('Lost peer update reply')
    );
    await expect(deleteClient(clientEvent())).rejects.toMatchObject({
      status: 503,
      data: { committed: true },
    });
    expect(await clients.get(1)).toBeUndefined();
    await disableClient(clientEvent(3));
    expect(manager.begin.mock.lastCall?.[0].revokedKeys?.toSorted()).toEqual(
      [keyPair.publicKey, testKey(31), testKey(33)].sort()
    );
    const status = () => vpnInterface.get({ id: 1, role: roles.ADMIN });
    expect((await status()).syncReason).toBeUndefined();
    await disableClient(clientEvent(2));
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
      testKeyPair(51).publicKey,
      testKey(32),
    ]);
    await maintain();
    expect(manager.reply.mock.lastCall?.[0].outcome.operation).toBe('routes');
  });

  test('maintenance requires one proof covering both deferred removals and new expirations', async () => {
    manager.servingReply.mockRejectedValueOnce(
      new Error('Lost peer update reply')
    );
    await expect(deleteClient(clientEvent())).rejects.toMatchObject({
      status: 503,
    });
    const previous = manager.servingReply.mock.lastCall![0].outcome.accessProof;
    expect(previous?.kind).toBe('removed');
    await clients.update(2, { expiresAt: '2000-01-01' });
    manager.servingReply.mockImplementationOnce(async ({ outcome }) => {
      outcome.accessProof = previous;
    });
    await expect(maintain()).rejects.toMatchObject({ status: 503 });
    expect(manager.begin.mock.lastCall?.[0].revokedKeys?.toSorted()).toEqual(
      [testKey(31), testKey(32)].sort()
    );
    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys?.toSorted()).toEqual(
      [testKey(31), testKey(32)].sort()
    );
    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toBeUndefined();
  });

  // The app still sees peer 2 as active, but the Go worker's clock has
  // crossed its deadline by the time it reads the settings.
  async function duringExpiry(change: () => Promise<unknown>) {
    const expiresAt = '2000-01-01';
    const deadline = Date.parse(expiresAt);
    await clients.update(2, { expiresAt });
    const clock = vi.spyOn(Date, 'now').mockReturnValue(deadline - 1);
    try {
      await change();
      return deadline;
    } finally {
      clock.mockRestore();
    }
  }

  test('withdraws the serving key when a client expires during rotation', async () => {
    const original = await manager.live();
    const previous = testKey(32);
    await expect(
      duringExpiry(() => rotateKeyPair(clientEvent(2)))
    ).rejects.toThrow('a peer expired');
    expect((await clients.get(2))?.publicKey).toBe(keyPair.publicKey);
    expect(await manager.live()).toEqual({
      ...original,
      peers: original.peers.filter((peer) => !peer.startsWith(previous)),
    });

    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
      keyPair.publicKey,
      previous,
    ]);
    expect((await clients.get(2))?.enabled).toBe(false);
  });

  test('withdraws a key whose transfer did not reach the device before expiry', async () => {
    const original = await manager.live();
    await expect(
      duringExpiry(() => rotateKeyPair(clientEvent(1)))
    ).rejects.toThrow('a peer expired');
    await clients.update(1, { expiresAt: '2000-01-01' });
    await expect(
      duringExpiry(() =>
        setKeyMode(
          clientEvent(3, {
            mode: 'device',
            currentPublicKey: testKey(33),
            publicKey: testKey(31),
          })
        )
      )
    ).rejects.toThrow('a peer expired');
    expect(await manager.live()).toEqual({
      ...original,
      peers: original.peers.filter((peer) => peer.startsWith(testKey(33))),
    });
  });

  test.each([false, true])(
    'defers a disputed key after lost replies (expiry during delete %s)',
    async (duringDelete) => {
      const lost = new Error('Lost peer update reply');
      manager.servingReply
        .mockRejectedValueOnce(lost)
        .mockRejectedValueOnce(lost);
      await expect(rotateKeyPair(clientEvent(2))).rejects.toThrow(lost.message);
      const transferred = testKey(32);
      await expect(
        setKeyMode(
          clientEvent(1, {
            mode: 'device',
            currentPublicKey: testKey(31),
            publicKey: transferred,
          })
        )
      ).rejects.toThrow(lost.message);
      const original = await manager.live();
      const peers = original.peers.filter(
        (peer) => !duringDelete && peer.startsWith(testKey(33))
      );
      if (duringDelete) {
        await duringExpiry(() => deleteClient(clientEvent(3)));
        expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
          testKey(33),
        ]);
        expect(await manager.live()).toEqual({ ...original, peers });
      } else {
        await clients.update(2, { expiresAt: '2000-01-01' });
      }
      manager.begin.mockClear();
      await maintain();
      expect(manager.begin).toHaveBeenCalledTimes(1);
      expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
        keyPair.publicKey,
        transferred,
      ]);
      expect(await manager.live()).toEqual({ ...original, peers });
      await maintain();
      expect((await manager.live()).peers.sort()).toEqual(
        original.peers
          .filter(
            (peer) => peer.startsWith(transferred) || peers.includes(peer)
          )
          .sort()
      );
      expect(await tunnelReady()).toBe(true);
    }
  );

  test('preserves a valid hostname through fallback and retries it after DNS recovers', async () => {
    const status = () => vpnInterface.get({ id: 1, role: roles.ADMIN });
    const setEndpoint = async (serverEndpoint: string) =>
      updateClient(
        clientEvent(1, { ...(await clients.get(1)), serverEndpoint })
      );
    await setEndpoint('198.51.100.1:51820');
    await manager.control('dns');
    await expect(setEndpoint('peer.test:51820')).rejects.toThrow(
      'no such host'
    );
    expect((await status()).syncReason).toContain('no such host');

    // A malformed legacy site forces a fallback grant read during withdrawal.
    await clients.update(1, {
      serverAllowedIps: ['bad-site', '2001:db8::/64'],
    });
    await disableClient(clientEvent(2));
    const exported = await readFile(join(manager.dir, 'wg0.conf'), 'utf8');
    expect(exported.match(/^(Endpoint|AllowedIPs) = .+$/gm)).toEqual([
      'AllowedIPs = 10.8.0.2/32, fdcc:ad94:bacf:61a4::cafe:2/128, 2001:db8::/64',
      'Endpoint = peer.test:51820',
      'AllowedIPs = 10.8.0.4/32, fdcc:ad94:bacf:61a4::cafe:4/128',
    ]);
    const peers = [
      testKey(31) +
        ' 10.8.0.2/32 2001:db8::/64 fdcc:ad94:bacf:61a4::cafe:2/128',
      testKey(33) + ' 10.8.0.4/32 fdcc:ad94:bacf:61a4::cafe:4/128',
    ];
    expect(await manager.readDevice()).toMatchObject({
      endpoint: '198.51.100.1:51820',
      peers,
    });
    await clients.update(1, { serverAllowedIps: ['2001:db8::/64'] });
    await expect(maintain()).rejects.toThrow('no such host');
    await manager.control('dns', '198.51.100.2');
    await maintain();
    expect(await manager.readDevice()).toMatchObject({
      endpoint: '198.51.100.2:51820',
      peers,
    });
    expect((await status()).syncReason).toBeUndefined();
  });

  test('grants no fallback access when a peer shares the server key', async () => {
    const { publicKey } = await getDatabase().interfaces.get();
    await clients.update(1, { publicKey });
    await disableClient(clientEvent(2));
    expect((await clients.get(2))?.enabled).toBe(false);
    expect((await manager.live()).peers).toEqual([]);
    expect(await readFile(join(manager.dir, 'wg0.conf'), 'utf8')).not.toContain(
      '[Peer]'
    );
    const status = await vpnInterface.get({ id: 1, role: roles.ADMIN });
    expect(status.syncReason).toContain('client 1 shares a public key');
    expect((await clients.get(1))?.publicKey).toBe(publicKey);
  });

  test('withdraws deleted and expired peers without applying stale fallback grants', async () => {
    await getDatabase().interfaces.update({ firewallEnabled: true });
    await restart();
    const status = () => vpnInterface.get({ id: 1, role: roles.ADMIN });
    const original = await manager.live();
    const retained = original.peers.find((p) => p.startsWith(testKey(33)));
    const exported = () => readFile(join(manager.dir, 'wg0.conf'), 'utf8');
    const before = await exported();
    const site = '192.0.2.0/24';
    // The broken endpoint forces a fallback read.
    await clients.update(2, { serverEndpoint: 'broken' });
    await clients.update(3, { serverAllowedIps: [site] });

    const deadline = await duringExpiry(() => deleteClient(clientEvent(1)));
    expect(manager.grants.mock.lastCall?.[0].clients).toMatchObject([
      { id: 2, grantExpiresAt: deadline },
      { id: 3 },
    ]);
    expect(await manager.live()).toEqual({ ...original, peers: [retained] });
    expect(await exported()).toBe(before);
    expect(await tunnelReady()).toBe(false);
    expect(await status()).toMatchObject({
      syncPending: true,
      syncReason: expect.stringContaining('a peer expired'),
      restartRequired: false,
    });

    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([testKey(32)]);
    expect((await clients.get(2))?.enabled).toBe(false);
    expect((await manager.live()).peers[0]).toContain(site);
    expect(await exported()).toContain(site);
    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toBeUndefined();
    expect(await tunnelReady()).toBe(true);
    expect(await status()).toMatchObject({
      syncPending: false,
      syncReason: undefined,
      restartRequired: false,
    });
  });

  test.each([false, true])(
    'an expiry during withdrawal preserves an independent gateway restart (failed sync %s)',
    async (fail) => {
      const admin = { id: 1, role: roles.ADMIN };
      const stage = () =>
        commitClient(admin, (tx) =>
          tx.clients.update(3, { serverAllowedIps: ['0.0.0.0/0'] })
        );
      if (fail) {
        await manager.control('fault', 'read-routes');
        try {
          await expect(stage()).rejects.toThrow('read-routes');
        } finally {
          await manager.control('fault');
        }
      } else {
        await stage();
      }
      const { restartReason } = await vpnInterface.get(admin);
      expect(restartReason).toContain('default routes');
      await duringExpiry(() => deleteClient(clientEvent(1)));
      expect(await vpnInterface.get(admin)).toMatchObject({
        syncPending: true,
        restartRequired: true,
        restartReason,
      });
      await maintain();
      await maintain();
      expect(await vpnInterface.get(admin)).toMatchObject({
        syncPending: false,
        restartRequired: true,
        restartReason: expect.stringContaining('default routes'),
      });
      await disableClient(clientEvent(3));
      expect((await vpnInterface.get(admin)).restartRequired).toBe(false);
    }
  );

  test('a grant refresh during withdrawal still allows the gateway proposal to be withdrawn', async () => {
    const admin = { id: 1, role: roles.ADMIN };
    await commitClient(admin, (tx) =>
      tx.clients.update(3, { serverAllowedIps: ['0.0.0.0/0'] })
    );
    expect((await vpnInterface.get(admin)).restartReason).toContain(
      'default routes'
    );
    await clients.update(1, { serverEndpoint: 'missing-port' });
    await disableClient(clientEvent(2));
    expect((await vpnInterface.get(admin)).syncReason).toContain(
      'invalid endpoint'
    );
    await clients.update(1, { serverEndpoint: null });
    await disableClient(clientEvent(3));
    await maintain();
    expect(await vpnInterface.get(admin)).toMatchObject({
      restartRequired: false,
      restartReason: undefined,
      syncPending: false,
    });
  });

  test('a saved re-enable replaces the pending removal even if live synchronization still fails', async () => {
    manager.servingReply.mockRejectedValueOnce(
      new Error('Lost peer update reply')
    );
    await expect(disableClient(clientEvent())).rejects.toMatchObject({
      status: 503,
    });
    await manager.control('fault', 'read-routes');
    await expect(enableClient(clientEvent())).rejects.toThrow('read-routes');
    await manager.control('fault');
    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toBeUndefined();
    expect(
      manager.serving.mock.lastCall?.[0].clients.map(
        ({ publicKey }) => publicKey
      )
    ).toContain(testKey(31));
  });

  test('a second pending owner cannot re-enable a key before the first removal is confirmed', async () => {
    const lost = new Error('Lost peer update reply');
    manager.servingReply.mockRejectedValueOnce(lost);
    await expect(deleteClient(clientEvent())).rejects.toMatchObject({
      status: 503,
    });
    const publicKey = testKey(31);
    await expect(
      setKeyMode(
        clientEvent(2, {
          mode: 'device',
          currentPublicKey: testKey(32),
          publicKey,
        })
      )
    ).rejects.toMatchObject({ status: 409 });
    expect((await clients.get(2))?.publicKey).toBe(publicKey);
    manager.servingReply.mockRejectedValueOnce(lost);
    await expect(disableClient(clientEvent(2))).rejects.toMatchObject({
      status: 503,
    });
    await expect(enableClient(clientEvent(2))).rejects.toMatchObject({
      status: 409,
      message: expect.stringContaining('key pending removal'),
    });
    expect((await manager.live()).peers.join(' ')).not.toContain(publicKey);
  });

  test('keeps earlier keys until an observed update confirms a rotation', async () => {
    manager.servingReply.mockImplementationOnce(async ({ outcome }) => {
      outcome.generation = 'unknown';
    });
    await expect(rotateKeyPair(clientEvent())).rejects.toMatchObject({
      data: { committed: true },
    });
    expect(await tunnelReady()).toBe(false);
    await disableClient(clientEvent());
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
      keyPair.publicKey,
      testKey(31),
    ]);
  });

  test('a previous peer set cannot confirm a later rotation', async () => {
    const earlier = manager.reply.mock.lastCall![0].outcome.accessProof;
    expect(earlier?.kind).toBe('peers');
    manager.servingReply.mockImplementationOnce(async ({ outcome }) => {
      expect(outcome.accessProof?.kind).toBe('peers');
      expect(outcome.accessProof).not.toEqual(earlier);
      outcome.accessProof = earlier;
    });
    await rotateKeyPair(clientEvent());
    await disableClient(clientEvent());
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
      keyPair.publicKey,
      testKey(31),
    ]);
  });

  test.each([{ enabled: false }, { expiresAt: '2000-01-01' }])(
    'keeps a failed rotation pending when an inactive row reuses the live key (%j)',
    async (inactive) => {
      // Packet guards let Go retain the device after the peer write fails.
      await getDatabase().interfaces.update({ firewallEnabled: true });
      await restart();
      await manager.control('fault', 'before:peers');
      try {
        await expect(rotateKeyPair(clientEvent())).rejects.toThrow(
          'before:peers'
        );
      } finally {
        await manager.control('fault');
      }
      await clients.update(2, { publicKey: testKey(31), ...inactive });
      expect((await clients.get(1))?.publicKey).toBe(keyPair.publicKey);
      expect((await manager.live()).peers.join(' ')).toContain(testKey(31));
      manager.servingReply.mockRejectedValueOnce(
        new Error('Lost peer update reply')
      );
      await expect(deleteClient(clientEvent())).rejects.toMatchObject({
        status: 503,
        data: { committed: true },
      });
      expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
        keyPair.publicKey,
        testKey(31),
      ]);
      expect(await clients.get(1)).toBeUndefined();
    }
  );

  test.each([false, true])(
    'keeps a reused key online only after a confirmed reassignment (%s)',
    async (reassigned) => {
      const failure = new Error('Peer update failed');
      manager.servingReply
        .mockRejectedValueOnce(failure)
        .mockRejectedValueOnce(failure);
      await expect(rotateKeyPair(clientEvent())).rejects.toThrow(
        failure.message
      );
      const intermediate = keyPair.publicKey;
      keys.generateKeyPair.mockResolvedValueOnce(testKeyPair(51));
      await expect(rotateKeyPair(clientEvent())).rejects.toThrow(
        failure.message
      );
      if (!reassigned) {
        manager.servingReply.mockRejectedValueOnce(failure);
      }
      const transfer = setKeyMode(
        clientEvent(2, {
          mode: 'device',
          currentPublicKey: testKey(32),
          publicKey: intermediate,
        })
      );
      if (reassigned) {
        await transfer;
      } else {
        await expect(transfer).rejects.toThrow(failure.message);
      }
      if (reassigned) {
        await manager.control('fault', 'read-routes');
      }
      await expect(deleteClient(clientEvent())).resolves.toMatchObject({
        success: true,
      });
      expect(
        (await manager.live()).peers.some((peer) =>
          peer.startsWith(intermediate)
        )
      ).toBe(reassigned);
      await manager.control('fault');
      expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual(
        reassigned
          ? [testKeyPair(51).publicKey]
          : [testKeyPair(51).publicKey, testKey(31), intermediate]
      );
      expect(await clients.get(1)).toBeUndefined();
    }
  );

  test('confirms a revocation when an unrelated live peer has a legacy key spelling', async () => {
    const key = testKey(33);
    await clients.update(3, { publicKey: key.replace(/E=$/, 'F=') });
    await expect(request('delete', [1, 2])).resolves.toMatchObject({
      success: true,
      count: 2,
    });
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
      testKey(31),
      testKey(32),
    ]);
    expect(manager.peerStats).not.toHaveBeenCalled();
  });

  test('treats a deleted legacy spelling as the same key reported by the device', async () => {
    const key = testKey(33);
    await createClientRoute(
      clientEvent(1, { name: 'Unaffected', expiresAt: null })
    );
    const original = await manager.live();
    const retained = original.peers.find((p) =>
      p.startsWith(keyPair.publicKey)
    );
    const reassigned = original.peers.find((p) => p.startsWith(key));
    await getDatabase().interfaces.update({ port: 51901 });
    // A legacy row collides with client 3. Withdraw the disputed key
    // without suspending the unrelated peer or applying the staged port.
    await clients.update(1, { publicKey: key.replace(/E=$/, 'F=') });
    await expect(request('delete', [1, 2])).resolves.toMatchObject({
      success: true,
      count: 2,
    });
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
      key,
      testKey(31),
      testKey(32),
    ]);
    expect(await manager.live()).toEqual({ ...original, peers: [retained] });
    expect(await tunnelReady()).toBe(true);
    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toBeUndefined();
    const synced = await manager.live();
    expect(synced.generation).toEqual(original.generation);
    expect(synced.port).toBe(original.port);
    expect(synced.peers.sort()).toEqual([retained, reassigned].sort());
  });

  test('proves a lost deletion before cold startup grants the key to another client', async () => {
    await manager.crashBeforeReply('"accessProof"', () =>
      expect(deleteClient(clientEvent())).rejects.toMatchObject({
        status: 503,
        data: { committed: true },
      })
    );
    expect(await clients.get(1)).toBeUndefined();
    await clients.update(2, { publicKey: testKey(31) });
    manager.cold.mockClear();
    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([testKey(31)]);
    expect(manager.reply.mock.lastCall?.[0].outcome).toMatchObject({
      generation: 'absent',
      accessConfirmed: true,
      accessProof: { kind: 'removed' },
    });
    expect(manager.cold).not.toHaveBeenCalled();
    await maintain();
    expect(manager.begin.mock.lastCall?.[0].revokedKeys).toBeUndefined();
    expect(await tunnelReady()).toBe(true);
    const assigned = (await clients.get(2))!;
    expect(assigned.publicKey).toBe(testKey(31));
    expect((await manager.live()).peers).toContain(
      `${testKey(31)} ${assigned.ipv4Address}/32 ${assigned.ipv6Address}/128`
    );
  });

  test.each([
    { expiredBefore: false, targetLive: false },
    { expiredBefore: false, targetLive: true },
    { expiredBefore: true, targetLive: false },
    { expiredBefore: true, targetLive: true },
  ])(
    'confirms a bulk delete against its own keys when another peer expires (%j)',
    async ({ expiredBefore, targetLive }) => {
      const now = Date.now();
      const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
      try {
        await clients.update(3, {
          expiresAt: new Date(expiredBefore ? now : now + 1000).toISOString(),
        });
        // Go ignores nonzero padding bits but rejects non-base64 characters.
        await clients.update(1, { publicKey: testKey(33) + '!' });
        await clients.update(2, {
          publicKey: testKey(32).replace(/A=$/, 'B='),
        });
        manager.servingReply.mockImplementationOnce(async ({ outcome }) => {
          clock.mockReturnValue(now + 1000);
          if (targetLive) {
            outcome.accessConfirmed = false;
          }
        });
        const result = request('delete', [1, 2]);
        if (targetLive) {
          await expect(result).rejects.toMatchObject({
            status: 503,
            data: { committed: true, result: 2 },
          });
        } else {
          await expect(result).resolves.toMatchObject({
            success: true,
            count: 2,
          });
        }
        expect(
          manager.serving.mock.lastCall?.[0].clients.map((client) => client.id)
        ).toEqual(expiredBefore ? [] : [3]);
        expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
          testKey(33) + '!',
          testKey(31),
          testKey(32),
        ]);
        expect(await clients.get(2)).toBeUndefined();
      } finally {
        clock.mockRestore();
      }
    }
  );
});

describe('client creation and settings', () => {
  test('grants site replies only after the masking owner is disabled', async () => {
    await stop();
    await db.update(schema.wgInterface).set({ firewallEnabled: true });
    await start();
    const rules = () => readFile(join(manager.dir, 'iptables'), 'utf8');
    await updateClient(
      clientEvent(1, {
        ...(await clients.get(1)),
        serverAllowedIps: ['10.8.0.3/32'],
      })
    );
    expect(await rules()).not.toContain('--ctdir REPLY');
    await request('disable', [2]);
    expect(await rules()).toContain(
      '-s 10.8.0.3/32 -d 10.8.0.0/24 -o wg0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT'
    );
    expect(manager.check).not.toHaveBeenCalled();
  });

  test('lets an admin repair legacy site entries across separate client saves', async () => {
    await stop();
    manager.check.mockClear();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await db.update(schema.wgInterface).set({ firewallEnabled: true });
    // v15 accepted nonempty strings without checking the IP or prefix.
    await clients.update(1, { serverAllowedIps: ['192.0.2.1:443'] });
    await clients.update(2, { serverAllowedIps: ['192.0.2.0/33'] });
    manager.cold.mockClear();
    await start();

    const saveSites = async (id: number, serverAllowedIps: string[]) =>
      updateClient(
        clientEvent(id, { ...(await clients.get(id)), serverAllowedIps })
      );
    await saveSites(1, []);
    expect((await clients.get(1))?.serverAllowedIps).toEqual([]);
    expect((await clients.get(2))?.serverAllowedIps).toEqual(['192.0.2.0/33']);
    expect(manager.cold).not.toHaveBeenCalled();
    expect(manager.check).not.toHaveBeenCalled();

    await saveSites(2, ['192.0.2.0/24']);
    expect(manager.check).not.toHaveBeenCalled();
    expect(manager.cold.mock.lastCall?.[0].clients).toContainEqual(
      expect.objectContaining({ id: 2, serverAllowedIps: ['192.0.2.0/24'] })
    );
  });

  test('a client’s own host routes do not grant any routed replies', async () => {
    await stop();
    await db.update(schema.wgInterface).set({ firewallEnabled: true });
    await clients.update(1, {
      serverAllowedIps: ['10.8.0.2/32', 'FDCC:AD94:BACF:61A4:0:0:CAFE:2/128'],
    });
    await start();
    await restart();
    expect(await tunnelReady()).toBe(true);
    for (const tool of ['iptables', 'ip6tables']) {
      expect(await readFile(join(manager.dir, tool), 'utf8')).not.toContain(
        '--ctdir REPLY'
      );
    }
  });

  test('allows incremental repairs during inspection without starting the tunnel', async () => {
    await stop();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await writeFile(
      join(manager.dir, '.wg-easy/failed-post-up'),
      JSON.stringify({
        name: 'wg0',
        generation: 'wg-easy-7d479783-e113-ae0b-8fd6-6173e04735f3',
      }),
      { mode: 0o600 }
    );
    await clients.update(1, { serverEndpoint: 'missing-port' });
    await clients.update(2, { serverEndpoint: 'missing-port' });
    const status = () => vpnInterface.get({ id: 1, role: roles.ADMIN });
    manager.cold.mockClear();
    await start();
    expect((await status()).restartReason).toContain('inspection');
    const repair = async (id: number) =>
      updateClient(
        clientEvent(id, { ...(await clients.get(id)), serverEndpoint: null })
      );
    await repair(1);
    expect((await clients.get(1))?.serverEndpoint).toBeNull();
    expect((await status()).restartReason).toContain('inspection');
    await expect(repair(2)).rejects.toMatchObject({
      data: { committed: true },
      outcome: { inspectionHold: true },
    });
    expect((await clients.get(2))?.serverEndpoint).toBeNull();
    await maintain();
    expect(await tunnelReady()).toBe(false);
    expect(manager.cold).not.toHaveBeenCalled();
    await restart();
    expect(await tunnelReady()).toBe(true);
  });

  test('starts after the last endpoint repair when startup can replace another peer address', async () => {
    await stop();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await clients.update(1, { serverEndpoint: 'missing-port' });
    await clients.update(2, { serverEndpoint: 'missing-port' });
    await clients.update(3, { ipv4Address: 'broken address' });
    manager.cold.mockClear();
    await start();

    const fixEndpoint = async (id: number) =>
      updateClient(
        clientEvent(id, { ...(await clients.get(id)), serverEndpoint: null })
      );
    await fixEndpoint(1);
    expect((await clients.get(1))?.serverEndpoint).toBeNull();
    expect((await clients.get(3))?.ipv4Address).toBe('broken address');
    expect(manager.cold).not.toHaveBeenCalled();

    await fixEndpoint(2);
    expect(manager.cold.mock.lastCall?.[0].clients).toContainEqual(
      expect.objectContaining({ id: 3, ipv4Address: '10.8.0.4' })
    );
    expect((await clients.get(3))?.ipv4Address).toBe('10.8.0.4');
  });

  test('repairs an endpoint before startup renumbers a duplicate legacy IPv6 spelling', async () => {
    await stop();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await clients.update(2, {
      serverEndpoint: 'missing-port',
      ipv6Address: 'FDCC:AD94:BACF:61A4:0:0:CAFE:2',
    });
    await start();
    expect(await tunnelReady()).toBe(false);
    const form = { ...(await clients.get(2)), serverEndpoint: null };
    await expect(
      updateClient(
        clientEvent(2, {
          ...form,
          ipv6Address: (await clients.get(3))!.ipv6Address,
        })
      )
    ).rejects.toMatchObject({ status: 409 });
    await updateClient(clientEvent(2, form));
    expect(await tunnelReady()).toBe(true);
    expect(await clients.get(2)).toMatchObject({
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
      serverEndpoint: null,
    });
  });

  test('saves an admin-selected replacement address while another peer still needs repair', async () => {
    await stop();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await clients.update(1, { serverEndpoint: 'missing-port' });
    await clients.update(3, { ipv4Address: 'broken address' });
    manager.cold.mockClear();
    await start();

    await updateClient(
      clientEvent(3, { ...(await clients.get(3)), ipv4Address: '10.8.0.20' })
    );
    expect((await clients.get(3))?.ipv4Address).toBe('10.8.0.20');
    expect(manager.cold).not.toHaveBeenCalled();

    await updateClient(
      clientEvent(1, { ...(await clients.get(1)), serverEndpoint: null })
    );
    expect(manager.cold.mock.lastCall?.[0].clients).toContainEqual(
      expect.objectContaining({ id: 3, ipv4Address: '10.8.0.20' })
    );
  });

  test.each([
    ['broken', '10.9.0.0/24', '10.9.0.2', '10.7.0.4'],
    ['broken', '10.8.0.2/24', '10.8.0.1', '10.8.0.255'],
    ['offline.invalid:51820', '10.8.0.2/24', '10.8.0.1', '10.8.0.255'],
  ])(
    'corrects endpoint %s after renumbering into %s failed',
    async (serverEndpoint, ipv4Cidr, expected, invalid) => {
      await stop();
      vi.spyOn(console, 'error').mockImplementation(() => {});
      await db.update(schema.wgInterface).set({ ipv4Cidr });
      await clients.update(1, { serverEndpoint });
      manager.cold.mockClear();
      await start();
      const form = { ...(await clients.get(1)), serverEndpoint: null };
      expect(await tunnelReady()).toBe(false);
      expect(form.ipv4Address).toBe('10.8.0.2');
      getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
      await expect(updateClient(clientEvent(1, form))).rejects.toMatchObject({
        status: 403,
      });
      getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
      await expect(
        updateClient(clientEvent(1, { ...form, ipv4Address: invalid }))
      ).rejects.toMatchObject({ status: 422 });
      await updateClient(clientEvent(1, form));
      expect(await clients.get(1)).toMatchObject({
        serverEndpoint: null,
        ipv4Address: expected,
      });
      expect(manager.cold.mock.lastCall?.[0].clients).toContainEqual(
        expect.objectContaining({
          id: 1,
          serverEndpoint: null,
          ipv4Address: expected,
        })
      );
    }
  );
  test.each([
    'not-a-date',
    '2026-13-01',
    '2026-02-29',
    '2026-04-31T12:00:00Z',
    '2026-10-28T25:00:00Z',
    '2026-10-28T12:00:00',
    '2026-10-28T12:00:00+25:00',
    '',
  ])(
    'rejects invalid expiry %j on create and update before any effects',
    async (expiresAt) => {
      const before = await clients.getAll();
      await expect(
        createClientRoute(clientEvent(1, { name: 'Invalid expiry', expiresAt }))
      ).rejects.toMatchObject({ status: 400 });
      await expect(
        updateClient(clientEvent(1, { ...(await settings()), expiresAt }))
      ).rejects.toMatchObject({ status: 400 });
      expect(await clients.getAll()).toEqual(before);
      expect(manager.serving).not.toHaveBeenCalled();
      expectNoKeyGeneration();
    }
  );

  test.each([
    null,
    '2096-02-29',
    '2096-02-29T12:34:56.789Z',
    '2096-02-29T18:19:56+05:45',
    '2096-02-29T07:34:56-05:00',
  ])('preserves valid expiry %j on create and update', async (expiresAt) => {
    const { clientId } = await createClientRoute(
      clientEvent(1, { name: 'Valid expiry', expiresAt })
    );
    expect((await clients.get(clientId))?.expiresAt).toBe(expiresAt);
    await updateClient(
      clientEvent(clientId, {
        ...(await clients.get(clientId)),
        name: 'Updated expiry',
        expiresAt,
      })
    );
    expect(await clients.get(clientId)).toMatchObject({
      name: 'Updated expiry',
      expiresAt,
    });
  });

  test('creates a client and synchronizes its generated keys', async () => {
    const response = await createClientRoute(
      clientEvent(1, { name: 'New client', expiresAt: null })
    );
    expect(response).toEqual({ success: true, clientId: 4 });
    expect((await clients.get(4))?.publicKey).toBe(keyPair.publicKey);
    expect(manager.serving.mock.lastCall?.[0].clients).toContainEqual(
      expect.objectContaining({ publicKey: keyPair.publicKey })
    );
    expect(manager.serving).toHaveBeenCalledOnce();
  });

  test('rejects client creation by a non-administrator before generating keys', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await expect(
      createClientRoute(clientEvent(1, { name: 'New client', expiresAt: null }))
    ).rejects.toMatchObject({ status: 403 });
    expect(await clients.get(4)).toBeUndefined();
    expectNoKeyGeneration();
    expect(manager.serving).not.toHaveBeenCalled();
  });

  async function settings() {
    return {
      ...(await clients.get(1)),
      name: 'Renamed',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:2',
    };
  }

  test('lets an administrator replace a malformed saved address with an unused host address', async () => {
    await clients.update(1, { ipv4Address: 'broken address' });
    await clients.update(2, { enabled: false, ipv4Address: 'also broken' });
    const form = await settings();
    const save = (ipv4Address: string) =>
      updateClient(clientEvent(1, { ...form, ipv4Address }));

    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await expect(save('10.8.0.20')).rejects.toMatchObject({ status: 403 });
    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    await expect(save('10.8.0.1')).rejects.toMatchObject({ status: 422 });
    await expect(save('10.8.0.4')).rejects.toMatchObject({ status: 409 });
    expect((await clients.get(1))?.ipv4Address).toBe('broken address');

    await save('10.8.0.20');
    expect((await clients.get(1))?.ipv4Address).toBe('10.8.0.20');
    const { clientId } = await createClientRoute(
      clientEvent(1, { name: 'New client', expiresAt: null })
    );
    expect((await clients.get(clientId))?.ipv4Address).toBe('10.8.0.2');
  });

  test('cold start replaces malformed addresses and reserves usable addresses of disabled peers', async () => {
    await stop();
    await clients.update(1, {
      ipv4Address: 'broken address',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:5%eth0',
    });
    await clients.update(2, {
      enabled: false,
      ipv4Address: '10.8.0.2',
      ipv6Address: 'FDCC:AD94:BACF:61A4:0:0:CAFE:2',
    });
    manager.cold.mockClear();

    await start();
    const replacement = {
      ipv4Address: '10.8.0.3',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    };
    expect(await clients.get(1)).toMatchObject(replacement);
    expect(manager.cold.mock.lastCall?.[0].clients).toContainEqual(
      expect.objectContaining({ id: 1, ...replacement })
    );
  });

  test('lets the owner edit settings without changing keys', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    expect(
      await updateClient(
        clientEvent(1, {
          ...(await settings()),
          ipv6Address: 'fdcc:ad94:bacf:61a4:0:0:cafe:2',
        })
      )
    ).toEqual({
      success: true,
    });
    expect(await clients.get(1)).toMatchObject({
      name: 'Renamed',
      publicKey: testKey(31),
      privateKey: 'private-1',
    });
    expect(manager.serving.mock.lastCall?.[0].clients).toContainEqual(
      expect.objectContaining({ id: 1, name: 'Renamed' })
    );
    expect(manager.serving).toHaveBeenCalledOnce();
  });

  test.each([1, 2])(
    'lets role %i echo an unchanged legacy expiry on an unrelated edit',
    async (role) => {
      const expiresAt = 'Fri, 01 Jan 2038 00:00:00 GMT';
      await clients.update(1, { expiresAt });
      getCurrentUser.mockResolvedValue({ id: role, role });
      const form = await settings();
      await updateClient(clientEvent(1, form));
      expect(await clients.get(1)).toMatchObject({
        name: 'Renamed',
        expiresAt,
      });

      // The form is now stale after an administrator changed the policy.
      await clients.update(1, { expiresAt: '2039-01-01' });
      await expect(updateClient(clientEvent(1, form))).rejects.toMatchObject({
        status: role === 1 ? 400 : 403,
      });
      expect((await clients.get(1))?.expiresAt).toBe('2039-01-01');
    }
  );

  test('allows an owner to change device routes when firewall destinations are explicitly set', async () => {
    const firewallIps = ['192.0.2.10:443/tcp'];
    await clients.update(1, { firewallIps });
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await updateClient(
      clientEvent(1, { ...(await settings()), allowedIps: ['192.0.2.0/24'] })
    );
    expect(await clients.get(1)).toMatchObject({
      firewallIps,
      allowedIps: ['192.0.2.0/24'],
    });
  });

  test.each([
    ['firewallIps', ['192.0.2.20']],
    ['allowedIps', ['192.0.2.0/24']],
    ['serverAllowedIps', ['192.0.2.0/24']],
    ['serverEndpoint', '192.0.2.20:51820'],
    ['ipv4Address', '10.8.0.200'],
    ['ipv6Address', 'fdcc:ad94:bacf:61a4::cafe:200'],
    ['expiresAt', null],
  ] as const)('only an administrator can change %s', async (field, value) => {
    await clients.update(1, { expiresAt: '2099-01-01' });
    const before = await clients.get(1);
    const update = { ...before, name: 'Renamed', [field]: value };
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await expect(updateClient(clientEvent(1, update))).rejects.toMatchObject({
      status: 403,
    });
    expect(await clients.get(1)).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();

    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    await updateClient(clientEvent(1, update));
    expect(await clients.get(1)).toMatchObject({
      name: 'Renamed',
      [field]: value,
    });
    expect(manager.serving).toHaveBeenCalledOnce();
  });

  test('rejects unauthorized settings changes', async () => {
    getCurrentUser.mockResolvedValue({ id: 3, role: 2 });
    const before = await clients.get(1);
    await expect(
      updateClient(clientEvent(1, await settings()))
    ).rejects.toMatchObject({ status: 403 });
    expect(await clients.get(1)).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();
    expectNoKeyGeneration();
  });

  test('rejects settings for a missing client before synchronization', async () => {
    await expect(
      updateClient(clientEvent(999, await settings()))
    ).rejects.toMatchObject({ status: 404 });
    expect(manager.serving).not.toHaveBeenCalled();
    expectNoKeyGeneration();
  });

  test('does not synchronize a rejected database change', async () => {
    const before = await clients.get(1);
    await expect(
      updateClient(
        clientEvent(1, { ...(await settings()), ipv4Address: '192.0.2.1' })
      )
    ).rejects.toThrow('IPv4 address is not within the CIDR range');
    expect(await clients.get(1)).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();
    expectNoKeyGeneration();
  });

  test.each([
    ['routes', { serverAllowedIps: ['10.0.0.1:443'] }],
    ['endpoint', { serverEndpoint: 'vpn.example.com' }],
  ] as const)(
    'invalid peer %s cannot change saved or running state',
    async (_field, invalid) => {
      const before = await clients.get(1);
      await expect(
        updateClient(clientEvent(1, { ...(await settings()), ...invalid }))
      ).rejects.toMatchObject({ status: 400 });
      expect(await clients.get(1)).toEqual(before);
      expect(manager.serving).not.toHaveBeenCalled();
      expectNoKeyGeneration();
    }
  );

  test.each(
    [[], ['192.0.2.0/24', '2001:db8::/64', '192.0.2.1']].map(
      (serverAllowedIps) => ({ serverAllowedIps })
    )
  )(
    'accepts optional valid server routes: $serverAllowedIps',
    async ({ serverAllowedIps }) => {
      await updateClient(
        clientEvent(1, { ...(await settings()), serverAllowedIps })
      );
      expect((await clients.get(1))?.serverAllowedIps).toEqual(
        serverAllowedIps
      );
    }
  );
});

describe('bulk client API', () => {
  describe.each(['enable', 'disable', 'delete'] as const)('%s', (action) => {
    test.each(
      [
        [1, 2],
        [2, 1],
        [1, 2, 2],
        [2, 1, 2, 1],
      ].map((ids) => ({ ids }))
    )(
      'changes only selected clients regardless of order or duplicates: $ids',
      async ({ ids }) => {
        getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
        await db.update(schema.client).set({ enabled: action !== 'enable' });
        const before = await clients.getAll();
        const selected = new Set(ids);
        const expected = before.flatMap((client) => {
          if (!selected.has(client.id)) {
            return [client];
          }
          if (action === 'delete') {
            return [];
          }
          return [
            {
              ...client,
              enabled: action === 'enable',
              updatedAt: expect.any(Date),
            },
          ];
        });

        expect(await request(action, ids)).toEqual({
          success: true,
          count: selected.size,
        });
        expect(await clients.getAll()).toEqual(expected);
        expect(manager.serving).toHaveBeenCalledOnce();
        const peers = manager.serving.mock.lastCall![0].clients;
        expect(peers.map((p) => p.publicKey).sort()).toEqual(
          expected
            .filter(({ enabled }) => enabled)
            .map(({ publicKey }) => publicKey)
            .sort()
        );
        expect(manager.serving.mock.lastCall?.[0].name).toBe('wg0');

        if (action !== 'delete') {
          await request(action, ids);
          expect(await clients.getAll()).toEqual(expected);
          expect(manager.serving.mock.lastCall?.[0].clients).toEqual(peers);
        }
      }
    );
  });

  test('deletes selected clients and cascades their one-time links', async () => {
    await db.insert(schema.oneTimeLink).values({
      id: 1,
      oneTimeLink: 'test-link',
      expiresAt: '2099-01-01',
    });
    expect(await request('delete', [1, 2])).toEqual({
      success: true,
      count: 2,
    });
    expect(await clients.get(1)).toBeUndefined();
    expect(await clients.get(2)).toBeUndefined();
    expect(await clients.get(3)).toBeDefined();
    expect(await db.select().from(schema.oneTimeLink)).toEqual([]);
    expect(manager.serving).toHaveBeenCalledTimes(1);
  });

  test.each(['enable', 'disable', 'delete'])(
    'rejects the whole %s batch if any client belongs to another user',
    async (action) => {
      getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
      await clients.update(1, { enabled: false });
      const before = await clients.getAll();
      for (const ids of [
        [1, 3],
        [3, 1],
      ]) {
        await expect(request(action, ids)).rejects.toMatchObject({
          status: 403,
        });
        expect(await clients.getAll()).toEqual(before);
      }
      expect(manager.serving).not.toHaveBeenCalled();
      expectNoKeyGeneration();
    }
  );

  test.each(['enable', 'disable', 'delete'])(
    'rejects a missing client without changing any rows during %s',
    async (action) => {
      const before = await clients.getAll();
      for (const ids of [
        [1, 999],
        [999, 1],
      ]) {
        await expect(request(action, ids)).rejects.toMatchObject({
          status: 404,
        });
        expect(await clients.getAll()).toEqual(before);
      }
      expect(manager.serving).not.toHaveBeenCalled();
      expectNoKeyGeneration();
    }
  );

  test('rejects the whole enable batch if any client is expired', async () => {
    await db.update(schema.client).set({ enabled: false });
    await db
      .update(schema.client)
      .set({ expiresAt: '2000-01-01' })
      .where(eq(schema.client.id, 2));
    const before = await clients.getAll();
    for (const ids of [
      [1, 2],
      [2, 1],
    ]) {
      await expect(request('enable', ids)).rejects.toMatchObject({
        status: 422,
      });
      expect(await clients.getAll()).toEqual(before);
    }
    expect(manager.serving).not.toHaveBeenCalled();
    expectNoKeyGeneration();
    expect(await request('disable', [1, 2])).toEqual({
      success: true,
      count: 2,
    });
  });

  test.each([
    ['delete', []],
    ['delete', [0]],
    ['disable', [1.5]],
    ['enable', ['1']],
    ['unknown', [1]],
    ['delete', Array.from({ length: 101 }, (_, i) => i + 1)],
  ])('rejects invalid batches (%s)', async (action, ids) => {
    const before = await clients.getAll();
    await expect(
      request(action as string, ids as unknown[])
    ).rejects.toMatchObject({ status: 400 });
    expect(await clients.getAll()).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();
    expectNoKeyGeneration();
  });

  test('reports synchronization failures instead of claiming success', async () => {
    manager.servingReply.mockRejectedValueOnce(new Error('Sync failed'));
    await expect(request('disable', [1, 2])).rejects.toThrow('Sync failed');
    expect((await clients.get(1))?.enabled).toBe(false);
    expect((await clients.get(2))?.enabled).toBe(false);
    expect(manager.serving).toHaveBeenCalledOnce();
  });
});
