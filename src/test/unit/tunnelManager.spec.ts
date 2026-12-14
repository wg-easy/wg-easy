import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { format } from 'node:util';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { sql } from 'drizzle-orm';
import { expect, onTestFinished, test, vi } from 'vitest';

import { testKey } from '../helpers/wireguardKeys';
import { vpnFixture } from '../helpers/vpn';

import * as lifecycle from '#server/features/vpn/lifecycle';
import * as interfaces from '#server/features/vpn/interface';
import * as ipc from '#server/features/vpn/tunnelManager';
import { WG_ENV } from '#server/utils/config';
import { roles } from '#shared/utils/permissions';

const admin = { id: 1, role: roles.ADMIN };

test('shutdown interrupts a startup hook and drains queued work without reconnecting', async () => {
  const { manager } = await vpnFixture();
  vi.spyOn(console, 'error').mockImplementation(() => {});
  const hookStarted = Promise.withResolvers<undefined>();
  const hook = Promise.withResolvers<never>();
  const exited = Promise.withResolvers<undefined>();
  manager.exited = exited.promise;
  manager.startTunnel.mockImplementationOnce(() => {
    hookStarted.resolve(undefined);
    return hook.promise;
  });
  manager.close.mockImplementationOnce(() => {
    hook.reject(new Error('Startup hook canceled'));
    return exited.promise;
  });
  const startup = lifecycle.start();
  await hookStarted.promise;
  const reading = Promise.withResolvers<undefined>();
  const finishRead = Promise.withResolvers<undefined>();
  const queuedRead = lifecycle.commit(async (tx) => {
    reading.resolve(undefined);
    await finishRead.promise;
    await tx.interfaces.get();
    return lifecycle.unchanged;
  });
  const queuedMutation = vi.fn(async () => {});
  const rejectedWrite = expect(
    lifecycle.commit(queuedMutation, 'peer')
  ).rejects.toThrow('shutting down');
  const queuedRestart = expect(lifecycle.restart()).rejects.toThrow(
    'shutting down'
  );
  const httpDrained = Promise.withResolvers<undefined>();
  const stopped = lifecycle.stop(httpDrained.promise);
  const onStopped = vi.fn();
  void stopped.then(onStopped);
  expect(manager.close).toHaveBeenCalledOnce();
  await startup;
  await reading.promise;
  exited.resolve(undefined);
  await new Promise<void>((resolve) => setImmediate(resolve));
  expect(onStopped).not.toHaveBeenCalled();
  await expect(lifecycle.restart()).rejects.toThrow('shutting down');
  finishRead.resolve(undefined);
  await queuedRead;
  await new Promise<void>((resolve) => setImmediate(resolve));
  expect(onStopped).not.toHaveBeenCalled();
  await expect(lifecycle.restart()).rejects.toThrow('shutting down');
  httpDrained.resolve(undefined);
  await Promise.all([stopped, queuedRestart, rejectedWrite]);
  expect(queuedMutation).not.toHaveBeenCalled();
  expect(ipc.startTunnelManager).toHaveBeenCalledOnce();
});

test('reports a committed change when shutdown interrupts apply', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  const applying = Promise.withResolvers<undefined>();
  const applied = Promise.withResolvers<never>();
  manager.applyTunnel.mockImplementationOnce(() => {
    applying.resolve(undefined);
    return applied.promise;
  });
  const result = expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { name: 'Saved' }),
      'peer',
      admin
    )
  ).rejects.toMatchObject({
    status: 503,
    data: { committed: true },
  });
  await applying.promise;
  const stopped = lifecycle.stop();
  applied.reject(new Error('manager closed'));
  await Promise.all([result, stopped]);
  expect((await store.clients.get(1))?.name).toBe('Saved');
});

test('rolls back a revocation when shutdown starts inside its transaction', async () => {
  const { store } = await vpnFixture();
  await lifecycle.start();
  const mutated = Promise.withResolvers<undefined>();
  const finish = Promise.withResolvers<undefined>();
  const revocation = lifecycle.commitClientAccess(
    admin,
    async (tx) => {
      const result = await tx.clients.setEnabled([1], false);
      mutated.resolve(undefined);
      await finish.promise;
      return { result, peers: [{ id: 1, publicKey: testKey(31) }] };
    },
    'revoke'
  );
  await mutated.promise;
  const stopped = lifecycle.stop();
  finish.resolve(undefined);
  await expect(revocation).rejects.toThrow('shutting down');
  await stopped;
  expect((await store.clients.get(1))?.enabled).toBe(true);
});

test.each(['stage', 'restart'])(
  'rolls back the %s address write if shutdown begins before commit',
  async (operation) => {
    const { store, manager } = await vpnFixture();
    const previous = await store.interfaces.get();
    const cidrs = { ipv4Cidr: '10.9.0.1/24', ipv6Cidr: previous.ipv6Cidr };
    if (operation === 'restart') {
      await store.interfaces.update(cidrs);
    }
    let stopped: Promise<void> | undefined;
    const transaction = store.transaction;
    store.transaction = (run) =>
      transaction((tx) => {
        if (operation === 'stage') {
          const update = tx.interfaces.update.bind(tx.interfaces);
          tx.interfaces.update = async (...args) => {
            const result = await update(...args);
            stopped = lifecycle.stop();
            return result;
          };
        } else {
          const update = tx.clients.update.bind(tx.clients);
          tx.clients.update = async (...args) => {
            const result = await update(...args);
            stopped = lifecycle.stop();
            return result;
          };
        }
        return run(tx);
      });
    const request =
      operation === 'stage' ? lifecycle.stageCidrs(cidrs) : lifecycle.restart();
    await expect(request).rejects.toThrow('shutting down');
    await stopped;
    if (operation === 'stage') {
      expect((await store.interfaces.get()).ipv4Cidr).toBe(previous.ipv4Cidr);
    }
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.2');
    expect(manager.startTunnel).toHaveBeenCalledTimes(
      operation === 'stage' ? 0 : 1
    );
  }
);

test('rolls back a client edit when shutdown starts during its reply check', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await lifecycle.start();
  const checking = Promise.withResolvers<undefined>();
  const finish = Promise.withResolvers<true>();
  manager.check.mockImplementationOnce(() => {
    checking.resolve(undefined);
    return finish.promise;
  });
  const result = expect(
    lifecycle.commitClient(admin, (tx) =>
      tx.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] })
    )
  ).rejects.toThrow('shutting down');
  await checking.promise;
  const stopped = lifecycle.stop();
  finish.resolve(true);
  await Promise.all([result, stopped]);
  expect((await store.clients.get(1))?.serverAllowedIps).toEqual([]);
});

test('an exhausted saved pool waits for repair before another startup', async () => {
  const { store, manager } = await vpnFixture();
  vi.spyOn(console, 'error').mockImplementation(() => {});
  await store.clients.insert({
    ...(await store.clients.get(1))!,
    id: 2,
    name: 'Second peer',
    publicKey: testKey(32),
    ipv4Address: '10.8.0.3',
    ipv6Address: 'fd00::3',
  });
  await store.interfaces.update({ ipv4Cidr: '10.8.0.0/30' });
  await lifecycle.start();
  expect(lifecycle.isRepairingSavedSettings()).toBe(true);
  await lifecycle.maintain();
  expect(manager.recover).toHaveBeenCalledOnce();
  await store.interfaces.update({ ipv4Cidr: '10.8.0.0/24' });
  await lifecycle.restart();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
});

test.each(['retained', 'restored', 'recovery', 'activation'] as const)(
  'publishes addresses only after a corrected restart following %s',
  async (outcome) => {
    const dir = await mkdtemp(join(tmpdir(), 'wg-restart-'));
    onTestFinished(() => rm(dir, { recursive: true, force: true }));
    const url = 'file:' + join(dir, 'wg-easy.db');
    const { store, manager } = await vpnFixture(url);
    const observer = createClient({ url });
    onTestFinished(() => observer.close());
    const address = async () =>
      (
        await observer.execute(
          'SELECT ipv4_address FROM clients_table WHERE id=1'
        )
      ).rows[0]!.ipv4_address;
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await lifecycle.start();
    await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24', port: 51901 });
    const failure = Object.assign(new Error('port occupied'), {
      restartOutcome: outcome,
    });
    if (outcome === 'activation') {
      manager.startTunnel.mockRejectedValueOnce(failure);
    } else {
      manager.prepareReplacement.mockRejectedValueOnce(failure);
    }
    await expect(lifecycle.restart()).rejects.toThrow('port occupied');
    expect(await address()).toBe('10.8.0.42');
    const [original, , replacement] = manager.prepareReplacement.mock.lastCall!;
    expect(original.clients[0]!.ipv4Address).toBe('10.8.0.42');
    expect(replacement?.[0]?.ipv4Address).toBe('10.91.0.2');
    expect(original.addressPlan).toMatch(/^[a-f0-9]{64}$/);
    expect(
      lifecycle.interfaceStatus(await store.interfaces.get()).restartRequired
    ).toBe(true);
    manager.prepareReplacement.mockResolvedValueOnce('new-proposal');
    manager.checkStart.mockResolvedValueOnce('new-proposal');
    await lifecycle.restart();
    expect(manager.startTunnel.mock.lastCall![0]).toMatchObject({
      ticket: 'new-proposal',
      addressPlan: original.addressPlan,
    });
    expect(await address()).toBe('10.91.0.2');
    expect(
      lifecycle.interfaceStatus(await store.interfaces.get()).restartRequired
    ).toBe(false);
  }
);

test.each([
  ['retained', false, 'routes'],
  ['restored', false, 'routes'],
  ['retained', true, 'sync'],
  ['restored', true, 'sync'],
  ['recovery', true, 'sync'],
  ['recovery', false, 'start'],
] as const)(
  'chooses the next operation after %s with syncRequired=%s',
  async (restartOutcome, syncRequired, work) => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await lifecycle.start();
    await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24', port: 51901 });
    manager.prepareReplacement.mockRejectedValueOnce(
      Object.assign(new Error('replacement interrupted'), {
        restartOutcome,
        syncRequired,
      })
    );
    await expect(lifecycle.restart()).rejects.toThrow(
      'replacement interrupted'
    );
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    await lifecycle.maintain();
    expect(manager.maintainRoutes).toHaveBeenCalledTimes(
      work === 'routes' ? 1 : 0
    );
    expect(manager.applyTunnel).toHaveBeenCalledTimes(work === 'sync' ? 1 : 0);
    expect(manager.prepareReplacement).toHaveBeenCalledTimes(
      work === 'start' ? 2 : 1
    );
    expect(manager.startTunnel).toHaveBeenCalledTimes(work === 'start' ? 2 : 1);
    const address = work === 'start' ? '10.91.0.2' : '10.8.0.42';
    expect((await store.clients.get(1))?.ipv4Address).toBe(address);
    if (work !== 'start') {
      await lifecycle.restart();
      expect((await store.clients.get(1))?.ipv4Address).toBe('10.91.0.2');
    }
  }
);

test('a second rejected restart preserves a pending live sync', async () => {
  const { store, manager } = await vpnFixture();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await lifecycle.start();
  await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24' });
  for (const syncRequired of [true, false]) {
    manager.prepareReplacement.mockRejectedValueOnce(
      Object.assign(new Error('restart rejected'), {
        restartOutcome: 'retained',
        syncRequired,
      })
    );
    await expect(lifecycle.restart()).rejects.toThrow('restart rejected');
  }
  await lifecycle.maintain();
  expect(manager.applyTunnel).toHaveBeenCalledOnce();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
  await lifecycle.restart();
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.91.0.2');
});

test('a staged gateway permits revocation without scheduling a restart', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  manager.applyTunnel.mockResolvedValueOnce({
    restartReason: 'gateway pending',
  });
  await lifecycle.commitClient(admin, (tx) =>
    tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
  );
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: true,
      restartReason: 'gateway pending',
      syncReason: undefined,
    }
  );
  await lifecycle.maintain();
  expect(manager.applyTunnel).toHaveBeenCalledOnce();
  await lifecycle.commitClient(admin, (tx) =>
    tx.clients.update(1, { enabled: false })
  );
  expect(manager.applyTunnel.mock.lastCall![0].clients).toEqual([]);
  expect(manager.prepareReplacement).not.toHaveBeenCalled();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).restartRequired
  ).toBe(false);
});

test('a live retry keeps the failed restart reason until the staged port is withdrawn', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  const { port } = await store.interfaces.get();
  await store.interfaces.update({ port: port + 1 });
  manager.prepareReplacement.mockRejectedValueOnce(
    Object.assign(new Error('occupied port'), { syncRequired: true })
  );
  await expect(lifecycle.restart()).rejects.toThrow('occupied port');
  await lifecycle.maintain();
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    { restartReason: 'occupied port', syncReason: undefined }
  );
  await store.interfaces.update({ port });
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
  ).toBeUndefined();
});

test('a second preflight rejection keeps a manual restart pending', async () => {
  const { manager } = await vpnFixture();
  await lifecycle.start();
  manager.prepareReplacement.mockRejectedValueOnce(
    Object.assign(new Error('listen port is occupied'), {
      restartOutcome: 'retained',
    })
  );
  await expect(lifecycle.restart()).rejects.toThrow('listen port is occupied');
  await lifecycle.maintain();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
  expect(manager.maintainRoutes).toHaveBeenCalledOnce();
});

test('a stalled request rejects pending calls and exits the failed manager', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'wg-manager-'));
  const executable = join(dir, 'manager.mjs');
  await writeFile(
    executable,
    `#!${process.execPath}
import { createInterface } from 'node:readline';
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method } = JSON.parse(line);
  if (method === 'ping') console.log(JSON.stringify({ id, result: 'pong' }));
}
`,
    { mode: 0o700 }
  );
  const manager = ipc.startTunnelManager(executable);
  onTestFinished(async () => {
    vi.useRealTimers();
    await manager.close().catch(() => {});
    await rm(dir, { recursive: true, force: true });
  });
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  await expect(manager.ping()).resolves.toBe('pong');
  vi.runAllTimers();
  await expect(manager.ping()).resolves.toBe('pong');
  const requests = Promise.allSettled([
    manager.recover('wg0'),
    manager.peerStats('wg0'),
  ]);
  vi.runAllTimers();
  for (const result of await requests) {
    expect(result).toMatchObject({
      status: 'rejected',
      reason: new Error('Tunnel manager request timed out (tunnel.recover)'),
    });
  }
  await expect(manager.ping()).rejects.toThrow('timed out');
  expect(await manager.exited).toMatchObject({
    message: 'Tunnel manager request timed out (tunnel.recover)',
  });
});

test('bounds stats and readiness independently while lifecycle commands can still complete', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'wg-manager-'));
  const executable = join(dir, 'manager.mjs');
  await writeFile(
    executable,
    `#!${process.execPath}
import { createInterface } from 'node:readline';
const polls = [];
const probes = [];
let ready = true;
const reply = (id, result) => console.log(JSON.stringify({ id, result }));
const stats = (id) => [{ publicKey: 'key', endpoint: null, latestHandshakeAt: null, transferRx: id, transferTx: 0 }];
let failOnce = true;
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method, params } = JSON.parse(line);
  if (method === 'tunnel.peerStats') {
    if (params.name === 'wg-retry' && failOnce) {
      failOnce = false;
      console.log(JSON.stringify({ id, error: 'Peer dump failed' }));
    } else {
      polls.push(id);
    }
  } else if (method === 'tunnel.ready') {
    if (params.name === 'wg0') {
      reply(id, ready);
      ready = false;
    } else {
      probes.push(id);
    }
  } else if (method === 'tunnel.recover') {
    reply(id, true);
  } else if (method === 'tunnel.check') {
    const first = polls.shift();
    reply(first, stats(first));
    reply(id, true);
  } else {
    reply(id, 'pong');
    for (const id of polls.splice(0)) reply(id, stats(id));
    for (const id of probes.splice(0)) reply(id, true);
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
  const reads = Promise.allSettled(
    Array.from({ length: 16 }, () => manager.peerStats('wg0'))
  );
  const otherReads = Promise.allSettled(
    Array.from({ length: 7 }, (_, i) => manager.peerStats('wg' + (i + 1)))
  );
  await expect(manager.peerStats('wg8')).rejects.toMatchObject({ status: 503 });
  const concurrent = Array.from({ length: 16 }, () => manager.ready('wg0'));
  await expect(Promise.all(concurrent)).resolves.toEqual(Array(16).fill(true));
  await expect(manager.ready('wg0')).resolves.toBe(false);
  const probes = Array.from({ length: 8 }, (_, i) =>
    manager.ready('wg' + (i + 1))
  );
  await expect(manager.ready('wg9')).rejects.toMatchObject({ status: 503 });
  const duplicate = manager.ready('wg1');
  await expect(manager.ping()).resolves.toBe('pong');
  await expect(Promise.all([...probes, duplicate])).resolves.toEqual(
    Array(9).fill(true)
  );
  const results = await reads;
  expect(results[0]).toMatchObject({ status: 'fulfilled' });
  expect(results).toEqual(Array(16).fill(results[0]));
  expect((await otherReads).every((r) => r.status === 'fulfilled')).toBe(true);

  const before = manager.peerStats('wg0');
  await manager.recover('wg0');
  const after = manager.peerStats('wg0');
  await manager.check('wg0', {});
  await before;
  const sameGeneration = manager.peerStats('wg0');
  const verification = manager.peerStats('wg0', 'fresh');
  await manager.ping();
  expect(await after).not.toEqual(await before);
  expect(await sameGeneration).toEqual(await after);
  expect(await verification).not.toEqual(await after);

  const retries = await Promise.allSettled([
    manager.peerStats('wg-retry'),
    manager.peerStats('wg-retry'),
  ]);
  expect(retries).toEqual(
    Array(2).fill({ status: 'rejected', reason: new Error('Peer dump failed') })
  );
  const retried = manager.peerStats('wg-retry');
  await manager.ping();
  await expect(retried).resolves.toHaveLength(1);
});

test.each(['', 'true'])(
  'checks the proposed cold generation before committing a renumber with PreUp %j',
  async (preUp) => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, {
      ipv4Address: '10.8.0.42',
      serverAllowedIps: ['192.0.2.0/24'],
    });
    await store.interfaces.update({
      ipv4Cidr: '10.9.0.0/24',
      firewallEnabled: true,
    });
    await store.hooks.update({ preUp });
    manager.checkStart.mockRejectedValueOnce(new Error('missing driver'));
    await expect(lifecycle.restart()).rejects.toThrow('missing driver');
    expect(manager.checkStart.mock.lastCall).toMatchObject([
      {
        clients: [{ ipv4Address: '10.9.0.2' }],
        hooks: { preUp },
        firewall: { enabled: true },
      },
      ['IPv4'],
    ]);
    expect(manager.check).not.toHaveBeenCalled();
    expect(manager.startTunnel).not.toHaveBeenCalled();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    await lifecycle.restart();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
  }
);

test.each(['cold', 'warm'])(
  'keeps manual addresses through a late %s startup failure and commits the corrected retry',
  async (mode) => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    if (mode === 'warm') {
      await lifecycle.start();
    }
    await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    manager.startTunnel.mockImplementationOnce(async (settings) => {
      expect(settings.clients[0]?.ipv4Address).toBe('10.9.0.2');
      expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
      expect(await lifecycle.tunnelReady()).toBe(false);
      throw new Error('device configuration failed after PreUp');
    });
    await expect(lifecycle.restart()).rejects.toThrow('after PreUp');
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    await lifecycle.restart();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test.each(['managed', 'inherited', 'gone'])(
  'recovers a lost start reply with a %s generation',
  async (generation) => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    manager.startTunnel.mockRejectedValueOnce(new Error('lost reply'));
    await expect(lifecycle.restart()).rejects.toThrow('lost reply');
    const addressPlan = manager.startTunnel.mock.lastCall![0].addressPlan!;
    expect(addressPlan).toMatch(/^[a-f0-9]{64}$/);
    const managed = generation === 'managed';
    if (!managed) {
      await lifecycle.stop();
    }
    if (generation !== 'gone') {
      manager.startedPlan.mockResolvedValueOnce({ addressPlan, managed });
    }
    manager.recover.mockClear();
    manager.recover.mockImplementationOnce(async () => {
      expect((await store.clients.get(1))?.ipv4Address).toBe(
        generation === 'gone' ? '10.8.0.42' : '10.9.0.2'
      );
      return true;
    });
    await lifecycle.restart();
    expect(manager.recover).toHaveBeenCalledTimes(managed ? 0 : 1);
    expect(manager.startTunnel).toHaveBeenCalledTimes(managed ? 1 : 2);
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
    expect(manager.applyTunnel).toHaveBeenCalledTimes(managed ? 1 : 0);
    if (generation === 'inherited') {
      expect(manager.startTunnel.mock.lastCall![0].addressPlan).toBeUndefined();
    } else if (generation === 'gone') {
      expect(manager.startTunnel.mock.lastCall![0].addressPlan).toBe(
        addressPlan
      );
    }
  }
);

test('rejects a stale address plan when an up hook changes the peer snapshot', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
  const start = manager.startTunnel.getMockImplementation()!;
  manager.startTunnel.mockImplementationOnce(async (settings) => {
    await store.clients.update(1, { ipv4Address: '10.8.0.42', enabled: false });
    return start(settings);
  });
  await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
  expect(manager.recover).toHaveBeenCalledTimes(2);
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
  await lifecycle.restart();
  expect(manager.startTunnel.mock.lastCall![0].clients).toEqual([]);
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
});

test('retries a rolled-back address transaction on the serving replacement', async () => {
  const { db, store, manager } = await vpnFixture();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await store.clients.insert({
    ...(await store.clients.get(1))!,
    id: 2,
    publicKey: testKey(32),
    ipv4Address: '10.8.0.43',
    ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
  });
  const addresses = async () =>
    (await store.clients.getTunnelPeers()).map((peer) => peer.ipv4Address);
  await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
  await db.run(sql`CREATE TRIGGER reject_second_address
    BEFORE UPDATE OF ipv4_address ON clients_table WHEN OLD.id = 2
    BEGIN SELECT RAISE(ABORT, 'second address blocked'); END`);
  await expect(lifecycle.restart()).rejects.toThrow();
  expect(await addresses()).toEqual(['10.8.0.42', '10.8.0.43']);
  expect(await lifecycle.tunnelReady()).toBe(false);
  await db.run(sql`DROP TRIGGER reject_second_address`);
  manager.startedPlan.mockResolvedValueOnce({
    addressPlan: manager.startTunnel.mock.lastCall![0].addressPlan!,
    managed: true,
  });
  await lifecycle.maintain();
  expect(await addresses()).toEqual(['10.9.0.2', '10.9.0.3']);
  expect(await lifecycle.tunnelReady()).toBe(true);
  expect(manager.startTunnel).toHaveBeenCalledOnce();
  expect(manager.recover).toHaveBeenCalledOnce();
});

test.each([false, true])(
  'checks for peer edits made by a down hook before warm start (renumber=%j)',
  async (renumber) => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await lifecycle.start();
    if (renumber) {
      await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    }
    manager.startTunnel.mockClear();
    manager.prepareReplacement.mockImplementationOnce(async () => {
      await store.clients.update(1, { enabled: false });
      return 'ticket';
    });
    await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
    expect(manager.startTunnel).not.toHaveBeenCalled();
    expect(await store.clients.get(1)).toMatchObject({
      enabled: false,
      ipv4Address: '10.8.0.42',
    });
    await lifecycle.restart();
    expect(manager.startTunnel.mock.lastCall?.[0].clients).toEqual([]);
    expect((await store.clients.get(1))?.ipv4Address).toBe(
      renumber ? '10.9.0.2' : '10.8.0.42'
    );
  }
);

test('recovers before applying the latest saved subnet and hooks after a manager crash', async () => {
  const { store } = await vpnFixture();
  const serverEndpoint = 'branch.example:51820';
  await store.clients.update(1, { serverEndpoint });
  const dir = await mkdtemp(join(tmpdir(), 'wg-manager-'));
  const executable = join(dir, 'manager.mjs');
  const log = join(dir, 'requests');
  await writeFile(
    executable,
    `#!${process.execPath}
import { appendFileSync } from 'node:fs';
import { createInterface } from 'node:readline';
let plan;
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method, params } = JSON.parse(line);
  if(method==="tunnel.prepare") plan=params.addressPlan;
  appendFileSync(${JSON.stringify(log)}, JSON.stringify({ pid: process.pid, method, params }) + '\\n');
  const link = { name: 'wg0', kind: 'wireguard', index: 1, mtu: 1420, up: true, owned: true };
  const result = method === 'tunnel.startedPlan' ? null : method === 'tunnel.prepare' ? 'ticket' : method === 'tunnel.start' ? { ...link, addressPlan: plan } : true;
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
        'tunnel.startedPlan',
        'tunnel.recover',
        'tunnel.prepare',
        'tunnel.start',
      ]);
      const { addressPlan, ...settings } = next[2].params;
      expect(addressPlan).toMatch(/^[a-f0-9]{64}$/);
      expect(next[3].params).toEqual({
        name: 'wg0',
        kind: 'wireguard',
        ticket: 'ticket',
      });
      expect(settings).toMatchObject({
        replyFamilies: [],
        resolveEndpoints: true,
      });
      expect(settings).toMatchObject({
        kind: 'wireguard',
        device: { listenPort: 51900 },
        firewall: { enabled: true },
        hooks: { postDown: 'new {{ipv4Cidr}} {{port}}' },
        clients: [{ ipv4Address: '10.9.0.2' }],
      });
    },
    { timeout: 5000 }
  );
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
  await lifecycle.restart();
  const replacement = (await requests()).slice(-2);
  expect(replacement.map((r) => r.method)).toEqual([
    'tunnel.prepare',
    'tunnel.start',
  ]);
  expect(replacement[0].params.clients).toMatchObject([{ serverEndpoint }]);
  expect(replacement[1].params).toEqual({
    name: 'wg0',
    kind: 'wireguard',
    ticket: 'ticket',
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

test('a rejected manual restart leaves the serving subnet in place until the next explicit restart', async () => {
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
  await lifecycle.stageCidrs({
    ipv4Cidr: '10.9.0.1/24',
    ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
  });
  manager.prepareReplacement.mockRejectedValueOnce(
    new Error('IPv4 probe unavailable')
  );
  await expect(lifecycle.restart()).rejects.toThrow('IPv4 probe unavailable');
  expect(manager.prepareReplacement.mock.lastCall?.[1]).toEqual(['IPv4']);
  await lifecycle.maintain();
  expect(manager.applyTunnel).not.toHaveBeenCalled();
  await store.clients.update(1, { expiresAt: new Date(0).toISOString() });
  await lifecycle.maintain();
  expect(manager.prepareReplacement).toHaveBeenCalledOnce();
  expect(manager.recover).toHaveBeenCalledOnce();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
  expect(
    manager.applyTunnel.mock.lastCall?.[0].clients.map((peer) => peer.publicKey)
  ).toEqual([testKey(32)]);
  expect((await store.clients.get(2))?.ipv4Address).toBe('10.8.0.3');
  await lifecycle.restart();
  expect(manager.startTunnel).toHaveBeenCalledTimes(2);
  expect(manager.startTunnel.mock.lastCall?.[0]).toMatchObject({
    network: { ipv4Cidr: '10.9.0.1/24' },
    clients: [{ publicKey: testKey(32), ipv4Address: '10.9.0.3' }],
  });
});

test('preflights reply families using replacement addresses while preserving the serving grants', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await store.clients.update(1, { serverAllowedIps: ['10.8.0.2/32'] });
  await lifecycle.start();
  expect(manager.check).not.toHaveBeenCalled();
  await lifecycle.stageCidrs({
    ipv4Cidr: '10.9.0.1/24',
    ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
  });
  manager.prepareReplacement.mockRejectedValueOnce(
    new Error('missing conntrack')
  );
  await expect(lifecycle.restart()).rejects.toThrow('missing conntrack');
  const [serving, families, replacement] =
    manager.prepareReplacement.mock.lastCall!;
  expect(families).toEqual(['IPv4']);
  expect(serving.clients[0]?.ipv4Address).toBe('10.8.0.2');
  expect(replacement?.[0]?.ipv4Address).toBe('10.9.0.2');
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.2');
  expect(manager.recover).toHaveBeenCalledOnce();
  await lifecycle.restart();
  expect(manager.startTunnel.mock.lastCall?.[0].clients).toEqual(replacement);
});

test('maintenance reports and clears roaming route conflicts without reapplying peer settings', async () => {
  const { store, manager } = await vpnFixture();
  await store.clients.update(1, { serverAllowedIps: ['198.51.100.0/24'] });
  await lifecycle.start();
  const saved = await store.interfaces.get();
  const conflict = new Error('conflicting route to peer endpoint 198.51.100.9');
  manager.maintainRoutes.mockRejectedValueOnce(conflict);

  await expect(lifecycle.maintain()).rejects.toThrow(conflict.message);
  expect(lifecycle.interfaceStatus(saved).syncReason).toBe(conflict.message);
  await lifecycle.maintain();
  expect(lifecycle.interfaceStatus(saved).syncReason).toBeUndefined();
  expect(manager.maintainRoutes).toHaveBeenCalledTimes(2);
  expect(manager.maintainRoutes).toHaveBeenCalledWith(saved.name);
  expect(manager.applyTunnel).not.toHaveBeenCalled();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
});

test('maintenance restores access on the serving network after a failed restart preflight', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await lifecycle.start();
  const network = await store.interfaces.get();
  await lifecycle.stageCidrs({
    ipv4Cidr: '10.9.0.1/24',
    ipv6Cidr: network.ipv6Cidr,
  });
  manager.prepareReplacement.mockRejectedValueOnce(
    Object.assign(new Error('peer access timed out'), { syncRequired: true })
  );
  await expect(lifecycle.restart()).rejects.toThrow('peer access timed out');
  await lifecycle.maintain();
  expect(manager.applyTunnel).toHaveBeenCalledOnce();
  expect(manager.recover).toHaveBeenCalledOnce();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
  expect(lifecycle.runningSettings(await store.interfaces.get()).ipv4Cidr).toBe(
    network.ipv4Cidr
  );
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.2');
  await lifecycle.maintain();
  expect(manager.applyTunnel).toHaveBeenCalledOnce();
});

test('cold start omits reply probes for gateways that expire during recovery', async () => {
  const { store, manager } = await vpnFixture();
  const now = Date.now();
  const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
  await store.interfaces.update({ firewallEnabled: true });
  await store.clients.update(1, {
    expiresAt: new Date(now + 1000).toISOString(),
    serverAllowedIps: ['192.0.2.0/24'],
  });
  manager.recover.mockImplementationOnce(async () => {
    clock.mockReturnValue(now + 2000);
    return true;
  });
  await lifecycle.start();
  expect(manager.startTunnel.mock.lastCall?.[0].clients).toEqual([]);
  expect(manager.check).not.toHaveBeenCalled();
});

test('checks filter tables before committing a partial interface repair', async () => {
  const { store, manager } = await vpnFixture();
  vi.spyOn(console, 'error').mockImplementation(() => {});
  await store.interfaces.update({ mtu: 1280.5, firewallEnabled: false });
  await store.clients.update(1, { serverEndpoint: 'no-port' });
  await lifecycle.start();
  manager.check.mockRejectedValueOnce(new Error('iptables unavailable'));
  await expect(
    interfaces.update(admin, {
      ...(await store.interfaces.get()),
      mtu: 1400,
      firewallEnabled: true,
    })
  ).rejects.toThrow('iptables unavailable');
  expect(manager.check).toHaveBeenCalledWith(
    (await store.interfaces.get()).name,
    expect.objectContaining({ filterTables: true })
  );
  expect(await store.interfaces.get()).toMatchObject({
    mtu: 1280.5,
    firewallEnabled: false,
  });
});

test.each(['peer', 'interface'])(
  'allows repairing %s first when both peer and interface are invalid',
  async (first) => {
    const { store, manager } = await vpnFixture();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await store.interfaces.update({ mtu: 1280.5 });
    await store.clients.update(1, { serverEndpoint: 'no-port' });
    await lifecycle.start();
    const repairInterface = async () =>
      interfaces.update(admin, {
        ...(await store.interfaces.get()),
        mtu: 1400,
      });
    const repairPeer = () =>
      lifecycle.commit(
        (tx) => tx.clients.update(1, { serverEndpoint: null }),
        'peer'
      );
    const peerFirst = first === 'peer';
    await (peerFirst ? repairPeer() : repairInterface());
    expect(
      lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
    ).toContain(peerFirst ? 'mtu' : 'invalid endpoint');
    expect(manager.startTunnel).not.toHaveBeenCalled();
    await (peerFirst ? repairInterface() : repairPeer());
    expect(manager.startTunnel).toHaveBeenCalledOnce();
  }
);

test('removes revoked access before a startup retry can fail preflight', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  manager.prepareReplacement.mockRejectedValueOnce(
    Object.assign(new Error('cleanup pending'), { restartOutcome: 'recovery' })
  );
  await expect(lifecycle.restart()).rejects.toThrow('cleanup pending');
  manager.prepareReplacement.mockImplementationOnce(async () => {
    expect(manager.reconcileAccess.mock.lastCall?.[0].settings.clients).toEqual(
      []
    );
    throw new Error('restart blocked');
  });
  await lifecycle.commitClientAccess(
    admin,
    async (tx) => ({
      result: await tx.clients.setEnabled([1], false),
      peers: [{ id: 1, publicKey: testKey(31) }],
    }),
    'revoke'
  );
  expect(manager.reconcileAccess).toHaveBeenCalledOnce();
  expect(manager.peerStats).not.toHaveBeenCalled();
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
  ).toBe('restart blocked');
});

test('starts with the preflighted peers when an endpoint expires during teardown', async () => {
  const { store, manager } = await vpnFixture();
  const now = Date.now();
  const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
  await store.clients.update(1, {
    serverEndpoint: '192.0.2.1:51820',
    expiresAt: new Date(now + 60000).toISOString(),
  });
  await lifecycle.start();
  manager.prepareReplacement.mockImplementationOnce(async () => {
    clock.mockReturnValue(now + 61000);
    return 'ticket';
  });
  await lifecycle.restart();
  const checked = manager.prepareReplacement.mock.lastCall?.[0].clients;
  expect(checked).toHaveLength(1);
  expect(manager.startTunnel.mock.lastCall?.[0].clients).toEqual(checked);
  await lifecycle.maintain();
  expect(manager.applyTunnel.mock.lastCall?.[0].clients).toEqual([]);
});

test('rolls back invalid settings before any host preflight or apply', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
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

test('rejects a corrupt saved peer before restart and reconciles only IPv4 access on an IPv4-only server', async () => {
  const previous = WG_ENV.DISABLE_IPV6;
  WG_ENV.DISABLE_IPV6 = true;
  onTestFinished(() => {
    WG_ENV.DISABLE_IPV6 = previous;
  });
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
    serverAllowedIps: ['192.0.2.1:443', '192.0.2.0/24', 'fe80::1%eth0'],
  });
  await expect(lifecycle.restart()).rejects.toMatchObject({ status: 422 });
  await lifecycle.commitClientAccess(
    admin,
    async (tx) => ({
      result: await tx.clients.setEnabled([2], false),
      peers: [{ id: 2, publicKey: testKey(32) }],
    }),
    'revoke'
  );
  expect(manager.reconcileAccess.mock.lastCall?.[0]).toMatchObject({
    settings: {
      clients: [
        { id: 1, serverEndpoint: null, serverAllowedIps: ['192.0.2.0/24'] },
      ],
    },
    exportFields: {
      1: {
        endpoint: 'broken',
        invalidSites: ['192.0.2.1:443', 'fe80::1%eth0'],
      },
    },
  });
  expect(manager.prepareReplacement).not.toHaveBeenCalled();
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
  expect(log.mock.calls.map((args) => format(...args)).join(' ')).not.toContain(
    'secret-material'
  );
  await lifecycle.commit((tx) => tx.clients.update(1, { preSharedKey: null }));
  expect(manager.startTunnel).toHaveBeenCalledOnce();
});

test('saves individual peer repairs while the tunnel is down', async () => {
  const { store, manager } = await vpnFixture();
  vi.spyOn(console, 'error').mockImplementation(() => {});
  await store.clients.update(1, { serverEndpoint: 'broken' });
  await store.clients.insert({
    ...(await store.clients.get(1))!,
    id: 2,
    ipv4Address: '10.8.0.3',
    ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    publicKey: testKey(32),
  });
  await lifecycle.start();
  await expect(
    lifecycle.commit(
      (tx) =>
        tx.clients.update(1, { serverEndpoint: null, preSharedKey: 'invalid' }),
      'peer'
    )
  ).rejects.toMatchObject({ status: 422 });
  expect((await store.clients.get(1))?.serverEndpoint).toBe('broken');
  await lifecycle.commit(
    (tx) => tx.clients.update(1, { serverEndpoint: null }),
    'peer'
  );
  expect((await store.clients.get(1))?.serverEndpoint).toBeNull();
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: true,
      restartReason: 'client 2 has an invalid endpoint',
    }
  );
  await lifecycle.maintain();
  expect(manager.startTunnel).not.toHaveBeenCalled();
  await lifecycle.commit(
    (tx) => tx.clients.update(2, { serverEndpoint: null }),
    'peer'
  );
  expect(manager.startTunnel).toHaveBeenCalledOnce();
});

test.each(['disable', 'delete'])(
  'returns a committed %s while another peer prevents startup',
  async (action) => {
    const { store, manager } = await vpnFixture();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await store.clients.update(1, { serverEndpoint: 'broken' });
    await store.clients.insert({
      ...(await store.clients.get(1))!,
      id: 2,
      publicKey: testKey(32),
      ipv4Address: '10.8.0.3',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    });
    await lifecycle.start();
    const count = await lifecycle.commitClientAccess(
      admin,
      async (tx) => {
        if (action === 'delete') {
          await tx.clients.deleteMany([2]);
        } else {
          await tx.clients.setEnabled([2], false);
        }
        return { result: 1, peers: [{ id: 2, publicKey: testKey(32) }] };
      },
      'revoke'
    );
    expect(count).toBe(1);
    const client = await store.clients.get(2);
    if (action === 'delete') {
      expect(client).toBeUndefined();
    } else {
      expect(client?.enabled).toBe(false);
    }
    expect(manager.startTunnel).not.toHaveBeenCalled();
    expect(
      lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
    ).toContain('client 1 has an invalid endpoint');
  }
);

test('a hook hold during a live rebuild waits for an explicit restart', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  manager.applyTunnel.mockRejectedValueOnce(
    Object.assign(new Error('PostDown failed'), {
      status: 503,
      syncRequired: true,
    })
  );
  await expect(
    lifecycle.commit((tx) => tx.clients.update(1, { name: 'new name' }))
  ).rejects.toThrow('PostDown failed');
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: true,
      restartReason: 'PostDown failed',
      syncReason: undefined,
    }
  );
  await lifecycle.maintain();
  expect(manager.applyTunnel).toHaveBeenCalledOnce();
  expect(manager.saveHeldConfig).toHaveBeenCalledOnce();
  await lifecycle.restart();
  expect(manager.recover.mock.lastCall).toEqual(['wg0', true]);
  expect(manager.startTunnel).toHaveBeenCalledTimes(2);
});
