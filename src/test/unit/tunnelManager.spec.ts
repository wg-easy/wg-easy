import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { expect, onTestFinished, test, vi } from 'vitest';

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
    public: { endpoint: 'branch.example:51820', address: '192.0.2.8:51820' },
  };
  await store.clients.update(1, {
    serverEndpoint: checkedEndpoints.public.endpoint,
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
    clients: [{ serverEndpoint: checkedEndpoints.public.endpoint }],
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
    publicKey: 'site',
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
    expect(settings.clients.map((peer) => peer.publicKey)).toEqual(['site']);
    expect(families).toEqual(['IPv4']);
  }
  expect(manager.prepareRestart).toHaveBeenCalledTimes(3);
  expect(manager.recover).toHaveBeenCalledOnce();
});
