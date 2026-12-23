import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';

import { createError } from 'nuxt/server';
import { z } from 'zod';

import type { tunnelSettings } from './tunnelSettings';

type SavedSettings = ReturnType<typeof tunnelSettings>;
export type PeerGrant = SavedSettings['clients'][number] & {
  previousPublicKeys?: string[];
};
type AddressChange = Pick<PeerGrant, 'id'> &
  Partial<Pick<PeerGrant, 'ipv4Address' | 'ipv6Address'>>;
type Settings = Omit<SavedSettings, 'clients'> & { clients: PeerGrant[] };
const intent = z.enum(['boot', 'save', 'revoke', 'restart', 'maintain']);
export type Intent = z.infer<typeof intent>;
export type Manager = ReturnType<typeof startTunnelManager>;

// Bound each read method independently so polling cannot exhaust health probes.
const maxPendingReads = 8;
// Lifecycle calls can include administrator hooks. Allow time for them to finish.
const requestTimeoutMs = 5 * 60 * 1000;

const id = z.int().positive();
const fingerprint = z.string().regex(/^[a-f0-9]{64}$/);
const restartCause = z.enum(['routing', 'transport']);
const terminal = z.strictObject({
  scope: z.enum(['startup', 'live', 'access', 'routes', 'idle']),
  state: z.enum([
    'held',
    'repair',
    'starting',
    'unpublished',
    'previous',
    'updated',
    'published',
  ]),
  network: z
    .strictObject({
      port: id,
      device: z.string(),
      ipv4Cidr: z.string(),
      ipv6Cidr: z.string(),
    })
    .optional(),
  rejection: z.enum(['network', 'serving', ...restartCause.options]).optional(),
  pending: z.array(restartCause).optional(),
  restartReason: z.string().optional(),
  pendingRoutes: z.string().optional(),
});
const lifecycleOutcome = z.object({
  terminal: terminal.optional(),
  operation: z.enum([
    'prepare',
    'activate',
    'start',
    'apply',
    'rebuild',
    'access',
    'recover',
    'idle',
    'routes',
    'reconcile',
  ]),
  generation: z.enum(['retained', 'restored', 'started', 'absent', 'unknown']),
  ready: z.boolean(),
  accessConfirmed: z.boolean(),
  accessProof: z
    .strictObject({ kind: z.enum(['removed', 'peers']), fingerprint })
    .optional(),
  syncPending: z.boolean(),
  restartRequired: z.boolean(),
  restartCause: restartCause.optional(),
  stagedOnly: z.boolean().optional(),
  restorePending: z.boolean().optional(),
  inspectionHold: z.boolean(),
  next: z.enum(['routes', 'sync', 'rebuild', 'recover', 'hold']),
});
export type LifecycleOutcome = z.infer<typeof lifecycleOutcome>;
// Reject contradictory evidence before accepting a serving baseline or
// consuming an access proof. A held or absent link can still prove removal.
export const terminalOutcome = lifecycleOutcome
  .extend({ terminal })
  .refine((outcome) => {
    const { scope, state } = outcome.terminal;
    const serving =
      state === 'previous' || state === 'updated' || state === 'published';
    return (
      outcome.inspectionHold === (state === 'held') &&
      outcome.inspectionHold === (outcome.next === 'hold') &&
      (!outcome.ready ||
        (serving &&
          outcome.generation !== 'absent' &&
          outcome.generation !== 'unknown')) &&
      (state !== 'updated' || scope === 'live') &&
      (state !== 'published' || scope === 'startup' || scope === 'live') &&
      (!outcome.accessProof ||
        (outcome.accessConfirmed &&
          outcome.generation !== 'unknown' &&
          scope !== 'idle' &&
          scope !== 'routes'))
    );
  }, 'Inconsistent terminal lifecycle report');
export type TerminalOutcome = z.infer<typeof terminalOutcome>;
const intentOutcome = lifecycleOutcome.extend({ intent });
const reply = z.union([
  z.strictObject({ id, result: z.json(), outcome: intentOutcome.optional() }),
  z.strictObject({
    id,
    error: z.string(),
    outcome: intentOutcome.optional(),
    status: z.int().optional(),
  }),
]);
const token = z.string().min(1);
type Proposal = Omit<Settings, 'name'> & {
  fingerprint: string;
  publishedFingerprint?: string;
};
// Live data cannot authorize an allocation or publish a generation.
type LiveSettings = Omit<Settings, 'name'> & {
  fingerprint?: never;
  publishedFingerprint?: never;
  addressPlan?: never;
  addressChanges?: never;
  token?: never;
  publication?: never;
};
export type DataResponse = { token: string } & (
  | { cold: Proposal }
  | { replacement: Proposal & { addressChanges?: AddressChange[] } }
  | { serving: LiveSettings }
  | { grants: LiveSettings }
  | { operation: 'start' | 'activate'; snapshot: string }
  | {
      operation: 'start' | 'activate' | 'recover';
      publication: { addressPlan: string; status: 'committed' | 'stale' };
    }
  | {
      operation?: 'start' | 'activate' | 'recover';
      failure: string;
      invalid?: boolean;
    }
);
export type Command = { intent: Intent } & (
  { resume: DataResponse } | { revokedKeys?: string[]; unchanged?: boolean }
);
const publicationRequest = z.strictObject({
  kind: z.literal('publish'),
  token,
  addressPlan: fingerprint,
});
const interfaceStatus = z.strictObject({
  request: z.discriminatedUnion('kind', [
    z.strictObject({ kind: z.literal('confirm'), token }),
    publicationRequest,
  ]),
  name: z.string(),
  kind: z.string(),
  up: z.boolean(),
  owned: z.boolean(),
  addressPlan: fingerprint.optional(),
});
const reconcileReply = z.object({
  result: z.union([
    z.literal(true),
    z.strictObject({
      kind: z.enum([
        'cold',
        'replacement',
        'serving',
        'grants',
        'rebuild',
        'held',
        'snapshot',
      ]),
      token,
    }),
    publicationRequest
      .extend({ publishedFingerprint: fingerprint.optional() })
      .refine((p) => p.publishedFingerprint !== p.addressPlan),
    interfaceStatus,
  ]),
  outcome: lifecycleOutcome,
});
export type ReconcileReply = z.infer<typeof reconcileReply>;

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

// Only coalesce reads from the same generation. Invalidated requests
// still count toward the limit until their own replies arrive.
function pendingReads<T>() {
  const active = new Map<string, Promise<T>>();
  let count = 0;
  return {
    clear: () => active.clear(),
    read(name: string, start: () => Promise<T>) {
      const current = active.get(name);
      if (current) {
        return current;
      }
      if (count >= maxPendingReads) {
        throw createError({ status: 503, message: 'Tunnel manager is busy' });
      }
      const request = start().finally(() => {
        count--;
        if (active.get(name) === request) {
          active.delete(name);
        }
      });
      count++;
      active.set(name, request);
      return request;
    },
  };
}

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
      intent?: Intent;
      resolve: (result: unknown, outcome?: LifecycleOutcome) => void;
      reject: (reason: Error) => void;
      timer: NodeJS.Timeout;
    }
  >();
  let lastId = 0;
  const observations = pendingReads<z.infer<typeof peerStats>>();
  const pendingProbes = pendingReads<boolean>();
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
      if (request.intent !== message.outcome?.intent) {
        throw new Error('Unexpected lifecycle outcome');
      }
      // EOF cancels queued intents before Go runs the controller. Reject
      // those requests without publishing evidence or interrupting cleanup.
      if (
        closing &&
        'error' in message &&
        message.status === 503 &&
        message.outcome?.operation === 'reconcile' &&
        message.outcome.generation === 'unknown' &&
        !message.outcome.terminal
      ) {
        pending.delete(message.id);
        request.reject(createError({ status: 503, message: message.error }));
        return;
      }
      if (
        request.intent &&
        !!message.outcome?.terminal !==
          ('error' in message || message.result === true)
      ) {
        throw new Error('Unexpected terminal lifecycle report');
      }
      clearTimeout(request.timer);
      if ('error' in message) {
        request.reject(
          Object.assign(
            message.status
              ? createError({ status: message.status, message: message.error })
              : new Error(message.error),
            { outcome: message.outcome }
          )
        );
      } else {
        request.resolve(message.result, message.outcome);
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

  function invalidateReads() {
    // Recovery can retire a link under an earlier interface name.
    observations.clear();
    pendingProbes.clear();
  }

  function ensureOpen() {
    if (failure || closing) {
      throw failure ?? new Error('Tunnel manager is closing');
    }
  }

  async function call<T>(
    method: string,
    params: Record<string, unknown>,
    schema: z.ZodType<T>,
    intent?: Intent
  ) {
    ensureOpen();
    const id = ++lastId;
    const request = Promise.withResolvers<T>();
    pending.set(id, {
      intent,
      resolve: (result, outcome) =>
        request.resolve(schema.parse(intent ? { result, outcome } : result)),
      reject: request.reject,
      timer: setTimeout(
        () => fail(new Error(`Tunnel manager request timed out (${method})`)),
        requestTimeoutMs
      ).unref(),
    });
    child.stdin.write(JSON.stringify({ id, method, params }) + '\n');
    return request.promise;
  }

  return {
    exited,
    async ready(name: string) {
      ensureOpen();
      return pendingProbes.read(name, () =>
        call('tunnel.ready', { name }, z.boolean())
      );
    },
    async peerStats(name: string) {
      ensureOpen();
      return observations.read(name, () =>
        call('tunnel.peerStats', { name }, peerStats)
      );
    },
    verifyPublication(name: string, token: string, addressPlan: string) {
      return call(
        'tunnel.verifyPublication',
        { name, token },
        z.literal(addressPlan)
      );
    },
    exchange(name: string, command: Command) {
      // Neither join pre-change reads during the exchange nor reuse
      // observations of the intermediate state after it settles.
      invalidateReads();
      return call(
        'tunnel.reconcile',
        { name, ...command },
        reconcileReply,
        command.intent
      ).finally(invalidateReads);
    },
    check(
      name: string,
      options: {
        filterTables?: boolean;
        disableIpv6?: boolean;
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
        // Keep reply IDs registered. Only the teardown deadline applies now.
        for (const request of pending.values()) {
          clearTimeout(request.timer);
        }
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
