import { mkdtemp, readdir, readFile, rm, unlink } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { drizzle } from 'drizzle-orm/libsql';
import { expect, onTestFinished, test, vi } from 'vitest';

import { vpnFixture } from '../helpers/vpn';
import { keyPair, testKey } from '../helpers/wireguardKeys';

import { getDatabase, setDatabase } from '#db';
import * as schema from '#db/schema';
import { createStore } from '#db/store';
import * as clients from '#server/features/vpn/clients';
import * as settings from '#server/features/vpn/interface';
import * as vpn from '#server/features/vpn/lifecycle';
import { roles } from '#shared/utils/permissions';

const admin = { id: 1, role: roles.ADMIN };

async function fixture() {
  const dir = await mkdtemp(join(tmpdir(), 'withdrawal-'));
  onTestFinished(() => rm(dir, { recursive: true, force: true }));
  const url = 'file:' + join(dir, 'wg-easy.db');
  const { store, manager } = await vpnFixture(url);
  const observer = createClient({ url });
  onTestFinished(() => observer.close());
  await vpn.start();
  async function reopen() {
    await vpn.stop();
    setDatabase(createStore(drizzle({ client: observer, schema }), 'wg0'));
    manager.begin.mockClear();
    await vpn.start();
    return manager.begin.mock.calls.map(([command]) => command);
  }
  return { store, manager, observer, reopen };
}

function stopAfterCommit() {
  const store = getDatabase();
  // Drop the application immediately after COMMIT, before it can even
  // construct the first manager request or handle a missing reply.
  const transaction = store.transaction;
  store.transaction = async (run) => {
    await transaction(run);
    throw new Error('Stopped after commit');
  };
}

test.each(['disable', 'delete', 'expire'] as const)(
  'replays all possible keys after the app stops between %s commit and enforcement',
  async (action) => {
    const { store, reopen, manager } = await fixture();
    manager.servingReply.mockRejectedValueOnce(
      new Error('Lost rotation reply')
    );
    await expect(clients.apply(admin, 1, 'rotateKeyPair')).rejects.toThrow(
      'Lost rotation reply'
    );
    if (action === 'expire') {
      await store.clients.update(1, { expiresAt: '2000-01-01' });
    }
    stopAfterCommit();
    manager.begin.mockClear();
    await expect(
      action === 'expire' ? vpn.maintain() : clients.apply(admin, 1, action)
    ).rejects.toThrow('Stopped after commit');
    expect(manager.begin).not.toHaveBeenCalled();
    expect((await store.clients.get(1))?.enabled).toBe(
      action === 'delete' ? undefined : false
    );
    const commands = await reopen();
    expect(commands[0]?.revokedKeys?.toSorted()).toEqual(
      [keyPair.publicKey, testKey(31)].sort()
    );
    expect(commands[1]?.intent).toBe('boot');
    expect((await manager.live()).peers).toEqual([]);
    expect(await vpn.tunnelReady()).toBe(true);
    expect(await reopen()).toMatchObject([{ intent: 'boot' }]);
  }
);

test('a numeric route rejection cannot confirm a lost withdrawal or transfer a rotated key', async () => {
  const { store, manager } = await fixture();
  await vpn.commit((tx) => tx.interfaces.update({ firewallEnabled: true }));
  const id = await clients.create(admin, {
    name: 'Gateway',
    publicKey: testKey(32),
    expiresAt: null,
  });
  manager.servingReply.mockRejectedValueOnce(new Error('Lost rotation reply'));
  await expect(clients.apply(admin, 1, 'rotateKeyPair')).rejects.toThrow(
    'Lost rotation reply'
  );
  manager.servingReply.mockImplementationOnce(async ({ outcome }) => {
    expect(outcome.accessProof?.kind).toBe('removed');
    outcome.accessProof = undefined;
  });
  await expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
    status: 503,
    data: { committed: true },
  });
  const pending = [
    { id: 1, publicKey: keyPair.publicKey },
    { id: 1, publicKey: testKey(31) },
  ];
  expect(await store.peerWithdrawals.list()).toEqual(
    expect.arrayContaining(pending)
  );
  const original = await manager.readDevice();
  expect(original.peers).toEqual([expect.stringContaining(testKey(32))]);
  await store.interfaces.update({ routingTable: '600', mtu: 1360 });
  await store.clients.update(id, {
    serverAllowedIps: ['0.0.0.0/0', '192.0.2.0/24'],
  });
  await manager.control('default-table', '600');
  await manager.control('fault', 'before:peers');
  try {
    await expect(vpn.restart()).rejects.toThrow(
      /table 600.*conflicting route.*before:peers/s
    );
    expect(await vpn.tunnelReady()).toBe(false);
    expect(await manager.readDevice()).toEqual(original);
    expect(await readFile(join(manager.dir, 'iptables'), 'utf8')).toContain(
      'wg-easy rebuild wg0'
    );
  } finally {
    await manager.control('fault');
  }
  await expect(vpn.restart()).rejects.toThrow('table 600');
  expect(await vpn.tunnelReady()).toBe(true);
  expect(await manager.readDevice()).toEqual({
    ...original,
    peers: [
      `${testKey(32)} 10.8.0.3/32 192.0.2.0/24 fdcc:ad94:bacf:61a4::cafe:3/128`,
    ],
  });
  expect((await settings.get(admin)).syncReason).toContain(
    'removal is pending'
  );
  // A new SQLite owner cannot use the old key until the targeted proof arrives.
  await store.clients.update(id, { publicKey: testKey(31) });
  await expect(vpn.restart()).rejects.toThrow('key pending removal');
  expect((await manager.live()).peers).toEqual([]);
  await manager.crashBeforeReply('"accessProof"', () =>
    expect(vpn.maintain()).rejects.toThrow()
  );
  expect(await store.peerWithdrawals.list()).toEqual(
    expect.arrayContaining(pending)
  );
  expect((await manager.live()).peers).toEqual([]);
  await manager.control('default-table');
  await vpn.maintain();
  expect(await store.peerWithdrawals.list()).toEqual([]);
  expect((await manager.observeDevice()).generation).toBeNull();
  await vpn.maintain();
  expect((await manager.live()).peers).toEqual([
    expect.stringContaining(testKey(31)),
  ]);
});

test('a contradictory terminal report cannot confirm an exact withdrawal', async () => {
  const { store, manager } = await fixture();
  manager.servingReply.mockImplementationOnce(async ({ outcome }) => {
    expect(outcome.accessProof?.kind).toBe('removed');
    outcome.terminal = { scope: 'idle', state: 'unpublished' };
  });
  await expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
    status: 503,
    data: { committed: true },
  });
  expect(await store.peerWithdrawals.list()).toHaveLength(1);
  await vpn.maintain();
  expect(await store.peerWithdrawals.list()).toEqual([]);
});

test('a mismatched recovery proof cannot release a deleted key to another owner', async () => {
  const { store, reopen, manager } = await fixture();
  manager.servingReply.mockRejectedValueOnce(new Error('Lost deletion reply'));
  await expect(clients.apply(admin, 1, 'delete')).rejects.toMatchObject({
    status: 503,
  });
  await store.clients.insert({
    userId: 1,
    interfaceId: 'wg0',
    name: 'New owner',
    ipv4Address: '10.8.0.3',
    ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    publicKey: testKey(31),
    serverAllowedIps: [],
    persistentKeepalive: 0,
    enabled: true,
  });
  manager.reply.mockImplementationOnce(async ({ outcome }) => {
    outcome.accessProof = { kind: 'removed', fingerprint: '0'.repeat(64) };
  });
  vi.spyOn(console, 'error').mockImplementation(() => {});
  expect(await reopen()).toMatchObject([{ revokedKeys: [testKey(31)] }]);
  expect(await vpn.tunnelReady()).toBe(false);
  expect((await settings.get(admin)).syncReason).toContain(
    'removal is pending'
  );
  expect(await reopen()).toMatchObject([
    { revokedKeys: [testKey(31)] },
    { intent: 'boot' },
  ]);
  expect((await manager.live()).peers[0]).toContain(testKey(31));
});

test.each(["ABORT, 'record failed'", 'IGNORE'])(
  'a failed withdrawal record rolls back the edit without contacting Go (%s)',
  async (failure) => {
    const { observer, store, manager, reopen } = await fixture();
    await observer.execute(`CREATE TRIGGER reject_record BEFORE INSERT ON peer_withdrawals_table
    BEGIN SELECT RAISE(${failure}); END`);
    manager.begin.mockClear();
    await expect(clients.apply(admin, 1, 'delete')).rejects.toThrow();
    expect(manager.begin).not.toHaveBeenCalled();
    expect((await store.clients.get(1))?.enabled).toBe(true);
    expect((await settings.get(admin)).syncReason).toBeUndefined();
    expect(await reopen()).toMatchObject([{ intent: 'boot' }]);
    expect((await manager.live()).peers[0]).toContain(testKey(31));
  }
);

test('a failed acknowledgement keeps the withdrawal pending until a verified retry', async () => {
  const { observer, store, reopen, manager } = await fixture();
  await observer.execute(`CREATE TRIGGER reject_ack BEFORE DELETE ON peer_withdrawals_table
    BEGIN SELECT RAISE(ABORT, 'ack failed'); END`);
  await expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
    status: 503,
    data: { committed: true },
  });
  expect((await store.clients.get(1))?.enabled).toBe(false);
  expect((await manager.live()).peers).toEqual([]);
  expect((await settings.get(admin)).syncReason).toContain(
    'removal is pending'
  );
  expect((await settings.get(admin)).syncReason).toContain(
    'Could not record peer access verification.'
  );
  await observer.execute('DROP TRIGGER reject_ack');
  expect(await reopen()).toMatchObject([
    { revokedKeys: [testKey(31)] },
    { intent: 'boot' },
  ]);
  expect((await settings.get(admin)).syncReason).toBeUndefined();
});

test('a committed re-enable cancels only its own pending withdrawal', async () => {
  const { store, reopen, manager } = await fixture();
  const id = await clients.create(admin, { name: 'Second', expiresAt: null });
  const second = (await store.clients.get(id))!.publicKey;
  const lost = new Error('Lost peer update reply');
  manager.servingReply.mockRejectedValueOnce(lost).mockRejectedValueOnce(lost);
  await expect(
    clients.bulk(admin, { action: 'disable', clientIds: [1, id] })
  ).rejects.toMatchObject({ status: 503 });
  await expect(clients.apply(admin, 1, 'enable')).rejects.toThrow(lost.message);
  expect(await reopen()).toMatchObject([
    { revokedKeys: [second] },
    { intent: 'boot' },
  ]);
  expect((await manager.live()).peers).toEqual([
    expect.stringContaining(testKey(31)),
  ]);
});

test('re-enabling a new key cannot release an unverified old key to another owner', async () => {
  const { reopen, manager } = await fixture();
  const id = await clients.create(admin, {
    name: 'Second',
    publicKey: testKey(32),
    expiresAt: null,
  });
  const lost = new Error('Lost peer update reply');
  manager.servingReply.mockRejectedValueOnce(lost).mockRejectedValueOnce(lost);
  await expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
    status: 503,
  });
  await expect(clients.apply(admin, 1, 'rotateKeyPair')).rejects.toThrow(
    lost.message
  );
  await expect(
    clients.replacePublicKey(admin, id, {
      currentPublicKey: testKey(32),
      publicKey: testKey(31),
    })
  ).rejects.toMatchObject({ status: 409 });
  await expect(clients.apply(admin, 1, 'enable')).rejects.toMatchObject({
    status: 409,
  });
  expect(await reopen()).toMatchObject([
    { revokedKeys: [testKey(31)] },
    { intent: 'boot' },
  ]);
  expect((await manager.live()).peers).toHaveLength(2);
});

async function expireAfterTransfer() {
  const host = await observePreDown();
  const { store, manager } = host;
  const id = await clients.create(admin, {
    name: 'Second',
    publicKey: testKey(32),
    expiresAt: null,
  });
  const lost = new Error('Lost peer update reply');
  manager.servingReply.mockRejectedValueOnce(lost).mockRejectedValueOnce(lost);
  await expect(clients.apply(admin, 1, 'rotateKeyPair')).rejects.toThrow(
    lost.message
  );
  await expect(
    clients.replacePublicKey(admin, id, {
      currentPublicKey: testKey(32),
      publicKey: testKey(31),
    })
  ).rejects.toThrow(lost.message);
  await store.clients.update(1, { expiresAt: '2000-01-01' });
  manager.begin.mockClear();
  return host;
}

test('expiry withdraws disputed keys in one request and replays them after a lost proof', async () => {
  const { manager, reopen } = await expireAfterTransfer();
  await manager.crashBeforeReply('"accessProof"', () =>
    expect(vpn.maintain()).rejects.toMatchObject({ status: 503 })
  );
  expect(manager.begin).toHaveBeenCalledTimes(1);
  const revokedKeys = [keyPair.publicKey, testKey(31)];
  expect(manager.begin.mock.lastCall?.[0]).toMatchObject({
    intent: 'revoke',
    revokedKeys,
  });
  expect(await reopen()).toMatchObject([{ revokedKeys }, { intent: 'boot' }]);
  expect((await manager.live()).peers[0]).toContain(testKey(31));
});

test('a replacement worker receives every possible expired key before recovery', async () => {
  const { manager, snapshot } = await expireAfterTransfer();
  await manager.crashBeforeReply('"id":', () =>
    expect(manager.ready('wg0')).rejects.toThrow('Tunnel manager')
  );
  await vpn.maintain();
  expect(manager.begin.mock.calls[0]?.[0].revokedKeys?.toSorted()).toEqual(
    [keyPair.publicKey, testKey(31)].sort()
  );
  expect(await snapshot()).not.toContain(keyPair.publicKey);
  await vpn.maintain();
  expect((await manager.live()).peers).toEqual([
    expect.stringContaining(testKey(31)),
  ]);
});

test('shutdown during expiry withdrawal excludes expired keys from PreDown', async () => {
  const { manager, snapshot } = await expireAfterTransfer();
  let stopped: Promise<void> | undefined;
  manager.reply.mockImplementationOnce(async ({ result }) => {
    if (typeof result === 'object' && result?.kind === 'serving') {
      stopped = vpn.stop();
    }
  });
  await expect(vpn.maintain()).rejects.toMatchObject({ status: 503 });
  expect(stopped).toBeDefined();
  await stopped;
  expect(await snapshot()).not.toContain(keyPair.publicKey);
});

async function observePreDown() {
  const host = await fixture();
  await settings.updateHooks(admin, {
    preUp: '',
    postUp: '',
    postDown: '',
    preDown: 'cp "$CONFIG_FILE" "$WG_TEST_HOST/pre.conf"',
  });
  await vpn.restart();
  return {
    ...host,
    snapshot: () => readFile(join(host.manager.dir, 'pre.conf'), 'utf8'),
  };
}

test('a queued save replays pending removals before a replacement manager runs PreDown', async () => {
  const { manager, snapshot } = await observePreDown();
  await manager.crashBeforeReply('"kind":"serving"', () =>
    expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
      status: 503,
    })
  );
  expect((await manager.live()).peers[0]).toContain(testKey(31));
  manager.begin.mockClear();
  await clients.create(admin, { name: 'Second', expiresAt: null });
  expect(manager.begin.mock.calls[0]?.[0].revokedKeys).toEqual([testKey(31)]);
  expect(await snapshot()).not.toContain(testKey(31));
  expect((await manager.live()).peers[0]).toContain(keyPair.publicKey);
});

test('shutdown immediately after COMMIT withdraws the peer before PreDown', async () => {
  const { store, snapshot, reopen } = await observePreDown();
  const transaction = store.transaction;
  let stopped: Promise<void> | undefined;
  store.transaction = async (run) => {
    const result = await transaction(run);
    stopped = vpn.stop();
    return result;
  };
  await expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
    status: 503,
    data: { committed: true },
  });
  await stopped;
  expect(await snapshot()).not.toContain(testKey(31));
  expect(await reopen()).toMatchObject([
    { revokedKeys: [testKey(31)] },
    { intent: 'boot' },
  ]);
});

test('manual namespace recovery retains its archive without blocking later withdrawal replay', async () => {
  const { manager, reopen } = await observePreDown();
  await manager.crashBeforeReply('"kind":"serving"', () =>
    expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
      status: 503,
    })
  );
  const journal = '.wg-easy/go-hooks-wg0';
  const record = JSON.parse(await readFile(join(manager.dir, journal), 'utf8'));
  await manager.control(
    journal,
    JSON.stringify({ ...record, namespace: 'previous' })
  );
  await unlink(join(manager.dir, 'link.json'));
  vi.spyOn(console, 'error').mockImplementation(() => {});
  await reopen();
  expect((await settings.get(admin)).restartReason).toContain('namespace');
  await vpn.restart();
  expect(await vpn.tunnelReady()).toBe(true);
  expect((await manager.live()).peers).toEqual([]);
  expect(await reopen()).toMatchObject([{ intent: 'boot' }]);

  const dir = join(manager.dir, '.wg-easy');
  const archives = (await readdir(dir)).filter((name) =>
    name.startsWith('retired-wg-easy-')
  );
  expect(archives).toHaveLength(2);
  const archive = archives.find((name) => !name.endsWith('.conf'))!;
  const readArchive = () => readFile(join(dir, archive), 'utf8');
  const readConfig = () => readFile(join(dir, archive + '.conf'), 'utf8');
  const original = await readArchive();
  expect(JSON.parse(original)).toMatchObject({ namespace: 'previous' });
  const config = await readConfig();
  expect(config).toContain(testKey(31));

  await clients.apply(admin, 1, 'enable');
  expect((await manager.live()).peers[0]).toContain(testKey(31));
  stopAfterCommit();
  await expect(clients.apply(admin, 1, 'disable')).rejects.toThrow(
    'Stopped after commit'
  );
  expect(await getDatabase().peerWithdrawals.list()).toEqual([
    { id: 1, publicKey: testKey(31) },
  ]);
  expect(await reopen()).toMatchObject([
    { revokedKeys: [testKey(31)] },
    { intent: 'boot' },
  ]);
  expect(await vpn.tunnelReady()).toBe(true);
  expect(await getDatabase().peerWithdrawals.list()).toEqual([]);
  expect((await manager.live()).peers).toEqual([]);
  expect(await readArchive()).toBe(original);
  expect(await readConfig()).toBe(config);
});
