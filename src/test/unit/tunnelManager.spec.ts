import { mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises';
import { format } from 'node:util';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { expect, onTestFinished, test, vi } from 'vitest';

import { testKey } from '../helpers/wireguardKeys';
import { watchAssignments } from '../helpers/database';
import { vpnFixture } from '../helpers/vpn';

import * as clients from '#server/features/vpn/clients';
import * as lifecycle from '#server/features/vpn/lifecycle';
import { download } from '#server/features/vpn/provisioning';
import * as interfaces from '#server/features/vpn/interface';
import * as ipc from '#server/features/vpn/tunnelManager';
import { WG_ENV } from '#server/utils/config';
import { ClientUpdateSchema } from '#shared/contracts/client';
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

test(
  'shutdown interrupts a startup hook without publishing new addresses',
  { timeout: 15_000 },
  async () => {
    const { store, manager, addresses } = await fileBackedVpn();
    await store.interfaces.update({ ipv4Cidr: '10.9.0.1/24' });
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await store.hooks.update({
      preUp: 'echo ready > "$WG_TEST_HOST/pre-up" && exec sleep 30',
    });
    const startup = lifecycle.start();
    await vi.waitFor(
      async () =>
        expect(await readFile(join(manager.dir, 'pre-up'), 'utf8')).toBe(
          'ready\n'
        ),
      { timeout: 5_000 }
    );
    await Promise.all([startup, lifecycle.stop()]);
    expect(await addresses()).toEqual(['10.8.0.2']);
    expect(ipc.startTunnelManager).toHaveBeenCalledOnce();
  }
);

test.each(['queue', 'HTTP'])(
  'shutdown rejects queued mutations and waits for both drains when %s finishes first',
  async (first) => {
    const { store } = await vpnFixture();
    const started = Promise.withResolvers<undefined>();
    const finish = Promise.withResolvers<undefined>();
    const active = lifecycle.commit(async (tx) => {
      started.resolve(undefined);
      await finish.promise;
      await tx.interfaces.get();
      return lifecycle.unchanged;
    });
    await started.promise;
    const queuedMutation = vi.fn();
    const rejectedWrite = expect(
      lifecycle.commit(async (tx) => {
        queuedMutation();
        await tx.clients.update(1, { ipv4Address: '10.8.0.7' });
      })
    ).rejects.toThrow('shutting down');
    const queuedRestart = expect(lifecycle.restart()).rejects.toThrow(
      'shutting down'
    );
    const httpDrained = Promise.withResolvers<undefined>();
    const onStopped = vi.fn();
    const stopped = lifecycle.stop(httpDrained.promise).then(onStopped);
    const work = [active, stopped, queuedRestart, rejectedWrite];
    try {
      if (first === 'queue') {
        finish.resolve(undefined);
        await Promise.all([active, queuedRestart, rejectedWrite]);
      } else {
        httpDrained.resolve(undefined);
      }
      await new Promise<void>((resolve) => setImmediate(resolve));
      expect(onStopped).not.toHaveBeenCalled();
      await expect(lifecycle.restart()).rejects.toThrow('shutting down');
    } finally {
      finish.resolve(undefined);
      httpDrained.resolve(undefined);
      await Promise.allSettled(work);
    }
    await Promise.all(work);
    expect(onStopped).toHaveBeenCalledOnce();
    expect(queuedMutation).not.toHaveBeenCalled();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.2');
    expect(ipc.startTunnelManager).not.toHaveBeenCalled();
  }
);

test('reports a committed change when shutdown interrupts apply', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  const applying = Promise.withResolvers<undefined>();
  const applied = Promise.withResolvers<never>();
  manager.servingReply.mockImplementationOnce(() => {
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
    expect(manager.cold).toHaveBeenCalledTimes(operation === 'stage' ? 0 : 1);
  }
);

test('rolls back a client edit when shutdown starts inside its transaction', async () => {
  const { store } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await lifecycle.start();
  let stopped: Promise<void> | undefined;
  await expect(
    lifecycle.commitClient(admin, async (tx) => {
      await tx.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
      stopped = lifecycle.stop();
    })
  ).rejects.toThrow('shutting down');
  await stopped;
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
  expect(manager.reply.mock.lastCall?.[0].outcome.operation).toBe('idle');
  expect(manager.cold).not.toHaveBeenCalled();
  await store.interfaces.update({ ipv4Cidr: '10.8.0.0/24' });
  await lifecycle.restart();
  expect(manager.cold).toHaveBeenCalledOnce();
});

test('a staged gateway permits revocation without scheduling a restart', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  await lifecycle.commitClient(admin, (tx) =>
    tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
  );
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: true,
      restartReason: expect.stringContaining('default routes'),
      syncReason: undefined,
    }
  );
  await lifecycle.maintain();
  expect(manager.serving).toHaveBeenCalledOnce();
  await lifecycle.commitClient(admin, (tx) =>
    tx.clients.update(1, { enabled: false })
  );
  expect(manager.serving.mock.lastCall![0].clients).toEqual([]);
  expect(manager.replacement).not.toHaveBeenCalled();
  expect(manager.cold).toHaveBeenCalledOnce();
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).restartRequired
  ).toBe(false);
});

// A single frame for transport tests. The caller never resumes this request.
const wireOutcome = {
  terminal: { scope: 'idle', state: 'starting' },
  operation: 'idle',
  generation: 'absent',
  ready: false,
  accessConfirmed: true,
  syncPending: false,
  restartRequired: true,
  inspectionHold: false,
  next: 'recover',
};

async function fixtureManager(source: string) {
  const dir = await mkdtemp(join(tmpdir(), 'wg manager-'));
  onTestFinished(() => rm(dir, { recursive: true, force: true }));
  const executable = join(dir, 'manager');
  // A shebang cannot safely carry a Node path containing spaces.
  await symlink(process.execPath, executable + '.node');
  await writeFile(
    executable + '.mjs',
    `import { createInterface } from 'node:readline';
${source}`
  );
  await writeFile(executable, '#!/bin/sh\nexec "$0.node" "$0.mjs" "$@"\n', {
    mode: 0o700,
  });
  const manager = ipc.startTunnelManager(executable);
  onTestFinished(async () => {
    vi.useRealTimers();
    await manager.close().catch(() => {});
  });
  return {
    ...manager,
    release: () => writeFile(executable + '.mjs.release', ''),
  };
}

const cancelled = {
  error: 'tunnel manager is closing',
  status: 503,
  outcome: {
    ...wireOutcome,
    terminal: undefined,
    intent: 'boot',
    operation: 'reconcile',
    generation: 'unknown',
    accessConfirmed: false,
  },
};

test('EOF cancellation rejects queued work without interrupting teardown at the request deadline', async () => {
  const manager = await fixtureManager(`
import { existsSync } from 'node:fs';
import { setTimeout as wait } from 'node:timers/promises';
let id;
for await (const line of createInterface({ input: process.stdin })) {
  id = JSON.parse(line).id;
}
console.log(JSON.stringify({ id, ...${JSON.stringify(cancelled)} }));
setTimeout(() => process.exit(1), 10_000).unref();
while (!existsSync(process.argv[1] + '.release')) await wait(10);
`);
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  const result = manager
    .exchange('wg0', { intent: 'boot' })
    .catch((error: unknown) => error);
  vi.advanceTimersByTime(299_999);
  const closed = vi.fn();
  const stopped = manager.close().then(closed);
  try {
    vi.advanceTimersByTime(2);
    expect(await result).toMatchObject({
      status: 503,
      message: cancelled.error,
    });
    expect(await result).not.toHaveProperty('outcome');
    expect(closed).not.toHaveBeenCalled();
  } finally {
    await manager.release();
    await stopped;
  }
  expect(closed).toHaveBeenCalledOnce();
});

test('a stalled request rejects pending calls and exits the failed manager', async () => {
  const manager = await fixtureManager(`
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method } = JSON.parse(line);
  if (method === 'tunnel.ready') console.log(JSON.stringify({ id, result: true }));
}
`);
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  await expect(manager.ready('wg0')).resolves.toBe(true);
  vi.runAllTimers();
  await expect(manager.ready('wg0')).resolves.toBe(true);
  const exchangeFailed = vi.fn();
  const readFailed = vi.fn();
  const exchange = manager
    .exchange('wg0', { intent: 'boot' })
    .catch(exchangeFailed);
  vi.advanceTimersByTime(1000);
  const read = manager.peerStats('wg0').catch(readFailed);
  // Only the exchange reaches its deadline. Its failure rejects both calls.
  await vi.advanceTimersByTimeAsync(299_000);
  const timeout = new Error(
    'Tunnel manager request timed out (tunnel.reconcile)'
  );
  expect(exchangeFailed).toHaveBeenCalledExactlyOnceWith(timeout);
  expect(readFailed).toHaveBeenCalledExactlyOnceWith(timeout);
  await Promise.all([exchange, read]);
  await expect(manager.ready('wg0')).rejects.toThrow('timed out');
  expect(await manager.exited).toMatchObject({
    message: 'Tunnel manager request timed out (tunnel.reconcile)',
  });
});

test('reads started during a restart do not join observations of the retired tunnel', async () => {
  const manager = await fixtureManager(`
const held = [];
let restarting = false;
for await (const line of createInterface({ input: process.stdin })) {
  const { id, method, params } = JSON.parse(line);
  if (method === 'tunnel.reconcile') {
    restarting = true;
    held.push({ id, result: true, outcome: { ...${JSON.stringify(wireOutcome)}, intent: params.intent } });
  } else if (method === 'tunnel.check') {
    for (const reply of held.splice(0)) console.log(JSON.stringify(reply));
    console.log(JSON.stringify({ id, result: true }));
  } else {
    held.push({ id, result: method === 'tunnel.ready' ? !restarting :
      restarting ? [] : [{publicKey:'key',endpoint:null,latestHandshakeAt:null,transferRx:1,transferTx:0}] });
  }
}
`);
  const ready = manager.ready('wg0');
  const peers = manager.peerStats('wg0');
  const restarting = manager.exchange('wg0', { intent: 'restart' });
  const during = manager.ready('wg0');
  const stats = manager.peerStats('wg0');
  await manager.check('wg0', {});
  await restarting;
  expect(await ready).toBe(true);
  expect(await peers).toHaveLength(1);
  expect(await during).toBe(false);
  expect(await stats).toEqual([]);
});

test('bounds stats and readiness independently while lifecycle commands can still complete', async () => {
  const manager = await fixtureManager(`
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
  } else if (method === 'tunnel.reconcile') {
    console.log(JSON.stringify({id, result:true, outcome:{...${JSON.stringify(wireOutcome)}, intent:params.intent}}));
  } else if (method === 'tunnel.check' && params.name === 'wg0') {
    const first = polls.shift();
    reply(first, stats(first));
    reply(probes.shift(), false);
    reply(id, true);
  } else if (method === 'tunnel.check') {
    reply(id, true);
    for (const id of polls.splice(0)) reply(id, stats(id));
    for (const id of probes.splice(0)) reply(id, true);
  }
}
`);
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
  await expect(manager.check('wg-all', {})).resolves.toBe(true);
  await expect(Promise.all([...probes, duplicate])).resolves.toEqual(
    Array(9).fill(true)
  );
  const results = await reads;
  expect(results[0]).toMatchObject({ status: 'fulfilled' });
  expect(results).toEqual(Array(16).fill(results[0]));
  expect((await otherReads).every((r) => r.status === 'fulfilled')).toBe(true);

  const before = manager.peerStats('wg0');
  const staleProbe = manager.ready('wg1');
  await manager.exchange('wg0', { intent: 'boot' });
  const after = manager.peerStats('wg0');
  const freshProbe = manager.ready('wg1');
  const extra = Array.from({ length: 6 }, (_, i) =>
    manager.ready('wg' + (i + 2))
  );
  const overflow = manager.ready('wg8').catch((error: unknown) => error);
  await manager.check('wg0', {});
  await before;
  expect(await staleProbe).toBe(false);
  const sameGeneration = manager.peerStats('wg0');
  const repeatedProbe = manager.ready('wg1');
  const lastProbe = manager.ready('wg8').catch((error: unknown) => error);
  await manager.check('wg-all', {});
  await Promise.all(extra);
  expect(await overflow).toMatchObject({ status: 503 });
  expect(await lastProbe).toBe(true);
  expect(await freshProbe).toBe(true);
  expect(await repeatedProbe).toBe(true);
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
  await manager.check('wg-all', {});
  await expect(retried).resolves.toHaveLength(1);
  await manager.close();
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
    await manager.control('driver', 'userspace');
    await manager.control('fault', 'tun');
    await expect(lifecycle.restart()).rejects.toThrow('simulated failure: tun');
    expect(manager.cold.mock.lastCall?.[0]).toMatchObject({
      clients: [{ ipv4Address: '10.9.0.2' }],
      hooks: { preUp },
      firewall: { enabled: true },
    });
    expect(manager.check).not.toHaveBeenCalled();
    expect(await lifecycle.tunnelReady()).toBe(false);
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    await manager.control('fault');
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
    await manager.control('fault', 'before:bind');
    await expect(lifecycle.restart()).rejects.toThrow('before:bind');
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.42');
    expect(await lifecycle.tunnelReady()).toBe(false);
    await manager.control('fault');
    await lifecycle.maintain();
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test.each([
  { warm: true, operation: 'start', generation: 'started' },
  {
    warm: true,
    operation: 'activate',
    generation: 'started',
    inspectionHold: true,
    next: 'hold',
  },
  { warm: false, operation: 'apply', generation: 'retained' },
  { warm: false, operation: 'access', generation: 'retained' },
  { warm: false, operation: 'prepare', generation: 'restored' },
  { warm: false, operation: 'activate', generation: 'unknown', ready: false },
  {
    warm: false,
    operation: 'activate',
    generation: 'started',
    accessConfirmed: false,
  },
] as const)(
  'withholds publication for a matching plan from $operation/$generation (warm=$warm)',
  async ({ warm, ...result }) => {
    const { store, manager, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    if (warm) {
      await lifecycle.start();
    }
    await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
    manager.reply.mockImplementation(async (reply) => {
      if (reply.result !== true && 'request' in reply.result) {
        Object.assign(reply.outcome, result);
      }
    });
    await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
    expect(manager.sent.mock.lastCall?.[0]).toMatchObject({
      resume: { failure: expect.any(String) },
    });
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await lifecycle.tunnelReady()).toBe(false);
    manager.reply.mockReset();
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
    const original = warm ? await manager.live() : undefined;
    await store.hooks.update({
      preDown: `node -e 'const fs=require("node:fs"),root=process.env.WG_TEST_HOST;
        const link=JSON.parse(fs.readFileSync(root+"/link.json"));
        fs.appendFileSync(root+"/discarded", JSON.stringify([link.Group,link.Device.Peers?.length ?? 0])+"\\n")'`,
    });
    manager.reply.mockImplementation(async (reply) => {
      if (reply.result !== true && 'request' in reply.result) {
        reply.outcome.ready = false;
      }
    });
    await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
    expect(manager.sent.mock.lastCall?.[0]).toMatchObject({
      resume: { failure: expect.any(String) },
    });
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await lifecycle.tunnelReady()).toBe(false);
    // A failed confirmation cannot be replayed without an address plan.
    // The generation must stay down until recovery withdraws its peers.
    const unconfirmed = await manager.live(false);
    expect(unconfirmed.generation.linkGroup).not.toBe(
      original?.generation.linkGroup
    );
    expect(unconfirmed.peers).toHaveLength(1);
    manager.reply.mockReset();
    await lifecycle.maintain();
    const discarded = await readFile(join(manager.dir, 'discarded'), 'utf8');
    expect(discarded.trim().split('\n')).toEqual([
      JSON.stringify([unconfirmed.generation.linkGroup, 0]),
    ]);
    const recovered = await manager.live();
    expect(recovered.generation.linkGroup).not.toBe(
      unconfirmed.generation.linkGroup
    );
    expect(recovered.peers).toEqual(unconfirmed.peers);
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await lifecycle.tunnelReady()).toBe(true);
  }
);

test('withholds public readiness and serving settings until publication completes', async () => {
  const { store, manager, addresses } = await fileBackedVpn();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await lifecycle.start();
  const original = await manager.live();
  await store.interfaces.update({ port: 51901, ipv4Cidr: '10.9.0.0/24' });
  const saved = await store.interfaces.get();
  const verified = Promise.withResolvers<undefined>();
  const release = Promise.withResolvers<undefined>();
  manager.reply.mockImplementation(async ({ result }) => {
    if (result !== true && 'request' in result) {
      verified.resolve(undefined);
      await release.promise;
    }
  });
  const restart = lifecycle.restart();
  let replacement;
  try {
    await Promise.race([verified.promise, restart]);
    replacement = await manager.live();
    expect(replacement.generation.linkGroup).not.toBe(
      original.generation.linkGroup
    );
    expect(replacement.port).toBe(51901);
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await manager.ready('wg0')).toBe(false);
    expect(await lifecycle.tunnelReady()).toBe(false);
    expect(lifecycle.runningSettings(saved).port).toBe(original.port);
    expect(manager.reply.mock.lastCall![0].outcome.terminal).toBeUndefined();
  } finally {
    release.resolve(undefined);
    await restart;
  }
  expect(manager.reply.mock.lastCall![0].outcome.terminal).toMatchObject({
    scope: 'startup',
    state: 'published',
    network: { port: 51901, ipv4Cidr: '10.9.0.0/24' },
  });
  expect(await manager.live()).toEqual(replacement);
  expect(await addresses()).toEqual(['10.9.0.2']);
  expect(lifecycle.runningSettings(saved).port).toBe(51901);
  expect(await lifecycle.tunnelReady()).toBe(true);
});

test.each(['client', 'interface'])(
  'keeps preview addresses out of a live %s save after a lost startup acknowledgement',
  async (change) => {
    const { store, manager, addresses } = await fileBackedVpn();
    await store.clients.update(1, { ipv4Address: '10.8.0.42' });
    // The manager can resume a published generation while the app still
    // validates edits against a preview of the next startup allocation.
    manager.reply.mockImplementation(async ({ result }) => {
      if (result === true) {
        throw new Error('lost acknowledgement');
      }
    });
    await expect(lifecycle.restart()).rejects.toThrow('lost acknowledgement');
    manager.reply.mockReset();
    const original = await manager.live();
    await lifecycle.stageCidrs({
      ipv4Cidr: '10.9.0.0/24',
      ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
    });
    if (change === 'client') {
      await lifecycle.commitClient(admin, (tx) =>
        tx.clients.update(1, { name: 'Updated' })
      );
    } else {
      await interfaces.update(admin, {
        ...(await store.interfaces.get()),
        mtu: 1400,
      });
    }
    expect(await addresses()).toEqual(['10.8.0.42']);
    expect(await manager.live()).toEqual(original);
    expect(manager.serving.mock.lastCall?.[0].clients[0]!.ipv4Address).toBe(
      '10.8.0.42'
    );
    await lifecycle.restart();
    expect(await addresses()).toEqual(['10.9.0.2']);
  }
);

test('publishes a verified allocation while route reconciliation remains pending', async () => {
  const { store, manager, addresses } = await fileBackedVpn();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await store.interfaces.update({ ipv4Cidr: '10.9.0.0/24' });
  await store.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
  await manager.control('fault', 'pending-route');
  await expect(lifecycle.restart()).rejects.toThrow('pending-route');
  await manager.control('fault');
  expect(await addresses()).toEqual(['10.9.0.2']);
  expect(await lifecycle.tunnelReady()).toBe(true);
  await lifecycle.maintain();
  expect(manager.serving.mock.lastCall![0].clients[0]!.ipv4Address).toBe(
    '10.9.0.2'
  );
  expect(manager.cold).toHaveBeenCalledOnce();
});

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
    const replacement = await manager.live();
    await lifecycle.maintain();
    expect(await addresses()).toEqual(['10.9.0.2', '10.9.0.3']);
    expect(await lifecycle.tunnelReady()).toBe(true);
    expect(await manager.live()).toEqual(replacement);
    await observer.execute(`CREATE TRIGGER reject_replay
    BEFORE UPDATE OF ipv4_address ON clients_table
    BEGIN SELECT RAISE(ABORT, 'address already published'); END`);
    await lifecycle.stop();
    await lifecycle.restart();
    expect(await addresses()).toEqual(['10.9.0.2', '10.9.0.3']);
    expect(manager.cold.mock.lastCall![0].publishedFingerprint).toBeUndefined();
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
    manager.cold.mockClear();
    manager.reply.mockImplementation(async ({ result }) => {
      if (result !== true && 'kind' in result && result.kind === 'snapshot') {
        await observer.execute(
          'UPDATE clients_table SET enabled = 0 WHERE id=1'
        );
      }
    });
    await expect(lifecycle.restart()).rejects.toMatchObject({ status: 409 });
    expect(await lifecycle.tunnelReady()).toBe(false);
    expect(await store.clients.get(1)).toMatchObject({
      enabled: false,
      ipv4Address: '10.8.0.42',
    });
    manager.reply.mockReset();
    await lifecycle.maintain();
    expect(await lifecycle.tunnelReady()).toBe(true);
    expect((await manager.live()).peers).toEqual([]);
    expect((await store.clients.get(1))?.ipv4Address).toBe(
      renumber ? '10.9.0.2' : '10.8.0.42'
    );
  }
);

test.each([
  cancelled,
  { id: 42, result: true, outcome: { ...wireOutcome, intent: 'boot' } },
  {
    result: true,
    error: 'conflicting result',
    outcome: { ...wireOutcome, intent: 'boot' },
  },
  {
    result: {
      kind: 'publish',
      token: 'ambiguous',
      addressPlan: 'a'.repeat(64),
      publishedFingerprint: 'a'.repeat(64),
    },
    outcome: {
      ...wireOutcome,
      intent: 'boot',
      operation: 'recover',
      terminal: undefined,
    },
  },
  { result: true, outcome: { ...wireOutcome, intent: 'save' } },
  {
    result: true,
    outcome: { ...wireOutcome, intent: 'boot', terminal: undefined },
  },
  {
    result: { kind: 'cold', token: 'unexpected' },
    outcome: { ...wireOutcome, intent: 'boot' },
  },
  { error: 'inspect hooks', status: 503 },
])(
  'treats a malformed or mismatched recovery reply as a lost reply',
  async (reply) => {
    const manager = await fixtureManager(`
for await (const line of createInterface({ input: process.stdin })) {
  const { id } = JSON.parse(line);
  console.log(JSON.stringify({ id, ...${JSON.stringify(reply)} }));
}
`);
    await expect(manager.exchange('wg0', { intent: 'boot' })).rejects.toThrow(
      'Invalid tunnel manager reply'
    );
    expect(await manager.exited).toMatchObject({
      message: 'Invalid tunnel manager reply',
    });
  }
);

test('recovers the latest subnet and hooks after losing a manager process', async () => {
  const { store, manager } = await fileBackedVpn();
  const serverEndpoint = 'localhost:51820';
  await store.clients.update(1, { serverEndpoint });
  await lifecycle.start();
  const original = await manager.live();
  const postDown = 'echo {{ipv4Cidr}} {{port}} >> "$WG_TEST_HOST/post"';
  await lifecycle.stageCidrs({
    ipv4Cidr: '10.9.0.1/24',
    ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
  });
  await lifecycle.commit(async (tx) => {
    await tx.interfaces.update({ port: 51900, firewallEnabled: true });
    await tx.hooks.update({ postDown });
  });
  const journal = join(manager.dir, '.wg-easy');
  expect(
    JSON.parse(await readFile(join(journal, 'go-hooks-wg0'), 'utf8'))
  ).toMatchObject({
    filtering: true,
    phase: 'ready',
  });
  await expect(readFile(join(journal, 'failed-post-up'))).rejects.toMatchObject(
    {
      code: 'ENOENT',
    }
  );
  const serving = manager.serving.mock.lastCall?.[0];
  expect(serving).toMatchObject({
    device: { listenPort: 51900 },
    network: { ipv4Cidr: '10.9.0.1/24' },
    clients: [{ ipv4Address: '10.8.0.2' }],
    firewall: { enabled: true },
    hooks: { postDown },
  });
  for (const field of [
    'addressPlan',
    'addressChanges',
    'token',
    'fingerprint',
    'publishedFingerprint',
  ]) {
    expect(serving).not.toHaveProperty(field);
  }
  await manager.crashBeforeReply('"result":true', () =>
    expect(lifecycle.tunnelReady()).resolves.toBe(false)
  );
  manager.reply.mockClear();
  await lifecycle.maintain();
  const cold = manager.cold.mock.lastCall![0];
  expect(cold).not.toHaveProperty('addressPlan');
  expect(cold).not.toHaveProperty('addressChanges');
  const { fingerprint: addressPlan, publishedFingerprint } = cold;
  expect(addressPlan).toMatch(/^[a-f0-9]{64}$/);
  expect(publishedFingerprint).toMatch(/^[a-f0-9]{64}$/);
  expect(publishedFingerprint).not.toBe(addressPlan);
  expect(cold).toMatchObject({
    kind: 'wireguard',
    device: { listenPort: 51900 },
    firewall: { enabled: true },
    hooks: { postDown },
    clients: [{ serverEndpoint, ipv4Address: '10.9.0.2' }],
  });
  expect(manager.sent.mock.lastCall?.[0]).toMatchObject({
    intent: 'maintain',
    resume: { publication: { addressPlan, status: 'committed' } },
  });
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
  expect((await manager.live()).generation.linkGroup).not.toBe(
    original.generation.linkGroup
  );
  await lifecycle.restart();
  expect(manager.replacement.mock.lastCall?.[0].clients).toMatchObject([
    { serverEndpoint },
  ]);
  const seen = new Set<string>();
  let token;
  for (const [{ result }, command] of manager.reply.mock.calls) {
    if ('resume' in command) {
      expect(command.resume.token).toBe(token);
    }
    token =
      result === true
        ? undefined
        : 'request' in result
          ? result.request.token
          : result.token;
    if (token) {
      expect(seen.has(token)).toBe(false);
      seen.add(token);
    }
  }
  expect(await readFile(join(manager.dir, 'post'), 'utf8')).toContain('51900');
});

test.each(['iptables', 'ip6tables'])(
  'checks %s conntrack during filtered cold startup without clients',
  async (tool) => {
    const { store, manager } = await vpnFixture();
    await store.interfaces.update({ firewallEnabled: true });
    await store.clients.update(1, { enabled: false });
    const fault = tool + '-conntrack';
    await manager.control('fault', fault);
    await expect(lifecycle.restart()).rejects.toThrow(fault);
    expect(await lifecycle.tunnelReady()).toBe(false);
    expect((await manager.observeDevice()).generation).toBeNull();
    expect(await readFile(join(manager.dir, tool), 'utf8')).toBe('');
    await manager.control('fault');
    await lifecycle.restart();
    expect(await lifecycle.tunnelReady()).toBe(true);
    expect(await readFile(join(manager.dir, tool), 'utf8')).not.toContain(
      '--ctdir REPLY'
    );
  }
);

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
  const original = await manager.live();
  await manager.control('fault', 'iptables-restore');
  await expect(lifecycle.restart()).rejects.toThrow('iptables-restore');
  await manager.control('fault');
  expect(await manager.live()).toEqual(original);
  const saved = await store.interfaces.get();
  expect(lifecycle.interfaceStatus(saved).syncPending).toBe(true);
  await lifecycle.maintain();
  expect(await manager.live()).toEqual(original);
  expect(lifecycle.interfaceStatus(saved).syncPending).toBe(false);
  await lifecycle.maintain();
  expect(manager.serving).toHaveBeenCalledOnce();
  await store.clients.update(1, { expiresAt: new Date(0).toISOString() });
  await lifecycle.maintain();
  expect(manager.replacement).toHaveBeenCalledOnce();
  expect(manager.cold).toHaveBeenCalledOnce();
  expect(
    manager.serving.mock.lastCall?.[0].clients.map((peer) => peer.publicKey)
  ).toEqual([testKey(32)]);
  expect((await store.clients.get(2))?.ipv4Address).toBe('10.8.0.3');
  await lifecycle.restart();
  expect(manager.replacement.mock.lastCall?.[0]).toMatchObject({
    network: { ipv4Cidr: '10.9.0.1/24' },
    clients: [{ id: 2, publicKey: testKey(32), ipv4Address: '10.8.0.3' }],
    addressChanges: [{ id: 2, ipv4Address: '10.9.0.3' }],
  });
  expect((await store.clients.get(2))?.ipv4Address).toBe('10.9.0.3');
});

test('warm subnet changes publish only moved rows and preserve inactive reservations', async () => {
  const { store, manager, observer } = await fileBackedVpn();
  const first = (await store.clients.get(1))!;
  for (const [id, address, enabled] of [
    [2, 42, false],
    [3, 8, true],
  ] as const) {
    await store.clients.insert({
      ...first,
      id,
      enabled,
      publicKey: testKey(30 + id),
      ipv4Address: '10.8.0.' + address,
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:' + (id + 1),
    });
  }
  await lifecycle.start();
  const rows = await watchAssignments(observer);
  const { ipv6Cidr } = await store.interfaces.get();
  const restart = async (ipv4Cidr: string) => {
    await lifecycle.stageCidrs({ ipv4Cidr, ipv6Cidr });
    await lifecycle.restart();
    expect(await lifecycle.tunnelReady()).toBe(true);
    return manager.replacement.mock.lastCall![0];
  };

  const disabled = await restart('10.8.0.1/28');
  expect(disabled.clients.map(({ id }) => id)).toEqual([1, 3]);
  expect(disabled.addressChanges).toEqual([]);
  expect(disabled.publishedFingerprint).toMatch(/^[a-f0-9]{64}$/);
  expect(await rows()).toMatchObject([
    { ipv4: '10.8.0.2', writes: 0 },
    { ipv4: '10.8.0.3', enabled: 0, writes: 1 },
    { ipv4: '10.8.0.8', writes: 0 },
  ]);

  const expiresAt = new Date(Date.now() + 3600000);
  await store.clients.update(3, {
    publicKey: testKey(36),
    expiresAt: expiresAt.toISOString(),
  });
  const active = await restart('10.8.0.1/29');
  expect(active.clients).toMatchObject([
    { id: 1, ipv4Address: '10.8.0.2' },
    {
      id: 3,
      ipv4Address: '10.8.0.8',
      publicKey: testKey(36),
      previousPublicKeys: [testKey(33)],
      grantExpiresAt: expiresAt.getTime(),
    },
  ]);
  expect(active.addressChanges).toEqual([{ id: 3, ipv4Address: '10.8.0.4' }]);
  expect((await manager.live()).peers.sort()).toEqual(
    [
      testKey(31) + ' 10.8.0.2/32 fdcc:ad94:bacf:61a4::cafe:2/128',
      testKey(36) + ' 10.8.0.4/32 fdcc:ad94:bacf:61a4::cafe:4/128',
    ].sort()
  );

  const unchanged = await restart('10.8.0.1/29');
  expect(unchanged).not.toHaveProperty('addressChanges');
  expect(unchanged.publishedFingerprint).toBeUndefined();
  expect(await rows()).toMatchObject([
    { ipv4: '10.8.0.2', writes: 0 },
    { ipv4: '10.8.0.3', enabled: 0, writes: 1 },
    { ipv4: '10.8.0.4', writes: 1 },
  ]);
});

test('preserves the serving grants when a staged address would expose a site', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await store.clients.update(1, { serverAllowedIps: ['10.8.0.2/32'] });
  await lifecycle.start();
  expect(manager.check).not.toHaveBeenCalled();
  await lifecycle.stageCidrs({
    ipv4Cidr: '10.9.0.1/24',
    ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
  });
  const original = await manager.live();
  const profile = await download(admin, 1);
  await manager.control('fault', 'iptables-restore');
  await expect(lifecycle.restart()).rejects.toThrow('iptables-restore');
  await manager.control('fault');
  expect(await manager.live()).toEqual(original);
  expect(await download(admin, 1)).toEqual(profile);
  const exported = await readFile(join(manager.dir, 'wg0.conf'), 'utf8');
  expect(exported).toContain('AllowedIPs = 10.8.0.2/32');
  expect(exported).not.toContain('10.9.0.2/32');
  const proposal = manager.replacement.mock.lastCall![0];
  expect(proposal.clients).toMatchObject([
    { id: 1, ipv4Address: '10.8.0.2', serverAllowedIps: ['10.8.0.2/32'] },
  ]);
  expect(proposal.addressChanges).toEqual([{ id: 1, ipv4Address: '10.9.0.2' }]);
  expect(proposal).not.toHaveProperty('replacementClients');
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.8.0.2');
  await lifecycle.restart();
  expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
});

test('maintenance reports and clears roaming route conflicts without reapplying peer settings', async () => {
  const { store, manager } = await vpnFixture();
  await store.clients.update(1, { serverAllowedIps: ['198.51.100.0/24'] });
  await lifecycle.start();
  const saved = await store.interfaces.get();
  await manager.control('fault', 'read-routes');
  await expect(lifecycle.maintain()).rejects.toThrow('read-routes');
  expect(lifecycle.interfaceStatus(saved).syncReason).toContain('read-routes');
  await manager.control('fault');
  await lifecycle.maintain();
  expect(lifecycle.interfaceStatus(saved).syncReason).toBeUndefined();
  expect(manager.serving).not.toHaveBeenCalled();
  expect(manager.cold).toHaveBeenCalledOnce();
});

test('ordinary cold startup uses the saved settings repaired during recovery', async () => {
  const { store, manager, observer } = await fileBackedVpn();
  await store.interfaces.update({ mtu: 1400.5 });
  manager.reply.mockImplementationOnce(async () => {
    await observer.execute('UPDATE interfaces_table SET mtu = 1400');
  });
  await lifecycle.start();
  expect(await lifecycle.tunnelReady()).toBe(true);
  expect(manager.cold.mock.lastCall?.[0]).toMatchObject({
    mtu: 1400,
    publishedFingerprint: undefined,
  });
});

test('cold start omits gateways that expire during recovery', async () => {
  const { store, manager } = await vpnFixture();
  const now = Date.now();
  const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
  await store.interfaces.update({ firewallEnabled: true });
  await store.clients.update(1, {
    expiresAt: new Date(now + 1000).toISOString(),
    serverAllowedIps: ['192.0.2.0/24'],
  });
  manager.reply.mockImplementationOnce(async () => {
    clock.mockReturnValue(now + 2000);
  });
  await lifecycle.start();
  expect(manager.cold.mock.lastCall?.[0]).toMatchObject({
    clients: [],
  });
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
    expect(manager.cold).not.toHaveBeenCalled();
    await (peerFirst ? repairInterface() : repairPeer());
    expect(manager.cold).toHaveBeenCalledOnce();
  }
);

test('reports an invalid endpoint together with a failed restriction', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  await store.clients.update(1, { serverEndpoint: 'no-port' });
  manager.reply.mockImplementation(async ({ result }) => {
    if (result !== true && 'kind' in result && result.kind === 'grants') {
      vi.spyOn(store, 'transaction').mockRejectedValueOnce(
        new Error('read failed')
      );
    }
  });
  const diagnostic =
    /invalid endpoint\ntunnel peer access is pending reconciliation/;
  await expect(lifecycle.restart()).rejects.toThrow(diagnostic);
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
  ).toMatch(diagnostic);
});

test('reports both failed reads when a revocation needs fallback grants', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  manager.reply.mockImplementation(async ({ result }) => {
    if (
      result !== true &&
      'kind' in result &&
      ['serving', 'grants'].includes(result.kind)
    ) {
      vi.spyOn(store, 'transaction').mockRejectedValueOnce(
        new Error('Settings unavailable')
      );
    }
  });
  await expect(clients.apply(admin, 1, 'disable')).rejects.toThrow(
    /Settings unavailable\ntunnel peer access is pending reconciliation/
  );
});

test('reports the validation error and a lost fallback reply together', async () => {
  const { store, manager } = await vpnFixture();
  await lifecycle.start();
  await store.clients.update(1, { serverEndpoint: 'no-port' });
  manager.reply.mockImplementation(async ({ result }) => {
    if (result !== true && 'kind' in result && result.kind === 'grants') {
      throw new Error('Tunnel manager request timed out');
    }
  });
  const diagnostic = expect.stringMatching(
    /invalid endpoint\nTunnel manager request timed out/
  );
  await expect(lifecycle.restart()).rejects.toMatchObject({
    status: 422,
    message: diagnostic,
  });
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      syncReason: diagnostic,
    }
  );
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
  expect(manager.serving).not.toHaveBeenCalled();
});

test('confirms expiry independently of a failed rotation, rejected restart and pending route', async () => {
  const { store, manager, observer } = await fileBackedVpn();
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await lifecycle.start();
  await manager.control('fault', 'after:peers');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { publicKey: testKey(32) }),
      'peer'
    )
  ).rejects.toThrow('after:peers');
  await manager.control('fault');
  await store.interfaces.update({ ipv4Cidr: '10.91.0.0/24', port: 51901 });
  await manager.control('occupied', '51901');
  await expect(lifecycle.restart()).rejects.toThrow('listen port');
  await store.clients.update(1, { expiresAt: '2000-01-01' });
  await manager.control('fault', 'read-routes');
  await lifecycle.maintain();
  const saved = await observer.execute(
    'SELECT enabled,ipv4_address FROM clients_table WHERE id=1'
  );
  expect(saved.rows[0]).toMatchObject({
    enabled: 0,
    ipv4_address: '10.8.0.42',
  });
  expect(manager.begin.mock.lastCall?.[0].revokedKeys).toEqual([
    testKey(32),
    testKey(31),
  ]);
  expect((await manager.live()).peers).toEqual([]);
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).syncReason
  ).toContain('read-routes');
  await manager.control('fault');
  await lifecycle.maintain();
  expect(manager.serving.mock.lastCall?.[0].clients).toEqual([]);
  await manager.control('occupied');
  await lifecycle.restart();
  expect((await manager.live()).peers).toEqual([]);
});

test('a grant expiring after preparation invalidates an unchanged allocation', async () => {
  const { store, manager } = await fileBackedVpn();
  const now = Date.now();
  const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
  await store.clients.update(1, {
    serverEndpoint: '192.0.2.1:51820',
    expiresAt: new Date(now + 60000).toISOString(),
  });
  await lifecycle.start();
  const saved = await store.clients.get(1);
  manager.reply.mockImplementation(async ({ result }) => {
    if (result !== true && 'kind' in result && result.kind === 'snapshot') {
      clock.mockReturnValue(now + 61000);
    }
  });
  await expect(lifecycle.restart()).rejects.toMatchObject({
    status: 409,
    outcome: { operation: 'activate', generation: 'absent', ready: false },
  });
  expect(manager.replacement.mock.lastCall?.[0].clients).toHaveLength(1);
  expect(
    manager.replacement.mock.lastCall?.[0].publishedFingerprint
  ).toBeUndefined();
  expect(Date.now()).toBe(now + 61000);
  expect(await store.clients.get(1)).toEqual(saved);
  expect(await lifecycle.tunnelReady()).toBe(false);
  expect((await manager.observeDevice()).generation).toBeNull();
  await lifecycle.restart();
  expect((await manager.live()).peers).toEqual([]);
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
  expect(manager.serving).not.toHaveBeenCalled();
  expect(manager.grants).not.toHaveBeenCalled();
});

test('withdraws a peer with only valid IPv4 grants while a saved row needs repair', async () => {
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
    serverAllowedIps: ['192.0.2.0/24'],
  });
  await store.interfaces.update({ firewallEnabled: true });
  await store.hooks.update({
    postDown: 'cp "$CONFIG_FILE" "$WG_TEST_HOST/served.conf"',
  });
  await lifecycle.start();
  const original = await manager.live();
  const legacy = {
    serverEndpoint: 'broken',
    serverAllowedIps: [
      '192.0.2.1:443',
      '192.0.2.0/24',
      'fe80::1%eth0',
      '2001:db8::/64',
    ],
  };
  await store.clients.update(1, legacy);
  await expect(lifecycle.restart()).rejects.toMatchObject({ status: 422 });
  // Client 2 still owns the overlapping site until its grant is withdrawn.
  expect(await manager.live()).toEqual(original);
  await clients.apply(admin, 2, 'disable');
  expect((await store.clients.get(2))?.enabled).toBe(false);
  expect(await store.clients.get(1)).toMatchObject(legacy);
  expect(await manager.live()).toEqual({
    ...original,
    peers: [client.publicKey + ' 10.8.0.2/32 192.0.2.0/24'],
  });
  const peerLines = async (file: string) =>
    (await readFile(join(manager.dir, file), 'utf8')).match(
      /^(PublicKey|Endpoint|AllowedIPs) = .*$/gm
    );
  const sanitized = [
    'PublicKey = ' + client.publicKey,
    'AllowedIPs = 10.8.0.2/32, 192.0.2.0/24',
  ];
  expect(await peerLines('wg0.conf')).toEqual(sanitized);
  expect(await readFile(join(manager.dir, 'iptables'), 'utf8')).toContain(
    '-s 192.0.2.0/24 -d 10.8.0.0/24 -o wg0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT'
  );
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  expect((await status()).syncReason).toContain(
    'client 1 has an invalid allowed IP'
  );

  // Do not refresh the down hook input with a live save before observing it.
  await store.clients.update(1, {
    serverEndpoint: '198.51.100.1:51820',
    serverAllowedIps: ['203.0.113.0/24'],
  });
  await lifecycle.restart();
  expect(await peerLines('served.conf')).toEqual(sanitized);
  expect(await peerLines('wg0.conf')).toEqual([
    'PublicKey = ' + client.publicKey,
    'AllowedIPs = 10.8.0.2/32, 203.0.113.0/24',
    'Endpoint = 198.51.100.1:51820',
  ]);
  expect(await manager.readDevice()).toMatchObject({
    peers: [client.publicKey + ' 10.8.0.2/32 203.0.113.0/24'],
    endpoint: '198.51.100.1:51820',
  });
  expect((await status()).syncReason).toBeUndefined();
});

test('keeps invalid saved peer keys out of a cold start until repaired', async () => {
  const { store, manager } = await vpnFixture();
  const log = vi.spyOn(console, 'error').mockImplementation(() => {});
  await store.clients.update(1, { preSharedKey: 'secret-material' });
  await lifecycle.start();
  await lifecycle.maintain();
  expect(manager.cold).not.toHaveBeenCalled();
  expect(log.mock.calls.map((args) => format(...args)).join(' ')).not.toContain(
    'secret-material'
  );
  await lifecycle.commit((tx) => tx.clients.update(1, { preSharedKey: null }));
  expect(manager.cold).toHaveBeenCalledOnce();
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
  expect(manager.cold).not.toHaveBeenCalled();
  await lifecycle.commit(
    (tx) => tx.clients.update(2, { serverEndpoint: null }),
    'peer'
  );
  expect(manager.cold).toHaveBeenCalledOnce();
});

test.each(['disable', 'delete'] as const)(
  'maintenance retries a cold start after %s removes the last invalid peer',
  async (action) => {
    const { store, manager } = await vpnFixture();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await store.clients.update(1, { serverEndpoint: 'broken' });
    await lifecycle.start();
    await lifecycle.maintain();
    expect(manager.cold).not.toHaveBeenCalled();
    await clients.apply(admin, 1, action);
    expect(manager.cold).not.toHaveBeenCalled();
    await lifecycle.maintain();
    expect(manager.cold).toHaveBeenCalledOnce();
    expect(await lifecycle.tunnelReady()).toBe(true);
    expect((await manager.live()).peers).toEqual([]);
  }
);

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
    expect(manager.cold).not.toHaveBeenCalled();
    expect(
      lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
    ).toContain('client 1 has an invalid endpoint');
  }
);

test('cold filtering uses the prepared hook sequence without a renumber', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await store.hooks.update({ preUp: 'true' });

  await lifecycle.start();
  expect(manager.cold.mock.lastCall?.[0]).toMatchObject({
    hooks: { preUp: 'true' },
    publishedFingerprint: undefined,
  });
  expect(
    manager.sent.mock.calls.some(
      ([command]) =>
        'resume' in command &&
        'snapshot' in command.resume &&
        command.resume.operation === 'activate'
    )
  ).toBe(true);
  expect(await lifecycle.tunnelReady()).toBe(true);
});

test('commits the first routed site once without a client probe and can withdraw it', async () => {
  const { store, manager, observer } = await fileBackedVpn();
  await store.interfaces.update({ firewallEnabled: true });
  await lifecycle.start();
  await observer.executeMultiple(`
    CREATE TABLE changes (id INTEGER);
    CREATE TRIGGER record_change AFTER UPDATE OF server_allowed_ips ON clients_table
    BEGIN INSERT INTO changes VALUES (NEW.id); END;`);
  const rules = () => readFile(join(manager.dir, 'iptables'), 'utf8');
  expect(await rules()).not.toContain('--ctdir REPLY');
  // A probe always creates an isolated chain, including when Go starts it.
  await manager.control('attempts');
  const site = '192.0.2.0/24';
  let edits = 0;
  await lifecycle.commitClient(admin, (tx) => {
    edits++;
    return tx.clients.update(1, { serverAllowedIps: [site] });
  });
  expect(edits).toBe(1);
  expect((await observer.execute('SELECT * FROM changes')).rows).toEqual([
    { id: 1 },
  ]);
  expect((await store.clients.get(1))?.serverAllowedIps).toEqual([site]);
  expect((await manager.live()).peers[0]).toContain(site);
  expect(await rules()).toContain(
    '-s 192.0.2.0/24 -d 10.8.0.0/24 -o wg0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT'
  );

  await manager.control('fault', 'iptables-conntrack');
  await clients.apply(admin, 1, 'disable');
  expect((await store.clients.get(1))?.enabled).toBe(false);
  expect((await manager.live()).peers).toEqual([]);
  expect(await rules()).not.toContain('--ctdir REPLY');
  expect(manager.check).not.toHaveBeenCalled();
  expect(await readFile(join(manager.dir, 'attempts'), 'utf8')).not.toContain(
    '-probe-create'
  );
});

test.each(['owner', 'role', 'disabled'])(
  'checks the current %s before enabling a filtered site',
  async (change) => {
    const { store, manager } = await fileBackedVpn();
    const owner = { id: 2, role: roles.CLIENT };
    await store.users.insert({
      ...owner,
      username: 'owner',
      name: 'Owner',
      totpVerified: false,
      enabled: true,
    });
    await store.clients.update(1, {
      userId: owner.id,
      enabled: false,
      serverAllowedIps: ['192.0.2.0/24'],
    });
    await store.interfaces.update({ firewallEnabled: true });
    await lifecycle.start();
    if (change === 'owner') {
      await store.clients.update(1, { userId: admin.id });
    } else {
      await store.users.update(
        owner.id,
        change === 'role' ? { role: roles.ADMIN } : { enabled: false }
      );
    }
    await expect(clients.apply(owner, 1, 'enable')).rejects.toMatchObject({
      status: 403,
    });
    expect((await store.clients.get(1))?.enabled).toBe(false);
    expect((await manager.live()).peers).toEqual([]);
    expect(manager.check).not.toHaveBeenCalled();
  }
);

test.each(['role', 'disabled'])(
  'checks the current account before client withdrawals (%s)',
  async (change) => {
    const { store, manager } = await fileBackedVpn();
    await lifecycle.start();
    const before = await store.clients.get(1);
    const serving = await manager.live();
    const form = ClientUpdateSchema.parse({
      ...before,
      enabled: false,
      serverAllowedIps: ['192.0.2.0/24'],
    });
    await store.users.update(
      admin.id,
      change === 'role' ? { role: roles.CLIENT } : { enabled: false }
    );
    for (const edit of [
      () => clients.update(admin, 1, form),
      () => clients.apply(admin, 1, 'disable'),
      () => clients.apply(admin, 1, 'delete'),
    ]) {
      await expect(edit()).rejects.toMatchObject({ status: 403 });
      expect(await store.clients.get(1)).toEqual(before);
      expect(await manager.live()).toEqual(serving);
    }
  }
);
