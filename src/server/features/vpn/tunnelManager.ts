import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';

import { createError } from 'nuxt/server';
import { z } from 'zod';

import type { peerAccessSettings, tunnelSettings } from './tunnelSettings';

type Settings = ReturnType<typeof tunnelSettings>;
export type Manager = ReturnType<typeof startTunnelManager>;

// Bound each read method independently so polling cannot exhaust health probes.
const maxPendingReads = 8;
// Lifecycle calls can include administrator hooks. Allow time for them to finish.
const requestTimeoutMs = 5 * 60 * 1000;

const id = z.int().positive();
const reply = z.union([
  z.object({ id, result: z.json() }),
  z.object({
    id,
    error: z.string(),
    status: z.int().optional(),
    routingRestart: z.boolean().optional(),
    syncRequired: z.boolean().optional(),
    restartOutcome: z.enum(['retained', 'restored', 'recovery']).optional(),
    tunnelGone: z.boolean().optional(),
  }),
]);
const interfaceStatus = z.object({
  name: z.string(),
  kind: z.string(),
  index: id,
  mtu: z.int().nonnegative(),
  up: z.boolean(),
  owned: z.boolean(),
  pendingRoutes: z.string().optional(),
  addressPlan: z.string().optional(),
});

const peerStats = z.array(
  z.object({
    publicKey: z.string(),
    endpoint: z.string().nullable(),
    latestHandshakeAt: z
      .int()
      .transform((seconds) => new Date(seconds * 1000))
      .nullable(),
    transferRx: z.number().nonnegative(),
    transferTx: z.number().nonnegative(),
  })
);

export function startTunnelManager(executable: string) {
  const child = spawn(executable, ['--parent-pid', String(process.pid)], {
    // The server closes stdin to interrupt active work and start teardown.
    detached: process.platform === 'linux',
    stdio: ['pipe', 'pipe', 'inherit'],
  });
  const lines = createInterface({ input: child.stdout, crlfDelay: Infinity });
  const pending = new Map<
    number,
    {
      resolve: (result: unknown) => void;
      reject: (reason: Error) => void;
      timer: NodeJS.Timeout;
    }
  >();
  let lastId = 0;
  let pendingStats = 0;
  const observations = new Map<string, Promise<z.infer<typeof peerStats>>>();
  const pendingProbes = new Map<string, Promise<boolean>>();
  let closing = false;
  let teardownTimer: NodeJS.Timeout | undefined;
  const teardownTimeout = Promise.withResolvers<Error>();
  let failure: Error | undefined;

  function fail(error: Error, signal: NodeJS.Signals = 'SIGTERM') {
    if (!failure) {
      failure = error;
      for (const request of pending.values()) {
        clearTimeout(request.timer);
        request.reject(failure);
      }
      pending.clear();
    }
    child.kill(signal);
  }

  child.once('error', fail);
  child.stdin.on('error', fail);
  lines.on('error', fail);
  lines.once('close', () => {
    if (!closing || pending.size > 0) {
      fail(new Error('Tunnel manager closed its reply stream'));
    }
  });
  lines.on('line', (line) => {
    try {
      const message = reply.parse(JSON.parse(line));
      const request = pending.get(message.id);
      if (!request) {
        throw new Error('Unexpected reply ID');
      }
      clearTimeout(request.timer);
      if ('error' in message) {
        request.reject(
          Object.assign(
            message.status
              ? createError({ status: message.status, message: message.error })
              : new Error(message.error),
            {
              routingRestart: message.routingRestart,
              syncRequired: message.syncRequired,
              restartOutcome: message.restartOutcome,
              tunnelGone: message.tunnelGone,
            }
          )
        );
      } else {
        request.resolve(message.result);
      }
      pending.delete(message.id);
    } catch {
      fail(new Error('Invalid tunnel manager reply'));
    }
  });

  const exited = new Promise<Error | undefined>((resolve) => {
    child.once('close', (code, signal) => {
      clearTimeout(teardownTimer);
      if (code !== 0) {
        fail(new Error(`Tunnel manager exited (${signal ?? code})`));
      }
      resolve(failure);
    });
  });

  function ensureOpen() {
    if (failure || closing) {
      throw failure ?? new Error('Tunnel manager is closing');
    }
  }

  async function call<T>(
    method: string,
    params: Record<string, unknown>,
    schema: z.ZodType<T>
  ) {
    ensureOpen();
    const id = ++lastId;
    const request = Promise.withResolvers<T>();
    pending.set(id, {
      resolve: (result) => request.resolve(schema.parse(result)),
      reject: request.reject,
      timer: setTimeout(
        () => fail(new Error(`Tunnel manager request timed out (${method})`)),
        requestTimeoutMs
      ).unref(),
    });
    child.stdin.write(JSON.stringify({ id, method, params }) + '\n');
    return request.promise;
  }

  function changePeers<T>(
    method: string,
    params: Record<string, unknown> & { name: string },
    schema: z.ZodType<T>
  ) {
    return call(method, params, schema).finally(() => {
      // Failed operations can also change the peer set. Recovery may remove
      // a previous generation under a different interface name.
      if (method === 'tunnel.recover' || method === 'tunnel.prepare') {
        observations.clear();
      } else {
        observations.delete(params.name);
      }
    });
  }

  return {
    exited,
    ping() {
      return call('ping', {}, z.literal('pong'));
    },
    async ready(name: string) {
      ensureOpen();
      const active = pendingProbes.get(name);
      if (active) {
        return active;
      }
      if (pendingProbes.size >= maxPendingReads) {
        throw createError({ status: 503, message: 'Tunnel manager is busy' });
      }
      const probe = call('tunnel.ready', { name }, z.boolean()).finally(() => {
        pendingProbes.delete(name);
      });
      pendingProbes.set(name, probe);
      return probe;
    },
    async peerStats(name: string, mode: 'observe' | 'fresh' = 'observe') {
      ensureOpen();
      const active = observations.get(name);
      if (mode === 'observe' && active) {
        return active;
      }
      if (pendingStats >= maxPendingReads) {
        throw createError({ status: 503, message: 'Tunnel manager is busy' });
      }
      pendingStats++;
      const read = call('tunnel.peerStats', { name }, peerStats).finally(() => {
        pendingStats--;
        if (observations.get(name) === read) {
          observations.delete(name);
        }
      });
      observations.set(name, read);
      return read;
    },
    prepareReplacement(
      settings: Settings & { addressPlan?: string },
      replyFamilies: string[],
      replacementClients: Settings['clients'] | undefined,
      manualRestart: boolean
    ) {
      return changePeers(
        'tunnel.prepare',
        {
          ...settings,
          warm: true,
          replyFamilies,
          replacementClients,
          manualRestart,
        },
        z.string()
      );
    },
    startedPlan(name: string) {
      return call(
        'tunnel.startedPlan',
        { name },
        z.object({ addressPlan: z.string(), managed: z.boolean() }).nullable()
      );
    },
    checkStart(
      settings: Settings & { addressPlan?: string },
      replyFamilies: string[]
    ) {
      return call(
        'tunnel.prepare',
        { ...settings, replyFamilies, resolveEndpoints: true },
        z.string().min(1)
      );
    },
    startTunnel(
      settings: Settings & { addressPlan?: string; ticket?: string }
    ) {
      const { name, kind, ticket } = settings;
      return changePeers(
        'tunnel.start',
        ticket ? { name, kind, ticket } : settings,
        interfaceStatus
      );
    },
    applyTunnel(settings: Settings) {
      return changePeers(
        'tunnel.apply',
        settings,
        z.union([z.literal(true), z.object({ restartReason: z.string() })])
      );
    },
    maintainRoutes(name: string) {
      return call('tunnel.maintainRoutes', { name }, z.literal(true));
    },
    reconcileAccess({
      settings,
      exportFields,
    }: ReturnType<typeof peerAccessSettings>) {
      return changePeers(
        'tunnel.reconcileAccess',
        { ...settings, exportFields },
        z.literal(true)
      );
    },
    saveHeldConfig(settings: Settings) {
      return call('tunnel.saveHeldConfig', settings, z.literal(true));
    },
    recover(name: string, manualRestart = false) {
      return changePeers(
        'tunnel.recover',
        { name, manualRestart },
        z.literal(true)
      );
    },
    check(
      name: string,
      options: {
        filterTables?: boolean;
        disableIpv6?: boolean;
        replyFamilies?: string[];
        device?: Pick<Settings['device'], 'amnezia'>;
        mtu?: Settings['mtu'];
        clients?: Pick<
          Settings['clients'][number],
          'publicKey' | 'serverEndpoint'
        >[];
      }
    ) {
      return call('tunnel.check', { name, ...options }, z.literal(true));
    },
    async close() {
      if (!closing) {
        closing = true;
        // Go gives teardown eight seconds. Leave time to report its outcome.
        teardownTimer = setTimeout(() => {
          const error = new Error(
            'Tunnel manager teardown timed out. Cleanup is incomplete.'
          );
          fail(error, 'SIGKILL');
          teardownTimeout.resolve(error);
        }, 10_000).unref();
        child.stdin.end();
      }
      const error = await Promise.race([exited, teardownTimeout.promise]);
      if (error) {
        throw error;
      }
    },
  };
}
