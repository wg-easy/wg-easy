import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';

import { createError } from 'nuxt/server';
import { z } from 'zod';

import type { peerAccessSettings, tunnelSettings } from './tunnelSettings';

type Settings = ReturnType<typeof tunnelSettings>;
export type Manager = ReturnType<typeof startTunnelManager>;

const checkedEndpoints = z
  .record(z.string(), z.object({ endpoint: z.string(), address: z.string() }))
  .nullable();

// Leave the command pipe available to lifecycle operations when device reads stall.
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
    rebuildRequired: z.boolean().optional(),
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
    // Let Nitro close stdin after draining requests on container shutdown.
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
  let pendingReads = 0;
  let closing = false;
  let failure: Error | undefined;

  function fail(error: Error) {
    if (failure) {
      return;
    }
    failure = error;
    for (const request of pending.values()) {
      clearTimeout(request.timer);
      request.reject(failure);
    }
    pending.clear();
    child.kill();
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
              rebuildRequired: message.rebuildRequired,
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
      if (code !== 0) {
        fail(new Error(`Tunnel manager exited (${signal ?? code})`));
      }
      resolve(failure);
    });
  });

  async function call<T>(
    method: string,
    params: Record<string, unknown>,
    schema: z.ZodType<T>
  ) {
    if (failure || closing) {
      throw failure ?? new Error('Tunnel manager is closing');
    }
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

  async function read<T>(method: string, name: string, schema: z.ZodType<T>) {
    if (pendingReads >= maxPendingReads) {
      throw createError({ status: 503, message: 'Tunnel manager is busy' });
    }
    pendingReads++;
    try {
      return await call(method, { name }, schema);
    } finally {
      pendingReads--;
    }
  }

  return {
    exited,
    ping() {
      return call('ping', {}, z.literal('pong'));
    },
    ready(name: string) {
      return read('tunnel.ready', name, z.boolean());
    },
    peerStats(name: string) {
      return read('tunnel.peerStats', name, peerStats);
    },
    prepareRestart(
      settings: Settings,
      replyFamilies: string[],
      replacementClients?: Settings['clients']
    ) {
      return call(
        'tunnel.prepareRestart',
        { ...settings, replyFamilies, replacementClients },
        checkedEndpoints
      );
    },
    startTunnel(
      settings: Settings & {
        checkedEndpoints?: z.infer<typeof checkedEndpoints>;
      }
    ) {
      return call('tunnel.start', settings, interfaceStatus);
    },
    applyTunnel(settings: Settings) {
      return call('tunnel.apply', settings, z.literal(true));
    },
    reconcileAccess({
      settings,
      exportFields,
    }: ReturnType<typeof peerAccessSettings>) {
      return call(
        'tunnel.reconcileAccess',
        { ...settings, exportFields },
        z.literal(true)
      );
    },
    saveHeldConfig(settings: Settings) {
      return call('tunnel.saveHeldConfig', settings, z.literal(true));
    },
    recover(name: string, manualRestart = false) {
      return call('tunnel.recover', { name, manualRestart }, z.literal(true));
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
        child.stdin.end();
      }
      const error = await exited;
      if (error) {
        throw error;
      }
    },
  };
}
