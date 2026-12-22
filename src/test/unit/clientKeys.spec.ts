import { eq } from 'drizzle-orm';
import { beforeEach, describe, expect, test, vi } from 'vitest';

import { recordManager } from '../helpers/tunnelManager';
import { requestEvent } from '../helpers/request';
import { databaseFixture } from '../helpers/database';
import {
  testKey,
  presharedKey,
  keyPair,
  mockWireGuardKeys,
  expectNoKeyGeneration,
} from '../helpers/wireguardKeys';

import { start } from '#server/features/vpn/lifecycle';
import * as clientOperations from '#server/features/vpn/clients';
import { roles } from '#shared/utils/permissions';
import * as schema from '#db/schema';
import { ClientUpdateSchema } from '#shared/contracts/client';
import { UserConfigUpdateSchema } from '#shared/contracts/userConfig';
import removePreSharedKey from '#server/api/client/[clientId]/preSharedKey.delete';
import rotatePreSharedKey from '#server/api/client/[clientId]/preSharedKey.post';
import rotateKeyPair from '#server/api/client/[clientId]/rotateKeyPair.post';
import createClient from '#server/api/client/index.post';
import replacePublicKey from '#server/api/client/[clientId]/publicKey.put';
import setKeyMode from '#server/api/client/[clientId]/keyMode.put';
import qrCode from '#server/api/client/[clientId]/qrcode.svg.get';
import * as provisioning from '#server/features/vpn/provisioning';
import { generateClientConfig } from '#server/features/vpn/configuration';

const { getCurrentUser } = vi.hoisted(() => ({
  getCurrentUser: vi.fn(),
}));

vi.mock('#server/features/identity/session', () => ({ getCurrentUser }));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));
vi.mock('#server/utils/config', () => ({
  OLD_ENV: {},
  WG_ENV: { WG_KIND: 'wireguard', WG_INTERFACE: 'wg0', PORT: '51821' },
}));
let manager: Awaited<ReturnType<typeof recordManager>>;
let keys: ReturnType<typeof mockWireGuardKeys>;

let store: Awaited<ReturnType<typeof databaseFixture>>['store'];
let clients: typeof store.clients;
let db: Awaited<ReturnType<typeof databaseFixture>>['db'];
// New clients are assigned to user 1, including those registered by an admin.
const owner = { id: 1, role: roles.CLIENT };
const otherOwner = { id: 2, role: roles.CLIENT };
const admin = { id: 3, role: roles.ADMIN };

function event(clientId = '1', body?: Record<string, unknown>) {
  const event = requestEvent(
    `http://localhost/api/client/${clientId}`,
    body === undefined
      ? undefined
      : {
          method: 'PUT',
          headers: { 'content-type': 'application/json' },
          body: JSON.stringify(body),
        }
  );
  event.context.params = { clientId };
  return event;
}

beforeEach(async () => {
  vi.resetAllMocks();

  getCurrentUser.mockResolvedValue(admin);
  keys = mockWireGuardKeys();

  ({ db, store } = await databaseFixture());
  manager = await recordManager();
  await db.insert(schema.user).values(
    [owner, otherOwner, admin].map((actor) => ({
      ...actor,
      username: `user-${actor.id}`,
      name: `User ${actor.id}`,
      totpVerified: false,
      enabled: true,
    }))
  );
  await db.update(schema.userConfig).set({ host: 'vpn.example.com' });
  await db.insert(schema.client).values(
    [1, 2].map((id) => ({
      id,
      userId: owner.id,
      interfaceId: 'wg0',
      name: `Client ${id}`,
      ipv4Address: `10.8.0.${id + 1}`,
      ipv6Address: `fdcc:ad94:bacf:61a4::cafe:${id + 1}`,
      privateKey: `private-key-${id}`,
      publicKey: testKey(30 + id),
      preSharedKey: testKey(40 + id),
      serverAllowedIps: [],
      persistentKeepalive: 0,
      enabled: true,
    }))
  );
  clients = store.clients;
  await start();
  keys.generateKeyPair.mockClear();
});

async function configurations(clientId = 1) {
  const client = (await clients.get(clientId))!;
  const wgInterface = await store.interfaces.get();
  const userConfig = await store.userConfigs.get();
  return {
    peer: (manager.serving.mock.lastCall ??
      manager.cold.mock.lastCall)?.[0].clients.find(
      (peer) => peer.id === clientId
    ),
    client: generateClientConfig(wgInterface, userConfig, client),
  };
}

async function issueLink(clientId = 1) {
  await provisioning.generateOneTimeLink(owner, clientId);
  const link = await db.query.oneTimeLink.findFirst({
    where: eq(schema.oneTimeLink.id, clientId),
  });
  const token = link!.oneTimeLink;
  expect(token).toMatch(/^[A-Za-z0-9]{8}$/);
  return token;
}

describe('device-held private keys', () => {
  const firstKey = Buffer.alloc(32, 1).toString('base64');
  const nextKey = Buffer.alloc(32, 2).toString('base64');

  function register(publicKey: string) {
    return createClient(
      requestEvent('http://localhost/api/client', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ name: 'Router', expiresAt: null, publicKey }),
      })
    );
  }

  function replace(
    clientId: number,
    currentPublicKey: string,
    publicKey: string
  ) {
    return replacePublicKey(
      event(String(clientId), { currentPublicKey, publicKey })
    );
  }

  test.each([true, false])(
    'registers a public key with preshared-key generation %s',
    async (generate) => {
      await store.userConfigs.update({ defaultGeneratePreSharedKey: generate });
      const { clientId } = await register(`  ${firstKey}\n`);
      expect(keys.generateKeyPair).not.toHaveBeenCalled();
      expect(await clients.get(clientId)).toMatchObject({
        privateKey: null,
        publicKey: firstKey,
        preSharedKey: generate ? presharedKey : null,
      });
      const page = await clients.getPage({ page: 1, pageSize: 25 });
      expect(
        page.clients.find((client) => client.id === clientId)
      ).toMatchObject({ hasPrivateKey: false });
      expect(await clients.getPublic(1)).toMatchObject({ hasPrivateKey: true });
      const download = await provisioning.download(admin, clientId);
      expect(download.filename).toBe('Router.template.conf');
      expect(download.contents).toContain('# PrivateKey =');
      expect(download.contents).not.toMatch(/^PrivateKey =/m);
      expect(download.contents.includes(`PresharedKey = ${presharedKey}`)).toBe(
        generate
      );
      expect(
        manager.serving.mock.lastCall?.[0].clients.find(
          (p) => p.id === clientId
        )
      ).toMatchObject({
        publicKey: firstKey,
        preSharedKey: generate ? presharedKey : null,
      });
      const token = await issueLink(clientId);
      expect(await provisioning.redeemOneTimeLink(token)).toEqual(download);
      await expect(qrCode(event(String(clientId)))).rejects.toMatchObject({
        status: 409,
        message: expect.stringContaining('configuration template'),
      });
    }
  );

  test('a blank public key selects automatic key generation', async () => {
    const { clientId } = await register('  ');
    expect(await clients.get(clientId)).toMatchObject({
      privateKey: keyPair.privateKey,
      publicKey: keyPair.publicKey,
    });
  });

  test('an owner can replace a public key and retry without changing other settings or synchronizing twice', async () => {
    const { clientId } = await register(firstKey);
    const before = await clients.get(clientId);
    getCurrentUser.mockResolvedValue(owner);
    manager.serving.mockClear();
    await replace(clientId, firstKey, ` ${nextKey} `);
    expect(await clients.get(clientId)).toEqual({
      ...before,
      publicKey: nextKey,
      updatedAt: expect.any(String),
    });
    const config = manager.serving.mock.lastCall?.[0].clients.map(
      (p) => p.publicKey
    );
    expect(config).toContain(nextKey);
    expect(config).not.toContain(firstKey);
    await replace(clientId, firstKey, nextKey);
    await expect(replace(clientId, firstKey, firstKey)).rejects.toMatchObject({
      status: 409,
    });
    expect(manager.serving).toHaveBeenCalledOnce();
    await expect(rotateKeyPair(event(String(clientId)))).rejects.toMatchObject({
      status: 409,
    });
    await expect(replace(1, testKey(31), firstKey)).rejects.toMatchObject({
      status: 409,
    });
    getCurrentUser.mockResolvedValue(otherOwner);
    await expect(replace(clientId, nextKey, firstKey)).rejects.toMatchObject({
      status: 403,
    });
    expect((await clients.get(clientId))?.publicKey).toBe(nextKey);
    expect(manager.serving).toHaveBeenCalledOnce();
  });

  test('only the first failed key replacement reports a committed change', async () => {
    const { clientId } = await register(firstKey);
    getCurrentUser.mockResolvedValue(owner);
    await manager.control('fault', 'read-routes');
    try {
      await expect(replace(clientId, firstKey, nextKey)).rejects.toMatchObject({
        data: { committed: true },
      });
      expect((await clients.get(clientId))?.publicKey).toBe(nextKey);
      await expect(replace(clientId, firstKey, nextKey)).rejects.toMatchObject({
        message: 'The tunnel could not apply the client settings.',
        data: undefined,
      });
    } finally {
      await manager.control('fault');
    }
  });

  test('creation and replacement reject invalid or conflicting keys before applying changes', async () => {
    const { clientId } = await register(firstKey);
    const serverKey = Buffer.alloc(32, 3).toString('base64');
    await store.interfaces.update({ publicKey: serverKey });
    await clients.update(2, { publicKey: nextKey, enabled: false });
    manager.serving.mockClear();
    for (const [key, status] of [
      ['bad', 400],
      [Buffer.alloc(32).toString('base64'), 400],
      [firstKey.slice(0, -2) + 'B=', 400],
      [serverKey, 422],
      [nextKey, 409],
    ] as const) {
      await expect(register(key)).rejects.toMatchObject({ status });
      await expect(replace(clientId, firstKey, key)).rejects.toMatchObject({
        status,
      });
    }
    await expect(replace(clientId, firstKey, ' ')).rejects.toMatchObject({
      status: 400,
    });
    expect(await clients.getAll()).toHaveLength(3);
    expect((await clients.get(clientId))?.publicKey).toBe(firstKey);
    expect(manager.serving).not.toHaveBeenCalled();
  });
});

describe('converting client keys', () => {
  const original = Buffer.alloc(32, 1).toString('base64');
  const replacement = Buffer.alloc(32, 2).toString('base64');

  test.each([original, replacement])(
    'converts a disabled client in place using device public key %s',
    async (publicKey) => {
      getCurrentUser.mockResolvedValue(owner);
      await clients.update(1, { publicKey: original, enabled: false });
      const before = await clients.get(1);
      const managedLink = await issueLink();
      const useDevice = () =>
        setKeyMode(
          event('1', {
            mode: 'device',
            currentPublicKey: original,
            publicKey: ` ${publicKey} `,
          })
        );
      await useDevice();
      expect(await clients.get(1)).toEqual({
        ...before,
        privateKey: null,
        publicKey,
        updatedAt: expect.any(String),
      });
      await expect(
        provisioning.redeemOneTimeLink(managedLink)
      ).rejects.toMatchObject({ status: 404 });
      const templateLink = await issueLink();
      await expect(
        provisioning.redeemOneTimeLink(managedLink)
      ).rejects.toMatchObject({ status: 404 });
      await useDevice();
      expect(await provisioning.redeemOneTimeLink(templateLink)).toMatchObject({
        isTemplate: true,
      });

      const useManaged = () =>
        setKeyMode(
          event('1', { mode: 'managed', currentPublicKey: publicKey })
        );
      await Promise.all([useManaged(), useManaged()]);
      expect(await clients.get(1)).toEqual({
        ...before,
        privateKey: keyPair.privateKey,
        publicKey: keyPair.publicKey,
        updatedAt: expect.any(String),
      });
      await expect(
        provisioning.redeemOneTimeLink(templateLink)
      ).rejects.toMatchObject({ status: 404 });
      const freshLink = await issueLink();
      await expect(
        provisioning.redeemOneTimeLink(templateLink)
      ).rejects.toMatchObject({ status: 404 });
      expect(await provisioning.redeemOneTimeLink(freshLink)).toMatchObject({
        isTemplate: false,
      });
      keys.generateKeyPair.mockClear();
      await useManaged();
      expectNoKeyGeneration();
      expect(manager.serving).toHaveBeenCalledTimes(2);
    }
  );

  test('rejects unauthorized, stale and invalid conversions without changing keys or links', async () => {
    await clients.update(1, { publicKey: original });
    await clients.update(2, { publicKey: replacement, enabled: false });
    const before = await clients.get(1);
    const token = await issueLink();
    const useDevice = (currentPublicKey: string, publicKey: string) =>
      setKeyMode(event('1', { mode: 'device', currentPublicKey, publicKey }));
    getCurrentUser.mockResolvedValue(otherOwner);
    await expect(useDevice(original, original)).rejects.toMatchObject({
      status: 403,
    });
    getCurrentUser.mockResolvedValue(owner);
    await expect(useDevice(replacement, original)).rejects.toMatchObject({
      status: 409,
    });
    await expect(useDevice(original, replacement)).rejects.toMatchObject({
      status: 409,
    });
    await expect(useDevice(original, ' ')).rejects.toMatchObject({
      status: 400,
    });
    expect(await clients.get(1)).toEqual(before);
    expect(await provisioning.redeemOneTimeLink(token)).toMatchObject({
      isTemplate: false,
    });
    expect(manager.serving).not.toHaveBeenCalled();
  });

  test('a failed key generation preserves the device key and its template link', async () => {
    await clients.update(1, { publicKey: original, privateKey: null });
    const before = await clients.get(1);
    const token = await issueLink();
    keys.generateKeyPair.mockRejectedValueOnce(
      new Error('Failed to generate key')
    );
    await expect(
      setKeyMode(event('1', { mode: 'managed', currentPublicKey: original }))
    ).rejects.toThrow('Failed to generate key');
    expect(await clients.get(1)).toEqual(before);
    expect(await provisioning.redeemOneTimeLink(token)).toMatchObject({
      isTemplate: true,
    });
  });
});

describe('client key actions', () => {
  test.each(['create', 'rotate', 'convert'] as const)(
    'allows other client updates while %s is generating a key pair',
    async (operation) => {
      const original = Buffer.alloc(32, 1).toString('base64');
      await clients.update(1, {
        publicKey: original,
        privateKey: operation === 'convert' ? null : 'private-key-1',
      });
      const entered = Promise.withResolvers<undefined>();
      const generation = Promise.withResolvers<typeof keyPair>();
      keys.generateKeyPair.mockImplementationOnce(() => {
        entered.resolve(undefined);
        return generation.promise;
      });
      const pending = {
        create: () =>
          clientOperations.create(admin, { name: 'Laptop', expiresAt: null }),
        rotate: () => rotateKeyPair(event()),
        convert: () =>
          setKeyMode(
            event('1', { mode: 'managed', currentPublicKey: original })
          ),
      }[operation]();
      await entered.promise;
      const disable = clientOperations.apply(owner, 2, 'disable');
      try {
        await vi.waitFor(() => expect(manager.serving).toHaveBeenCalledOnce());
        await disable;
        expect((await clients.get(2))?.enabled).toBe(false);
      } finally {
        generation.resolve(keyPair);
        await Promise.all([pending, disable]);
      }
    }
  );

  test('discards a generated key pair if the device key changed during conversion', async () => {
    const original = Buffer.alloc(32, 1).toString('base64');
    const replacement = Buffer.alloc(32, 2).toString('base64');
    await clients.update(1, { publicKey: original, privateKey: null });
    const link = await issueLink();
    keys.generateKeyPair.mockImplementationOnce(async () => {
      await clientOperations.replacePublicKey(owner, 1, {
        currentPublicKey: original,
        publicKey: replacement,
      });
      return keyPair;
    });
    await expect(
      setKeyMode(event('1', { mode: 'managed', currentPublicKey: original }))
    ).rejects.toMatchObject({ status: 409 });
    expect(await clients.get(1)).toMatchObject({
      publicKey: replacement,
      privateKey: null,
    });
    expect(await provisioning.redeemOneTimeLink(link)).toMatchObject({
      isTemplate: true,
    });
    expect(manager.serving).toHaveBeenCalledOnce();
  });

  test.each([true, false])(
    'creates clients with preshared-key generation set to %s',
    async (defaultGeneratePreSharedKey) => {
      const { userConfigs } = store;
      const defaults = await userConfigs.get();
      expect(defaults.defaultGeneratePreSharedKey).toBe(true);
      const existing = await clients.getAll();
      await userConfigs.update(
        UserConfigUpdateSchema.parse({
          ...defaults,
          defaultGeneratePreSharedKey,
        })
      );
      expect((await userConfigs.get()).defaultGeneratePreSharedKey).toBe(
        defaultGeneratePreSharedKey
      );
      expect(await clients.getAll()).toEqual(existing);

      const clientId = await clientOperations.create(admin, {
        name: 'New client',
        expiresAt: null,
      });
      expect(await clients.get(clientId)).toMatchObject({
        privateKey: keyPair.privateKey,
        publicKey: keyPair.publicKey,
        preSharedKey: defaultGeneratePreSharedKey ? presharedKey : null,
      });
      expect(await clients.getPublic(clientId)).toMatchObject({
        hasPreSharedKey: defaultGeneratePreSharedKey,
      });
    }
  );

  test('removes only the selected preshared key and updates both configurations', async () => {
    const before = await clients.get(1);
    const other = await clients.get(2);
    expect(await clients.getPublic(1)).toMatchObject({ hasPreSharedKey: true });
    const original = await configurations();
    expect(original.client).toContain(`PresharedKey = ${testKey(41)}\n`);
    expect(original.peer?.preSharedKey).toBe(testKey(41));

    expect(await removePreSharedKey(event())).toEqual({ success: true });
    expect(await clients.get(1)).toEqual({
      ...before,
      preSharedKey: null,
      updatedAt: expect.any(String),
    });
    expect(await clients.get(2)).toEqual(other);
    expect(await clients.getPublic(1)).toMatchObject({
      hasPreSharedKey: false,
    });
    expect(manager.serving).toHaveBeenCalledOnce();

    const updated = await configurations();
    expect(updated.client).not.toMatch(/^PresharedKey\s*=/m);
    expect(updated.peer?.preSharedKey).toBeNull();

    expect(await removePreSharedKey(event())).toEqual({ success: true });
    expect(await configurations()).toEqual(updated);
  });

  test('rotates the pair together without changing the preshared key or other clients', async () => {
    const before = await clients.get(1);
    const other = await clients.get(2);
    expect(await rotateKeyPair(event())).toEqual({ success: true });
    expect(await clients.get(1)).toEqual({
      ...before,
      privateKey: keyPair.privateKey,
      publicKey: keyPair.publicKey,
      updatedAt: expect.any(String),
    });
    expect(await clients.get(2)).toEqual(other);
    expect(manager.serving).toHaveBeenCalledOnce();
    expect(
      manager.serving.mock.lastCall?.[0].clients.map((p) => p.publicKey)
    ).toContain(keyPair.publicKey);
    expect(
      manager.serving.mock.lastCall?.[0].clients.map((p) => p.publicKey)
    ).not.toContain(testKey(31));
    expect(manager.serving.mock.lastCall?.[0].name).toBe('wg0');

    const publicClient = await clients.getPublic(1);
    expect(publicClient).toMatchObject({
      publicKey: keyPair.publicKey,
      hasPreSharedKey: true,
    });
    expect(publicClient).not.toHaveProperty('privateKey');
    expect(publicClient).not.toHaveProperty('preSharedKey');
    const updated = await configurations();
    expect(updated.client).toContain(`\nPrivateKey = ${keyPair.privateKey}\n`);
    expect(updated.peer?.publicKey).toBe(keyPair.publicKey);
  });

  test.each([null, testKey(41)])(
    'generates a preshared key when the previous key is %s',
    async (preSharedKey) => {
      await db
        .update(schema.client)
        .set({ preSharedKey })
        .where(eq(schema.client.id, 1));
      const before = await clients.get(1);
      const other = await clients.get(2);

      expect(await rotatePreSharedKey(event())).toEqual({ success: true });
      expect(await clients.get(1)).toEqual({
        ...before,
        preSharedKey: presharedKey,
        updatedAt: expect.any(String),
      });
      expect(await clients.get(2)).toEqual(other);
      expect(manager.serving).toHaveBeenCalledOnce();

      const publicClient = await clients.getPublic(1);
      expect(publicClient).toMatchObject({ hasPreSharedKey: true });
      expect(publicClient).not.toHaveProperty('preSharedKey');
      const updated = await configurations();
      expect(updated.client).toContain(`\nPresharedKey = ${presharedKey}\n`);
      expect(updated.peer?.preSharedKey).toBe(presharedKey);
    }
  );

  test('preserves the preshared key when generation fails or returns an empty key', async () => {
    const before = await clients.get(1);
    keys.generatePreSharedKey.mockRejectedValueOnce(
      new Error('Key generation failed')
    );

    await expect(rotatePreSharedKey(event())).rejects.toThrow(
      'Key generation failed'
    );
    expect(await clients.get(1)).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();

    keys.generatePreSharedKey.mockResolvedValueOnce('');
    await expect(rotatePreSharedKey(event())).rejects.toThrow(
      'Failed to generate preshared key'
    );
    expect(await clients.get(1)).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();
  });

  test('preserves the current pair when key generation fails', async () => {
    const before = await clients.get(1);
    keys.generateKeyPair.mockRejectedValueOnce(
      new Error('Key generation failed')
    );
    await expect(rotateKeyPair(event())).rejects.toThrow(
      'Key generation failed'
    );
    expect(await clients.get(1)).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();
  });

  test('editing client details preserves the current keys', async () => {
    const stale = await clients.get(1);
    await removePreSharedKey(event());
    await rotateKeyPair(event());
    await clients.update(
      1,
      ClientUpdateSchema.parse({ ...stale, name: 'Renamed' })
    );
    expect(await clients.get(1)).toMatchObject({
      name: 'Renamed',
      privateKey: keyPair.privateKey,
      publicKey: keyPair.publicKey,
      preSharedKey: null,
    });
  });

  describe.each([
    ['remove preshared key', removePreSharedKey],
    ['rotate preshared key', rotatePreSharedKey],
    ['rotate key pair', rotateKeyPair],
  ] as const)('%s authorization', (_name, action) => {
    test('allows the client owner', async () => {
      getCurrentUser.mockResolvedValue(owner);
      expect(await action(event())).toEqual({ success: true });
      expect(manager.serving).toHaveBeenCalledOnce();
    });

    test('rejects a different owner without modifying keys', async () => {
      const before = await clients.get(1);
      getCurrentUser.mockResolvedValue(otherOwner);
      await expect(action(event())).rejects.toMatchObject({ status: 403 });
      expect(await clients.get(1)).toEqual(before);
      expectNoKeyGeneration();
      expect(manager.serving).not.toHaveBeenCalled();
    });

    test('reports a missing client without generating keys or syncing', async () => {
      await expect(action(event('999'))).rejects.toMatchObject({
        status: 404,
      });
      expectNoKeyGeneration();
      expect(manager.serving).not.toHaveBeenCalled();
    });
  });
});
