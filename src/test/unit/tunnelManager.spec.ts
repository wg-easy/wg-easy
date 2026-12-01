import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { expect, onTestFinished, test, vi } from 'vitest';

import { testKey } from '../helpers/wireguardKeys';
import { vpnFixture } from '../helpers/vpn';

import * as lifecycle from '#server/features/vpn/lifecycle';
import * as ipc from '#server/features/vpn/tunnelManager';

test('bounds pending stats reads while lifecycle commands can still complete', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'wg-manager-'));
  const executable = join(dir, 'manager.mjs');
  await writeFile(
    executable,
    `#!${process.execPath}
import { createInterface } from 'node:readline';
const waiting = [];
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method } = JSON.parse(line);
  if (method === 'tunnel.peerStats') {
    waiting.push(id);
  } else {
    console.log(JSON.stringify({ id, result: 'pong' }));
    for (const id of waiting.splice(0)) console.log(JSON.stringify({ id, result: [] }));
  }
}
`,
    { mode: 0o700 }
  );
  const manager = ipc.startTunnelManager(executable);
  onTestFinished(async () => {
    await manager.close();
    await rm(dir, { recursive: true, force: true });
  });
  const reads = Array.from({ length: 8 }, () => manager.peerStats('wg0'));
  await expect(manager.peerStats('wg0')).rejects.toMatchObject({ status: 503 });
  await expect(manager.ping()).resolves.toBe('pong');
  await expect(Promise.all(reads)).resolves.toHaveLength(8);
  const next = manager.peerStats('wg0');
  await manager.ping();
  await expect(next).resolves.toEqual([]);
});

test('recovers before applying the latest saved subnet and hooks after a manager crash', async () => {
  const { store } = await vpnFixture();
  const checkedEndpoints = {
    [testKey(31)]: {
      endpoint: 'branch.example:51820',
      address: '192.0.2.8:51820',
    },
  };
  await store.clients.update(1, {
    serverEndpoint: checkedEndpoints[testKey(31)]!.endpoint,
  });
  const dir = await mkdtemp(join(tmpdir(), 'wg-manager-'));
  const executable = join(dir, 'manager.mjs');
  const log = join(dir, 'requests');
  await writeFile(
    executable,
    `#!${process.execPath}
import { appendFileSync } from 'node:fs';
import { createInterface } from 'node:readline';
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method, params } = JSON.parse(line);
  appendFileSync(${JSON.stringify(log)}, JSON.stringify({ pid: process.pid, method, params }) + '\\n');
  const link = { name: 'wg0', kind: 'wireguard', index: 1, mtu: 1420, up: true, owned: true };
  const result = method === 'tunnel.prepareRestart' ? ${JSON.stringify(checkedEndpoints)} : method === 'tunnel.start' ? link : true;
  console.log(JSON.stringify({ id, result }));
}
`,
    { mode: 0o700 }
  );
  vi.mocked(ipc.startTunnelManager).mockRestore();
  const spawn = ipc.startTunnelManager;
  vi.spyOn(ipc, 'startTunnelManager').mockImplementation(() =>
    spawn(executable)
  );
  onTestFinished(async () => {
    await lifecycle.stop();
    await rm(dir, { recursive: true, force: true });
  });
  const requests = async () =>
    (await readFile(log, 'utf8'))
      .trim()
      .split('\n')
      .map((line) => JSON.parse(line));
  await lifecycle.start();
  await lifecycle.stageCidrs({
    ipv4Cidr: '10.9.0.1/24',
    ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
  });
  await lifecycle.commit(async (tx) => {
    await tx.interfaces.update({ port: 51900, firewallEnabled: true });
    await tx.hooks.update({ postDown: 'new {{ipv4Cidr}} {{port}}' });
  });
  const live = (await requests()).at(-1);
  expect(live).toMatchObject({
    method: 'tunnel.apply',
    params: {
      device: { listenPort: 51900 },
      network: { ipv4Cidr: '10.9.0.1/24' },
      clients: [{ ipv4Address: '10.8.0.2' }],
      firewall: { enabled: true },
      hooks: { postDown: 'new {{ipv4Cidr}} {{port}}' },
    },
  });
  process.kill(live.pid, 'SIGKILL');
  await vi.waitFor(
    async () => {
      const next = (await requests()).filter((r) => r.pid !== live.pid);
      expect(next.map((r) => r.method)).toEqual([
        'tunnel.recover',
        'tunnel.start',
      ]);
      expect(next[1].params).toMatchObject({
        device: { listenPort: 51900 },
        hooks: { postDown: 'new {{ipv4Cidr}} {{port}}' },
        clients: [{ ipv4Address: '10.9.0.2' }],
      });
    },
    { timeout: 5000 }
  );
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
  await lifecycle.restart();
  const replacement = (await requests()).slice(-3);
  expect(replacement.map((r) => r.method)).toEqual([
    'tunnel.prepareRestart',
    'tunnel.recover',
    'tunnel.start',
  ]);
  expect(replacement[2].params).toMatchObject({
    checkedEndpoints,
    clients: [{ serverEndpoint: checkedEndpoints[testKey(31)]!.endpoint }],
  });
});

test('probes newly required reply families before committing, and permits revocations', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await lifecycle.start();
  manager.check.mockRejectedValueOnce(
    new Error('IPv6 conntrack is unavailable')
  );
  await expect(
    lifecycle.commit((tx) =>
      tx.clients.update(1, { serverAllowedIps: ['2001:db8::/64'] })
    )
  ).rejects.toMatchObject({ status: 422 });
  expect(manager.check).toHaveBeenCalledExactlyOnceWith('wg0', {
    replyFamilies: ['IPv6'],
  });
  expect((await store.clients.get(1))?.serverAllowedIps).toEqual([]);
  await lifecycle.commit((tx) => tx.clients.update(1, { enabled: false }));
  expect(manager.applyTunnel.mock.lastCall?.[0].clients).toEqual([]);
});

test('sends revocations with the restart probe while a routed reply family is unavailable', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await store.clients.insert({
    userId: 1,
    interfaceId: 'wg0',
    name: 'Remaining site',
    publicKey: testKey(32),
    ipv4Address: '10.8.0.3',
    ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    serverAllowedIps: ['192.0.2.0/24'],
    persistentKeepalive: 0,
    enabled: true,
  });
  await lifecycle.start();
  manager.prepareRestart.mockRejectedValue(new Error('IPv4 probe unavailable'));
  await expect(lifecycle.restart()).rejects.toThrow('IPv4 probe unavailable');
  await expect(
    lifecycle.commit((tx) => tx.clients.update(1, { enabled: false }))
  ).rejects.toThrow('IPv4 probe unavailable');
  await expect(lifecycle.maintain()).rejects.toThrow('IPv4 probe unavailable');
  for (const [settings, families] of manager.prepareRestart.mock.calls.slice(
    1
  )) {
    expect(settings.clients.map((peer) => peer.publicKey)).toEqual([
      testKey(32),
    ]);
    expect(families).toEqual(['IPv4']);
  }
  expect(manager.prepareRestart).toHaveBeenCalledTimes(3);
  expect(manager.recover).toHaveBeenCalledOnce();
});

test('rolls back invalid settings before any host preflight or apply', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  for (const value of [
    { serverEndpoint: 'missing-port' },
    { serverAllowedIps: ['fe80::1%eth0'] },
    { firewallIps: ['[::1:443'] },
    { preSharedKey: 'secret-material' },
    { publicKey: (await store.interfaces.get()).publicKey },
  ]) {
    await expect(
      lifecycle.commit((tx) => tx.clients.update(1, value))
    ).rejects.toMatchObject({ status: 422 });
  }
  expect(await store.clients.get(1)).toMatchObject({
    serverEndpoint: null,
    serverAllowedIps: [],
    firewallIps: null,
    preSharedKey: null,
    publicKey: testKey(31),
  });
  expect(manager.check).not.toHaveBeenCalled();
  expect(manager.applyTunnel).not.toHaveBeenCalled();
  expect(manager.reconcileAccess).not.toHaveBeenCalled();
});

test('rejects a corrupt saved peer before restart and sends only valid access settings for a revocation', async () => {
  const { store, manager } = await vpnFixture();
  const client = (await store.clients.get(1))!;
  await store.clients.insert({
    ...client,
    id: 2,
    ipv4Address: '10.8.0.3',
    ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    publicKey: testKey(32),
  });
  await lifecycle.start();
  await store.clients.update(1, {
    serverEndpoint: 'broken',
    serverAllowedIps: ['bad', '192.0.2.0/24'],
  });
  await expect(lifecycle.restart()).rejects.toMatchObject({ status: 422 });
  await expect(
    lifecycle.commit((tx) => tx.clients.setEnabled([2], false), 'revoke')
  ).rejects.toMatchObject({ status: 422 });
  expect(manager.reconcileAccess.mock.lastCall?.[0]).toMatchObject({
    settings: {
      clients: [
        { id: 1, serverEndpoint: null, serverAllowedIps: ['192.0.2.0/24'] },
      ],
    },
    exportFields: { 1: { endpoint: 'broken', invalidSites: ['bad'] } },
  });
  expect(manager.prepareRestart).not.toHaveBeenCalled();
  expect(manager.applyTunnel).not.toHaveBeenCalled();
  expect(manager.recover).toHaveBeenCalledOnce();
  expect((await store.clients.get(2))?.enabled).toBe(false);
});

test('keeps invalid saved peer keys out of a cold start until repaired', async () => {
  const { store, manager } = await vpnFixture();
  const log = vi.spyOn(console, 'error').mockImplementation(() => {});
  await store.clients.update(1, { preSharedKey: 'secret-material' });
  await lifecycle.start();
  await lifecycle.maintain();
  expect(manager.startTunnel).not.toHaveBeenCalled();
  expect(manager.recover).toHaveBeenCalledOnce();
  expect(log.mock.calls.flat().map(String).join(' ')).not.toContain(
    'secret-material'
  );
  await lifecycle.commit((tx) => tx.clients.update(1, { preSharedKey: null }));
  expect(manager.startTunnel).toHaveBeenCalledOnce();
});
