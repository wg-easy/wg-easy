import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { format } from 'node:util';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { expect, onTestFinished, test, vi } from 'vitest';

import { testKey } from '../helpers/wireguardKeys';
import {
  accessAfterTeardown,
  outcome,
  pendingSync,
  recovered,
} from '../helpers/tunnelManager';
import { vpnFixture } from '../helpers/vpn';

import * as lifecycle from '#server/features/vpn/lifecycle';
import * as interfaces from '#server/features/vpn/interface';
import * as ipc from '#server/features/vpn/tunnelManager';
import { WG_ENV } from '#server/utils/config';
import { roles } from '#shared/utils/permissions';

const admin = { id: 1, role: roles.ADMIN };

async function fileBackedVpn() {
  const dir = await mkdtemp(join(tmpdir(), 'wg-restart-'));
  onTestFinished(() => rm(dir, { recursive: true, force: true }));
  const url = 'file:' + join(dir, 'wg-easy.db');
  const fixture = await vpnFixture(url);
  const observer = createClient({ url });
  onTestFinished(() => observer.close());
  const addresses = async () =>
    (
      await observer.execute(
        'SELECT ipv4_address FROM clients_table ORDER BY id'
      )
    ).rows.map((row) => row.ipv4_address);
  return { ...fixture, observer, addresses };
}

test('shutdown interrupts a startup hook and drains queued work without reconnecting', async () => {
  const { store, manager, addresses } = await fileBackedVpn();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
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
  const queuedMutation = vi.fn();
  const rejectedWrite = expect(
    lifecycle.commit(async (tx) => {
      queuedMutation();
      await tx.clients.update(1, { ipv4Address: '10.8.0.7' });
    }, 'peer')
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
  expect(await addresses()).toEqual(['10.8.0.42']);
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
    const { store, manager, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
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
    expect(await addresses()).toEqual(['10.8.0.42']);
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

test.each(['preDown', 'postDown'])(
  'uses current grants before returning a restart blocked by %s',
  async (phase) => {
    const { store, manager, observer, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await lifecycle.start();
    await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24', port: 51901 });
    const restore = phase === 'postDown';
    manager.prepareReplacement.mockImplementationOnce(async () => {
      await observer.execute('UPDATE clients_table SET enabled = 0 WHERE id=1');
      throw Object.assign(new Error('port occupied'), {
        outcome: {
          ...outcome({
            generation: restore ? 'absent' : 'retained',
            ready: false,
            next: restore ? 'rebuild' : 'routes',
          }),
          restorePending: restore,
        },
      });
    });
    await expect(lifecycle.restart()).rejects.toThrow('port occupied');
    const grants = restore
      ? manager.recoverServing.mock.lastCall?.[0]
      : manager.reconcileAccess.mock.lastCall?.[0].settings;
    expect(grants?.clients).toEqual([]);
    expect(grants).not.toHaveProperty('addressPlan');
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(
      lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
    ).toBe('port occupied');
    await lifecycle.restart();
    expect(manager.startTunnel.mock.lastCall![0].clients).toEqual([]);
    expect(await addresses()).toEqual(['10.91.0.2']);
  }
);

test.each(['retained', 'restored', 'absent', 'activation'] as const)(
  'publishes addresses only after a corrected restart following %s',
  async (generation) => {
    const { store, manager, observer } = await fileBackedVpn();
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
      outcome: outcome({
        operation: generation === 'activation' ? 'activate' : 'prepare',
        generation: generation === 'activation' ? 'unknown' : generation,
        ready: generation === 'restored',
        next:
          generation === 'activation' || generation === 'absent'
            ? 'recover'
            : 'routes',
      }),
    });
    if (generation === 'activation') {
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
  ['absent', true, 'sync'],
  ['absent', false, 'recover'],
  ['unknown', true, 'recover'],
] as const)(
  'dispatches the Go decision after %s with live work pending=%s',
  async (generation, syncPending, work) => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await lifecycle.start();
    await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24', port: 51901 });
    manager.prepareReplacement.mockRejectedValueOnce(
      Object.assign(new Error('replacement interrupted'), {
        status: 503,
        outcome: outcome({ generation, syncPending, next: work }),
      })
    );
    await expect(lifecycle.restart()).rejects.toThrow(
      'replacement interrupted'
    );
    if (work === 'recover') {
      manager.reconcileAccess.mockResolvedValueOnce(
        accessAfterTeardown(work, syncPending)
      );
    }
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    await lifecycle.maintain();
    expect(manager.maintainRoutes).toHaveBeenCalledTimes(
      work === 'routes' ? 1 : 0
    );
    expect(manager.applyTunnel).toHaveBeenCalledTimes(work === 'sync' ? 1 : 0);
    expect(manager.prepareReplacement).toHaveBeenCalledTimes(
      work === 'recover' ? 2 : 1
    );
    expect(manager.startTunnel).toHaveBeenCalledTimes(
      work === 'recover' ? 2 : 1
    );
    const address = work === 'recover' ? '10.91.0.2' : '10.8.0.42';
    expect((await store.clients.get(1))?.ipv4Address).toBe(address);
    if (work !== 'recover') {
      await lifecycle.restart();
      expect((await store.clients.get(1))?.ipv4Address).toBe('10.91.0.2');
    }
  }
);

test.each(['maintenance', 'revocation'])(
  'keeps staged addresses when %s verifies the original generation again',
  async (operation) => {
    const { store, manager, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await lifecycle.start();
    await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24', port: 51901 });
    manager.applyTunnel.mockRejectedValueOnce(
      Object.assign(new Error('device observation interrupted'), {
        outcome: outcome({
          operation: 'apply',
          generation: 'unknown',
          ready: false,
          accessConfirmed: false,
          syncPending: true,
          next: 'recover',
        }),
      })
    );
    await expect(
      lifecycle.commitClient(admin, (tx) =>
        tx.clients.update(1, { name: 'Updated' })
      )
    ).rejects.toThrow('device observation interrupted');
    manager.reconcileAccess.mockResolvedValueOnce({
      result: true,
      outcome: outcome({
        operation: 'access',
        syncPending: true,
        next: 'sync',
      }),
    });
    if (operation === 'revocation') {
      await store.clients.update(1, { expiresAt: '2000-01-01' });
    }
    await lifecycle.maintain();
    expect(await addresses()).toEqual(['10.8.0.42']);
    await lifecycle.maintain();
    expect(manager.prepareReplacement).not.toHaveBeenCalled();
    expect(manager.applyTunnel).toHaveBeenCalledTimes(2);
    if (operation === 'revocation') {
      expect(manager.applyTunnel.mock.lastCall?.[0].clients).toEqual([]);
    }
    expect(await addresses()).toEqual(['10.8.0.42']);
    await lifecycle.restart();
    expect(await addresses()).toEqual(['10.91.0.2']);
  }
);

test.each(['recover', 'rebuild'] as const)(
  'a live save cannot start a staged replacement while waiting for %s',
  async (next) => {
    const { store, manager } = await vpnFixture();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await lifecycle.start();
    await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24', port: 51901 });
    manager.prepareReplacement.mockRejectedValueOnce(
      Object.assign(new Error('cleanup pending'), {
        outcome: outcome({ generation: 'absent', ready: false, next }),
      })
    );
    await expect(lifecycle.restart()).rejects.toThrow('cleanup pending');
    manager.reconcileAccess.mockResolvedValue(accessAfterTeardown(next));
    await lifecycle.commitClient(admin, (tx) =>
      tx.clients.update(1, { name: 'Updated while stopped' })
    );
    expect(manager.prepareReplacement).toHaveBeenCalledOnce();
    expect(manager.startTunnel).toHaveBeenCalledOnce();
    expect(manager.recoverServing).not.toHaveBeenCalled();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    expect(
      lifecycle.interfaceStatus(await store.interfaces.get()).restartRequired
    ).toBe(true);
    await lifecycle.maintain();
    expect(manager.recoverServing).toHaveBeenCalledTimes(
      next === 'rebuild' ? 1 : 0
    );
    expect((await store.clients.get(1))?.ipv4Address).toBe(
      next === 'rebuild' ? '10.8.0.42' : '10.91.0.2'
    );
  }
);

test('maintenance recovers the serving network with current grants before retrying live settings', async () => {
  const { store, manager } = await vpnFixture();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await lifecycle.start();
  const original = await store.interfaces.get();
  await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24', port: 51901 });
  const stopped = outcome({
    operation: 'apply',
    generation: 'absent',
    ready: false,
    syncPending: true,
    next: 'rebuild',
  });
  manager.applyTunnel.mockRejectedValueOnce(
    Object.assign(new Error('failed live update'), { outcome: stopped })
  );
  await expect(
    lifecycle.commit((tx) => tx.clients.update(1, { name: 'Updated' }))
  ).rejects.toThrow('failed live update');
  expect(await lifecycle.tunnelReady()).toBe(false);
  await store.clients.update(1, { enabled: false });
  manager.recoverServing.mockResolvedValueOnce({
    outcome: outcome({
      operation: 'rebuild',
      generation: 'restored',
      next: 'sync',
      syncPending: true,
    }),
  });
  await lifecycle.maintain();
  const [settings] = manager.recoverServing.mock.lastCall!;
  expect(settings.clients).toEqual([]);
  expect(settings).not.toHaveProperty('addressPlan');
  expect(lifecycle.runningSettings(await store.interfaces.get())).toMatchObject(
    {
      ipv4Cidr: original.ipv4Cidr,
      port: original.port,
    }
  );
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: true,
      syncReason: 'failed live update',
    }
  );
  await lifecycle.maintain();
  expect(manager.applyTunnel).toHaveBeenCalledTimes(2);
  expect(manager.prepareReplacement).not.toHaveBeenCalled();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: true,
      syncReason: undefined,
    }
  );
});

test('a second rejected restart preserves a pending live sync', async () => {
  const { store, manager } = await vpnFixture();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await lifecycle.start();
  await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24' });
  for (const message of ['access pending', 'proposed port in use']) {
    manager.prepareReplacement.mockRejectedValueOnce(
      Object.assign(new Error(message), {
        outcome: outcome({ syncPending: true, next: 'sync' }),
      })
    );
    await expect(lifecycle.restart()).rejects.toThrow(message);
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
    outcome: outcome({ operation: 'apply' }),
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

test('withdrawing a staged gateway clears its notice while an unrelated live edit still needs a retry', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  manager.applyTunnel.mockResolvedValueOnce({
    restartReason: 'gateway pending',
    outcome: outcome({ operation: 'apply' }),
  });
  const setSites = (serverAllowedIps: string[]) =>
    lifecycle.commitClient(admin, (tx) =>
      tx.clients.update(1, { serverAllowedIps })
    );
  await setSites(['0.0.0.0/0']);
  const failure = Object.assign(new Error('site occupied'), {
    outcome: outcome({
      operation: 'apply',
      restartRequired: false,
      syncPending: true,
      next: 'sync',
    }),
  });
  manager.applyTunnel.mockRejectedValueOnce(failure);
  await expect(setSites(['192.0.2.0/24'])).rejects.toThrow('site occupied');
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: false,
      restartReason: undefined,
      syncReason: 'site occupied',
    }
  );
  await lifecycle.maintain();
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).syncReason
  ).toBeUndefined();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
});

test('a live retry keeps the failed restart reason until the staged port is withdrawn', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  const { port } = await store.interfaces.get();
  await store.interfaces.update({ port: port + 1 });
  manager.prepareReplacement.mockRejectedValueOnce(
    Object.assign(new Error('occupied port'), {
      outcome: outcome({ syncPending: true, next: 'sync' }),
    })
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
      outcome: outcome(),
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
    console.log(JSON.stringify({id, ...${JSON.stringify(recovered)}}));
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
  await manager.ping();
  expect(await after).not.toEqual(await before);
  expect(await sameGeneration).toEqual(await after);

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
    manager.checkStart.mockRejectedValueOnce(
      Object.assign(new Error('missing driver'), {
        outcome: outcome({
          generation: 'absent',
          ready: false,
          accessConfirmed: false,
          next: 'recover',
        }),
      })
    );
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
  'maintenance retries a transient %s startup failure without a saved edit',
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
      throw Object.assign(
        new Error('device configuration failed after PreUp'),
        {
          outcome: outcome({
            operation: 'activate',
            generation: 'absent',
            ready: false,
            accessConfirmed: false,
            next: 'recover',
          }),
        }
      );
    });
    await expect(lifecycle.restart()).rejects.toThrow('after PreUp');
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    expect(await lifecycle.tunnelReady()).toBe(false);
    await lifecycle.maintain();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test.each([
  { operation: 'apply', generation: 'retained' },
  { operation: 'access', generation: 'retained' },
  { operation: 'prepare', generation: 'restored' },
  { operation: 'activate', generation: 'unknown', ready: false },
  { operation: 'activate', generation: 'started', accessConfirmed: false },
] as const)(
  'withholds publication for a matching plan from $operation/$generation',
  async (result) => {
    const { store, manager, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    const start = manager.startTunnel.getMockImplementation()!;
    manager.startTunnel.mockImplementationOnce(async (settings) => ({
      ...(await start(settings)),
      outcome: outcome(result),
    }));
    await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await lifecycle.tunnelReady()).toBe(false);
    await lifecycle.maintain();
    expect(await addresses()).toEqual(['10.9.0.2']);
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test.each([false, true])(
  'rejects an unverified start without renumbering (warm=%s)',
  async (warm) => {
    const { store, manager, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    if (warm) {
      await lifecycle.start();
    }
    const start = manager.startTunnel.getMockImplementation()!;
    manager.startTunnel.mockImplementationOnce(async (settings) => {
      const link = await start(settings);
      return { ...link, outcome: { ...link.outcome, ready: false } };
    });
    await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await lifecycle.tunnelReady()).toBe(false);
    await lifecycle.maintain();
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test('publishes a verified allocation while route reconciliation remains pending', async () => {
  const { store, manager, addresses } = await fileBackedVpn();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
  const start = manager.startTunnel.getMockImplementation()!;
  manager.startTunnel.mockImplementationOnce(async (settings) => {
    const link = await start(settings);
    return {
      ...link,
      outcome: { ...link.outcome, next: 'sync', syncPending: true },
      pendingRoutes: 'route pending',
    };
  });
  await expect(lifecycle.restart()).rejects.toThrow('route pending');
  expect(await addresses()).toEqual(['10.9.0.2']);
  expect(await lifecycle.tunnelReady()).toBe(true);
  await lifecycle.maintain();
  expect(manager.applyTunnel.mock.lastCall![0].clients[0]!.ipv4Address).toBe(
    '10.9.0.2'
  );
  expect(manager.startTunnel).toHaveBeenCalledOnce();
});

test.each(['managed', 'inherited', 'gone'])(
  'recovers a lost start reply with a %s generation',
  async (generation) => {
    const { store, manager, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    manager.startTunnel.mockRejectedValueOnce(new Error('lost reply'));
    await expect(lifecycle.restart()).rejects.toThrow('lost reply');
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await lifecycle.tunnelReady()).toBe(false);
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
      expect(await addresses()).toEqual([
        generation === 'gone' ? '10.8.0.42' : '10.9.0.2',
      ]);
      return recovered;
    });
    await lifecycle.restart();
    expect(manager.recover).toHaveBeenCalledTimes(managed ? 0 : 1);
    expect(manager.startTunnel).toHaveBeenCalledTimes(managed ? 1 : 2);
    expect(await addresses()).toEqual(['10.9.0.2']);
    expect(await lifecycle.tunnelReady()).toBe(true);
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

test.each([true, false])(
  'withdraws stale access after an up hook changes the peer snapshot (renumber=%s)',
  async (renumber) => {
    const { store, observer, addresses, manager } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await lifecycle.start();
    if (renumber) {
      await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    }
    const start = manager.startTunnel.getMockImplementation()!;
    manager.startTunnel.mockImplementationOnce(async (settings) => {
      await observer.execute('UPDATE clients_table SET enabled = 0 WHERE id=1');
      return start(settings);
    });
    manager.recover.mockClear();
    await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
    expect(manager.reconcileAccess.mock.lastCall![0].settings.clients).toEqual(
      []
    );
    expect(manager.reconcileAccess).toHaveBeenCalledBefore(manager.recover);
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await lifecycle.tunnelReady()).toBe(false);
    await lifecycle.restart();
    expect(manager.startTunnel.mock.lastCall![0].clients).toEqual([]);
    expect(await addresses()).toEqual([renumber ? '10.9.0.2' : '10.8.0.42']);
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test.each(["ABORT, 'second address blocked'", 'IGNORE'])(
  'retries a rolled-back address transaction on the serving replacement after RAISE(%s)',
  async (fault) => {
    const { observer, store, manager, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    await store.clients.insert({
      ...(await store.clients.get(1))!,
      id: 2,
      publicKey: testKey(32),
      ipv4Address: '10.8.0.43',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    });
    await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    await observer.execute(`CREATE TRIGGER reject_second_address
    BEFORE UPDATE OF ipv4_address ON clients_table WHEN OLD.id = 2 AND
      (SELECT ipv4_address FROM clients_table WHERE id=1) = '10.9.0.2'
    BEGIN SELECT RAISE(${fault}); END`);
    await expect(lifecycle.restart()).rejects.toThrow();
    expect(await addresses()).toEqual(['10.8.0.42', '10.8.0.43']);
    expect(await lifecycle.tunnelReady()).toBe(false);
    await observer.execute('DROP TRIGGER reject_second_address');
    manager.startedPlan.mockResolvedValueOnce({
      addressPlan: manager.startTunnel.mock.lastCall![0].addressPlan!,
      managed: true,
    });
    await lifecycle.maintain();
    expect(await addresses()).toEqual(['10.9.0.2', '10.9.0.3']);
    expect(await lifecycle.tunnelReady()).toBe(true);
    expect(manager.startTunnel).toHaveBeenCalledOnce();
    expect(manager.recover).toHaveBeenCalledOnce();
    await observer.execute(`CREATE TRIGGER reject_replay
    BEFORE UPDATE OF ipv4_address ON clients_table
    BEGIN SELECT RAISE(ABORT, 'address already published'); END`);
    await lifecycle.stop();
    await lifecycle.restart();
    expect(await addresses()).toEqual(['10.9.0.2', '10.9.0.3']);
    expect(manager.startTunnel.mock.lastCall![0].addressPlan).toBeUndefined();
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test.each([
  { warm: true, renumber: false },
  { warm: true, renumber: true },
  { warm: false, renumber: true },
])(
  'checks for peer edits before activation (warm=$warm, renumber=$renumber)',
  async ({ warm, renumber }) => {
    const { store, manager, observer } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    if (warm) {
      await lifecycle.start();
    }
    if (renumber) {
      await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    }
    manager.startTunnel.mockClear();
    const prepare = warm ? manager.prepareReplacement : manager.checkStart;
    prepare.mockImplementationOnce(async () => {
      await observer.execute('UPDATE clients_table SET enabled = 0 WHERE id=1');
      return 'ticket';
    });
    await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
    expect(manager.startTunnel).not.toHaveBeenCalled();
    expect(await lifecycle.tunnelReady()).toBe(false);
    expect(await store.clients.get(1)).toMatchObject({
      enabled: false,
      ipv4Address: '10.8.0.42',
    });
    await lifecycle.maintain();
    expect(await lifecycle.tunnelReady()).toBe(true);
    expect(manager.startTunnel.mock.lastCall?.[0].clients).toEqual([]);
    expect((await store.clients.get(1))?.ipv4Address).toBe(
      renumber ? '10.9.0.2' : '10.8.0.42'
    );
  }
);

test('reads the maintenance decision from both successful and rejected manager replies', async () => {
  const { store } = await vpnFixture();
  const dir = await mkdtemp(join(tmpdir(), 'wg-outcome-'));
  const executable = join(dir, 'manager.mjs');
  const pending = outcome({
    operation: 'start',
    generation: 'started',
    next: 'sync',
    syncPending: true,
    restartRequired: false,
  });
  const retained = outcome({
    restartCause: 'routing',
    syncPending: true,
    next: 'sync',
  });
  const applied = outcome({ operation: 'apply', restartRequired: false });
  await writeFile(
    executable,
    `#!${process.execPath}
import { createInterface } from 'node:readline';
let applies = 0;
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method } = JSON.parse(line);
  const reply = (fields) => console.log(JSON.stringify({ id, ...fields }));
  switch (method) {
    case 'tunnel.startedPlan': reply({ result: null }); break;
    case 'tunnel.recover': reply(${JSON.stringify(recovered)}); break;
    case 'tunnel.start':
      reply({ result: {name: 'wg0', kind: 'wireguard', index: 1, mtu: 1420, up: true, owned: true, pendingRoutes: 'route pending'}, outcome: ${JSON.stringify(pending)} });
      break;
    case 'tunnel.apply':
      applies++;
      reply({ result: true, outcome: ${JSON.stringify(applied)} });
      break;
    case 'tunnel.prepare':
      reply({ error: 'unrelated diagnostic', status: 503, outcome: ${JSON.stringify(retained)} });
      break;
    case 'tunnel.ready': reply({ result: applies === 2 }); break;
    default: reply({ error: 'unexpected request: ' + method });
  }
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
  await expect(lifecycle.restart()).rejects.toThrow('route pending');
  await lifecycle.maintain();
  await expect(lifecycle.restart()).rejects.toThrow('unrelated diagnostic');
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      routingRestartReason: 'unrelated diagnostic',
      restartReason: 'unrelated diagnostic',
      syncReason: undefined,
    }
  );
  await lifecycle.maintain();
  expect(await lifecycle.tunnelReady()).toBe(true);
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).syncReason
  ).toBeUndefined();
});

test.each([
  { result: true, outcome: outcome({ operation: 'apply' }) },
  { error: 'inspect hooks', status: 503 },
])(
  'treats a recovery reply without the matching outcome as a lost reply',
  async (reply) => {
    const dir = await mkdtemp(join(tmpdir(), 'wg-invalid-outcome-'));
    const executable = join(dir, 'manager.mjs');
    await writeFile(
      executable,
      `#!${process.execPath}
import { createInterface } from 'node:readline';
for await (const line of createInterface({ input: process.stdin })) {
  const { id } = JSON.parse(line);
  console.log(JSON.stringify({ id, ...${JSON.stringify(reply)} }));
}
`,
      { mode: 0o700 }
    );
    const manager = ipc.startTunnelManager(executable);
    onTestFinished(async () => {
      await manager.close().catch(() => {});
      await rm(dir, { recursive: true, force: true });
    });
    await expect(manager.recover('wg0')).rejects.toThrow(
      'Invalid tunnel manager reply'
    );
    expect(await manager.exited).toMatchObject({
      message: 'Invalid tunnel manager reply',
    });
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
  const outcomes = {
    'tunnel.start': { ...${JSON.stringify(outcome({ generation: 'started', restartRequired: false }))}, operation: params.ticket ? 'activate' : 'start' },
    'tunnel.prepare': ${JSON.stringify(outcome({ generation: 'absent', ready: false, next: 'recover' }))},
    'tunnel.apply': ${JSON.stringify(outcome({ operation: 'apply', restartRequired: false }))},
    'tunnel.recover': ${JSON.stringify(recovered.outcome)},
  };
  const outcome = outcomes[method];
  console.log(JSON.stringify({ id, result, outcome }));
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
    Object.assign(new Error('IPv4 probe unavailable'), { outcome: outcome() })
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
    Object.assign(new Error('missing conntrack'), { outcome: outcome() })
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
    Object.assign(new Error('peer access timed out'), {
      outcome: outcome({ syncPending: true, next: 'sync' }),
    })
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

test('ordinary cold startup uses the saved settings repaired during recovery', async () => {
  const { store, manager, observer } = await fileBackedVpn();
  await store.interfaces.update({ mtu: 1400.5 });
  manager.recover.mockImplementationOnce(async () => {
    await observer.execute('UPDATE interfaces_table SET mtu = 1400');
    return recovered;
  });
  await lifecycle.start();
  expect(await lifecycle.tunnelReady()).toBe(true);
  expect(manager.startTunnel.mock.lastCall?.[0]).toMatchObject({
    mtu: 1400,
    ticket: undefined,
    addressPlan: undefined,
  });
  expect(manager.checkStart).not.toHaveBeenCalled();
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
    return recovered;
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
    Object.assign(new Error('cleanup pending'), {
      outcome: outcome({ generation: 'unknown', next: 'recover' }),
    })
  );
  await expect(lifecycle.restart()).rejects.toThrow('cleanup pending');
  manager.reconcileAccess.mockResolvedValue(accessAfterTeardown('recover'));
  manager.prepareReplacement.mockImplementationOnce(async () => {
    expect(manager.reconcileAccess.mock.lastCall?.[0].settings.clients).toEqual(
      []
    );
    throw Object.assign(new Error('restart blocked'), {
      outcome: outcome({ generation: 'absent', ready: false, next: 'recover' }),
    });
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
  expect(manager.prepareReplacement).toHaveBeenCalledOnce();
  await expect(lifecycle.maintain()).rejects.toThrow('restart blocked');
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
  ).toBe('restart blocked');
});

test('shutdown rolls back expiry before live reconciliation', async () => {
  const { store, manager, observer } = await fileBackedVpn();
  await lifecycle.start();
  await store.clients.update(1, { expiresAt: '2000-01-01' });
  let stopped: Promise<void> | undefined;
  const transaction = store.transaction;
  store.transaction = (run) =>
    transaction((tx) => {
      const setEnabled = tx.clients.setEnabled.bind(tx.clients);
      tx.clients.setEnabled = async (...args) => {
        const result = await setEnabled(...args);
        stopped = lifecycle.stop();
        return result;
      };
      return run(tx);
    });
  await expect(lifecycle.maintain()).rejects.toThrow('shutting down');
  await stopped;
  const saved = await observer.execute(
    'SELECT enabled FROM clients_table WHERE id=1'
  );
  expect(saved.rows[0]?.enabled).toBe(1);
  expect(manager.applyTunnel).not.toHaveBeenCalled();
});

test('confirms expiry independently of a failed rotation, rejected restart and pending route', async () => {
  const { store, manager, observer } = await fileBackedVpn();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await lifecycle.start();
  manager.applyTunnel.mockRejectedValueOnce(
    pendingSync(false, 'rotation interrupted')
  );
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { publicKey: testKey(32) }),
      'peer'
    )
  ).rejects.toThrow('rotation interrupted');
  await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24' });
  manager.prepareReplacement.mockRejectedValueOnce(
    Object.assign(new Error('port occupied'), {
      outcome: outcome({
        syncPending: true,
        next: 'sync',
        accessConfirmed: false,
      }),
    })
  );
  await expect(lifecycle.restart()).rejects.toThrow('port occupied');
  await store.clients.update(1, { expiresAt: '2000-01-01' });
  manager.applyTunnel.mockRejectedValueOnce(
    Object.assign(new Error('route pending'), {
      outcome: outcome({
        operation: 'apply',
        syncPending: true,
        next: 'sync',
        accessConfirmed: true,
      }),
    })
  );
  await lifecycle.maintain();
  const saved = await observer.execute(
    'SELECT enabled, ipv4_address FROM clients_table WHERE id=1'
  );
  expect(saved.rows[0]).toMatchObject({
    enabled: 0,
    ipv4_address: '10.8.0.42',
  });
  expect(manager.applyTunnel.mock.lastCall?.[0]).toMatchObject({
    clients: [],
    revokedKeys: [testKey(32), testKey(31)],
  });
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).syncReason
  ).toBe('route pending');
  await lifecycle.maintain();
  expect(manager.applyTunnel.mock.lastCall?.[0].clients).toEqual([]);
  await lifecycle.restart();
  expect(manager.startTunnel.mock.lastCall?.[0].clients).toEqual([]);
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
      status: 409,
      outcome: outcome({
        operation: 'apply',
        generation: 'absent',
        ready: false,
        inspectionHold: true,
        syncPending: true,
        next: 'hold',
      }),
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

test('cold routed replies use the prepared hook sequence without a renumber', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await store.hooks.update({ preUp: 'restore-extension' });
  await store.clients.update(1, { serverAllowedIps: ['2001:db8::/64'] });
  manager.check.mockRejectedValue(new Error('IPv6 conntrack unavailable'));

  await lifecycle.start();

  expect(manager.checkStart.mock.lastCall).toMatchObject([
    { hooks: { preUp: 'restore-extension' } },
    ['IPv6'],
  ]);
  expect(manager.startTunnel.mock.lastCall?.[0].ticket).toBe('cold');
  expect(await lifecycle.tunnelReady()).toBe(true);
});
