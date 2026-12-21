import { createHash } from 'node:crypto';
import { isDeepStrictEqual } from 'node:util';

import { createError } from 'nuxt/server';
import { createDebug } from 'obug';

import { PeerAccess, type PeerIdentity, type Revocation } from './peerAccess';
import { isExpired, type Actor } from './policies';
import { renumberClients, replacementAddresses } from './subnets';
import { startTunnelManager, type Manager } from './tunnelManager';
import {
  InvalidSnapshot,
  reconcileTunnel,
  type Snapshots,
} from './tunnelReconcile';
import { afterOutcome, stagedSettings, type TunnelState } from './tunnelState';
import {
  activeClients,
  readSettings,
  tunnelSettings,
  peerAccessSettings,
  type CheckSavedSettings,
  type Saved,
} from './tunnelSettings';
import { savedValidationProblems } from './tunnelValidation';

import { getDatabase, getDatabaseIfReady } from '#db';
import type { DatabaseStore, Repositories } from '#db/store';
import type { InterfaceType } from '#db/repositories/interface/types';
import {
  interfaceCidrSchema,
  type InterfaceCidrUpdateType,
  type InterfaceUpdateType,
} from '#shared/contracts/interface';
import {
  AllowedIpEntrySchema,
  MtuSchema,
  RoutingTableSchema,
} from '#shared/contracts/validation';
import {
  assertSubnetCapacity,
  normalizePrefix,
  normalizeStoredAddress,
} from '#server/utils/ip';
import { wg } from '#server/utils/wgHelper';
import { WG_ENV } from '#server/utils/config';
import { hasPermissions } from '#shared/utils/permissions';

type Host = {
  manager?: Manager;
  committing?: Promise<PeerIdentity[]>;
  state: TunnelState;
  access: PeerAccess;
  failure?: { kind: 'restart' | 'routing'; message: string };
  syncFailure?: string;
  pendingRestart?: string;
  stagedFailure?: {
    settings: ReturnType<typeof stagedSettings>;
    message: string;
  };
  routeMaintenanceError?: string;
  timer?: ReturnType<typeof setTimeout>;
};
const hosts = new WeakMap<DatabaseStore, Host>();
const queueDebug = createDebug('VPN:queue');
const closing = new WeakMap<DatabaseStore, Promise<void>>();
let pending: Promise<unknown> = Promise.resolve();

function changedStagedFields(
  active: ReturnType<typeof stagedSettings>,
  saved: ReturnType<typeof stagedSettings>
) {
  return (Object.keys(active) as (keyof typeof active)[]).filter(
    (field) => active[field] !== saved[field]
  );
}

// A committed edit withdraws the previous proposal even if an independent
// live update fails. Re-entering the same fields starts with a fresh notice.
function forgetReplacedProposal(
  host: Host | undefined,
  saved: Partial<ReturnType<typeof stagedSettings>>
) {
  const prior = host?.stagedFailure?.settings;
  if (
    host &&
    prior &&
    changedStagedFields(prior, { ...prior, ...saved }).length
  ) {
    delete host.stagedFailure;
  }
}

export function runningSettings(saved: InterfaceType) {
  return { ...saved, ...hosts.get(getDatabase())?.state.current?.network };
}

export function isRepairingSavedSettings() {
  const host = hosts.get(getDatabase());
  // Both saved-data validation and Go's startup checks can leave client
  // addresses awaiting the next cold start's renumbering.
  return host?.state.phase === 'repair' || host?.state.phase === 'starting';
}

export function stageCidrs(cidrs: InterfaceCidrUpdateType) {
  const database = getDatabase();
  return enqueue(async () => {
    await database.transaction(async (tx) => {
      interfaceCidrSchema(!WG_ENV.DISABLE_IPV6).parse(cidrs);
      assertSubnetCapacity(cidrs, await tx.clients.count());
      assertOpen(database);
      await tx.interfaces.update(cidrs);
      assertOpen(database);
    });
    forgetReplacedProposal(hosts.get(database), cidrs);
  });
}

const pendingRemoval = 'Change saved. Live access removal is pending.';

export function interfaceStatus(saved: InterfaceType) {
  const host = hosts.get(getDatabase());
  const failure = host?.failure;
  const active = host?.state.current?.network;
  const pendingFields = active ? changedStagedFields(active, saved) : [];
  const stagedFailure = host?.stagedFailure;
  const stagedReason =
    stagedFailure &&
    pendingFields.length > 0 &&
    !changedStagedFields(stagedFailure.settings, saved).length
      ? stagedFailure.message
      : undefined;
  return {
    pendingFields,
    restartRequired:
      !!failure ||
      (!!host && (!host.state.current || host.state.restartRequired)) ||
      pendingFields.length > 0,
    restartReason: failure?.message ?? stagedReason ?? host?.pendingRestart,
    routingRestartReason:
      failure?.kind === 'routing' ? failure.message : undefined,
    // A restart rejection can leave live work without a separate error.
    syncPending: host?.state.phase === 'serving' && host.state.syncPending,
    syncReason: host?.access.removalPending
      ? [pendingRemoval, host.syncFailure].filter(Boolean).join(' ')
      : (host?.syncFailure ?? host?.routeMaintenanceError),
  };
}

type CommitMode = 'peer' | 'restart' | 'live';

/** Each caller waits for its own update; a failure must not block later updates. */
async function enqueue<T>(
  operation: () => Promise<T>,
  kind?: CommitMode | 'read'
) {
  const database = getDatabase();
  assertOpen(database);
  const result = pending.then(() => {
    if (kind !== 'read') {
      assertOpen(database);
    }
    return operation();
  });
  pending = result.catch(() => {});
  if (kind) {
    queueDebug('Queued %s operation', kind);
  }
  return result;
}

function assertOpen(database: DatabaseStore) {
  if (closing.has(database)) {
    throw new Error('VPN is shutting down');
  }
}

function hostFor(database: DatabaseStore): Host {
  assertOpen(database);
  let host = hosts.get(database);
  if (!host) {
    host = { state: { phase: 'starting' }, access: new PeerAccess() };
    hosts.set(database, host);
  }
  return host;
}

function connection(database: DatabaseStore) {
  const host = hostFor(database);
  if (host.manager) {
    return { host, manager: host.manager };
  }
  clearTimeout(host.timer);
  const manager = startTunnelManager('tunnel-manager');
  host.manager = manager;
  void manager.exited.then((failure) => {
    if (hosts.get(database)?.manager !== manager) {
      return;
    }
    delete host.manager;
    host.failure = {
      kind: 'restart',
      message: failure?.message ?? 'Tunnel manager exited',
    };
    host.state = { phase: 'starting' };
    console.error(
      'Tunnel manager exited. Restarting from saved settings.',
      failure
    );
    host.timer = setTimeout(() => {
      void enqueue(async () => {
        if (hosts.get(database) === host && !host.manager) {
          await reconcile(database);
        }
      }).catch((error) => console.error('VPN recovery failed', error));
    }, 1000);
    host.timer.unref();
  });
  return { host, manager };
}

export async function tunnelReady() {
  const database = getDatabaseIfReady();
  const host = database && hosts.get(database);
  if (!database || !host?.manager || !host.state.current || !host.state.ready) {
    return false;
  }
  const manager = host.manager;
  return (
    (await manager.ready(WG_ENV.WG_INTERFACE).catch(() => false)) &&
    hosts.get(database) === host &&
    host.manager === manager &&
    host.state.ready
  );
}

export async function peerStats(name: string) {
  const manager = hosts.get(getDatabase())?.manager;
  if (!manager) {
    throw new Error('Tunnel manager is unavailable');
  }
  return manager.peerStats(name);
}

function options(): Parameters<typeof tunnelSettings>[1] {
  return {
    enableIpv6: !WG_ENV.DISABLE_IPV6,
    kind: WG_ENV.WG_KIND,
    uiPort: WG_ENV.PORT,
  };
}

function replyFamilies(
  clients: Pick<
    Saved['clients'][number],
    'ipv4Address' | 'ipv6Address' | 'serverAllowedIps'
  >[]
) {
  const families = new Set<string>();
  for (const client of clients) {
    if (!Array.isArray(client.serverAllowedIps)) {
      continue;
    }
    for (const prefix of client.serverAllowedIps) {
      // A corrupt saved site grants no route. It must not block a revocation.
      if (!AllowedIpEntrySchema.safeParse(prefix).success) {
        continue;
      }
      const ipv6 = prefix.includes(':');
      const address = ipv6 ? client.ipv6Address : client.ipv4Address;
      const host = normalizeStoredAddress(address);
      if (
        host &&
        !(ipv6 && WG_ENV.DISABLE_IPV6) &&
        normalizePrefix(prefix) !== host + (ipv6 ? '/128' : '/32')
      ) {
        families.add(ipv6 ? 'IPv6' : 'IPv4');
      }
    }
  }
  return families;
}

async function checkReplies(
  manager: Manager,
  name: string,
  families: Set<string>
) {
  if (!families.size) {
    return;
  }
  try {
    await manager.check(name, { replyFamilies: [...families] });
  } catch (cause) {
    if (cause instanceof Error && 'status' in cause) {
      throw cause;
    }
    throw createError({ status: 422, message: String(cause), cause });
  }
}

// A failed transfer can leave an earlier key assigned to a different
// client in SQLite. A rebuild must not silently activate that assignment.
// An explicit re-enable of the same client is a new grant.
function currentSettings(
  host: Host,
  saved: Saved,
  { now, deferTransfers }: { now?: number; deferTransfers?: boolean } = {}
) {
  const settings = tunnelSettings(saved, options(), now);
  const conflict = host.access.pendingTransfer();
  if (conflict && deferTransfers) {
    // A suspended link cannot prove removal. Restore the serving network
    // without disputed keys, then sync their new grants after verification.
    settings.clients = settings.clients.filter((peer) => !conflict(peer));
    return settings;
  }
  const peer = conflict && settings.clients.find(conflict);
  if (peer) {
    throw createError({
      status: 409,
      message: `Client ${peer.id} uses a key pending removal. Correct the key before retrying.`,
    });
  }
  return settings;
}

function fallbackGrants(
  host: Host,
  saved: Saved,
  current: NonNullable<TunnelState['current']>
) {
  try {
    const conflict = host.access.pendingTransfer();
    return peerAccessSettings(
      {
        ...saved,
        clients: conflict
          ? saved.clients.filter((peer) => !conflict(peer))
          : saved.clients,
        ...current.settings,
        network: {
          ...current.settings.network,
          firewallEnabled: saved.network.firewallEnabled,
        },
      },
      options()
    );
  } catch {
    // Ambiguous keys or an unreadable access policy cannot grant traffic.
    return {
      settings: tunnelSettings(
        {
          ...current.settings,
          clients: [],
          defaultAllowedIps: [],
        },
        options()
      ),
      exportFields: {},
    };
  }
}

async function currentGrants(database: DatabaseStore, host: Host) {
  const saved = await database.transaction(readSettings);
  try {
    return { settings: currentSettings(host, saved), exportFields: {} };
  } catch (error) {
    if (!host.state.current) {
      throw error;
    }
    return fallbackGrants(host, saved, host.state.current);
  }
}

// The journal needs only a fingerprint. The saved rows still contain the
// source addresses, and the allocator visits clients in stable ID order.
function planId(
  saved: Saved,
  changes: ReturnType<typeof replacementAddresses>,
  now = Date.now()
) {
  // Allocation is independent of eligibility. Bind the proposal to both so
  // a clock crossing an expiry invalidates the ticket without any row edit.
  const grants = activeClients(saved.clients, now).map(({ id }) => id);
  return createHash('sha256')
    .update(
      JSON.stringify([options(), snapshotFields(saved), [...changes], grants])
    )
    .digest('hex');
}

async function currentFingerprint(database: DatabaseStore) {
  const saved = await database.transaction(readSettings);
  try {
    return planStartupAddresses(saved).fingerprint;
  } catch {
    // Invalid settings also supersede the checked snapshot.
    return planId(saved, new Map());
  }
}

async function publishStartedPlan(
  database: DatabaseStore,
  manager: Manager,
  name: string,
  {
    token,
    addressPlan,
    publishedFingerprint,
  }: Parameters<Snapshots['publish']>[0]
) {
  function assertActive() {
    assertOpen(database);
    if (hosts.get(database)?.manager !== manager) {
      throw new Error('Tunnel manager exited during address assignment');
    }
  }
  return database.transaction(async (tx) => {
    assertActive();
    const saved = await readSettings(tx);
    assertActive();
    let plan;
    try {
      plan = planStartupAddresses(saved);
    } catch {
      // The saved pools may now be invalid or exhausted. Let ordinary
      // recovery clean up the link and report the settings to repair.
      return;
    }
    const { changes, next } = plan;
    if (!changes.size && plan.fingerprint === publishedFingerprint) {
      // The exact post-commit snapshot is already saved. Never replay UPDATEs.
      return saved;
    }
    if (plan.addressPlan !== addressPlan) {
      return;
    }
    await renumberClients(tx, saved.clients, changes, assertActive);
    // A trigger can rewrite another peer even if every UPDATE affected a row.
    assertSameSnapshot(next, await readSettings(tx));
    assertActive();
    // The device can change while SQLite waits for its writer or runs triggers.
    // The worker still owns this continuation until the commit is acknowledged.
    await manager.verifyPublication(name, token, addressPlan);
    assertActive();
    // Reject inside the transaction so every renumber rolls back together.
    if (planId(next, new Map()) !== plan.publishedFingerprint) {
      throw staleEdit();
    }
    return next;
  });
}

type Intent =
  | { kind: 'boot' | 'restart' | 'maintain' }
  | {
      kind: 'save';
      committed: Saved | undefined;
      transfers?: PeerIdentity[];
      shutdownKeys?: string[];
    }
  | Revocation;

function settingsFor(
  name: string,
  settings: ReturnType<typeof tunnelSettings>
) {
  const { name: savedName, ...data } = settings;
  if (name !== savedName) {
    throw createError({
      status: 409,
      message: 'Tunnel name changed during reconciliation.',
    });
  }
  return data;
}

// The only mutable value here is the snapshot supplied to Go. The terminal
// report decides whether it becomes the serving baseline, including after a
// lost acknowledgement. Never promote it while a command is suspended.
function snapshots(
  database: DatabaseStore,
  host: Host,
  manager: Manager,
  name: string,
  intent: Intent
) {
  const committed = intent.kind === 'save' ? intent.committed : undefined;
  let candidate: Saved | undefined;
  async function proposal() {
    const saved = await database.transaction(readSettings);
    try {
      const { network } = saved;
      if (
        !MtuSchema.safeParse(network.mtu).success ||
        !RoutingTableSchema.safeParse(network.routingTable).success
      ) {
        throw createError({
          status: 422,
          message: 'Correct the saved MTU or routing table in the admin panel.',
        });
      }
      const now = Date.now();
      const { changes, next, ...fingerprints } = planStartupAddresses(
        saved,
        now
      );
      const proposed = currentSettings(host, next, { now });
      candidate = next;
      return {
        saved,
        now,
        changes,
        proposed,
        plan: {
          ...fingerprints,
          replyFamilies: [...savedReplyFamilies(next, now)],
        },
      };
    } catch (error) {
      throw new InvalidSnapshot(error);
    }
  }

  const source: Snapshots = {
    assertOpen: () => assertOpen(database),
    fingerprint: () => currentFingerprint(database),
    async publish(plan) {
      const saved = await publishStartedPlan(database, manager, name, plan);
      if (!saved) {
        return 'stale';
      }
      candidate = saved;
      return 'committed';
    },
    async grants() {
      const { settings, exportFields } = await currentGrants(database, host);
      return { ...settingsFor(name, settings), exportFields };
    },
    async held() {
      const saved = await database.transaction(readSettings);
      return settingsFor(name, tunnelSettings(saved, options()));
    },
    async serving(kind) {
      // Only a live update can reuse rows just committed by this operation.
      const saved =
        candidate ?? committed ?? (await database.transaction(readSettings));
      forgetReplacedProposal(host, saved.network);
      candidate = saved;
      try {
        const deferTransfers = kind === 'rebuild' && intent.kind === 'maintain';
        return settingsFor(
          name,
          currentSettings(host, saved, { deferTransfers })
        );
      } catch (error) {
        throw new InvalidSnapshot(error);
      }
    },
    async cold() {
      const { proposed, plan } = await proposal();
      return { ...settingsFor(name, proposed), ...plan };
    },
    async replacement() {
      const { saved, now, changes, proposed, plan } = await proposal();
      try {
        const current = changes.size
          ? currentSettings(host, saved, { now })
          : proposed;
        return {
          ...settingsFor(name, current),
          ...plan,
          replacementClients: changes.size ? proposed.clients : undefined,
        };
      } catch (error) {
        throw new InvalidSnapshot(error);
      }
    },
  };
  return { source, candidate: () => candidate };
}

async function reconcile(
  database: DatabaseStore,
  intent: Intent = { kind: 'maintain' }
) {
  const host = hostFor(database);
  // A queued edit may reach a replacement worker before the reconnect
  // timer. Retire inherited grants before any unrelated cold recovery.
  if (host.state.phase === 'starting' && host.access.removalPending) {
    if (intent.kind === 'revoke') {
      intent.peers = [...host.access.maintenanceTargets(), ...intent.peers];
    } else if (intent.kind !== 'maintain') {
      try {
        await reconcileOnce(database, { kind: 'maintain' });
      } catch (error) {
        // Only a manual restart can acknowledge an inspection hold or
        // recover a journal inherited from a different network namespace.
        if (intent.kind !== 'restart' || !host.manager) {
          throw error;
        }
      }
      if (host.access.removalPending && intent.kind !== 'restart') {
        throw new Error(pendingRemoval);
      }
    }
  }
  return reconcileOnce(database, intent);
}

async function reconcileOnce(database: DatabaseStore, intent: Intent) {
  const { host, manager } = connection(database);
  const name = WG_ENV.WG_INTERFACE;
  const access = host.access.begin(intent);
  const data = snapshots(database, host, manager, name, intent);
  const completion = await reconcileTunnel(
    manager,
    name,
    {
      intent: intent.kind,
      revokedKeys: access.revokedKeys,
      shutdownKeys: intent.kind === 'save' ? intent.shutdownKeys : undefined,
      unchanged:
        intent.kind === 'save' && !intent.committed && !intent.transfers,
    },
    data.source,
    access
  );
  const { outcome } = completion;
  let { error } = completion;

  if (!outcome || host.manager !== manager) {
    // A disconnected worker cannot confirm a commit or a serving identity.
    if (host.manager === manager) {
      if (host.state.current) {
        host.state.ready = false;
      }
      host.syncFailure = error?.message;
    }
    throw error ?? new Error('Tunnel manager exited during reconciliation');
  }

  const wasHeld = host.state.phase === 'held';
  host.state = afterOutcome(host.state, outcome, data.candidate());
  // Only a terminal report from this session can release a withdrawal.
  // Keep the observed tunnel state even if SQLite cannot save the proof.
  try {
    await access.finish(database.peerWithdrawals, outcome, !error);
  } catch (cause) {
    error ??= new Error('Could not record peer access verification.', {
      cause,
    });
  }
  const { scope, state, pendingRoutes, restartReason } = outcome.terminal;
  if (scope === 'idle') {
    return;
  }
  if (scope === 'routes') {
    if (error) {
      host.routeMaintenanceError = error.message;
      throw error;
    }
    delete host.routeMaintenanceError;
    return;
  }
  const startup = scope === 'startup';
  // Publication resolves the startup failure even when a follow-up live
  // update fails within this same intent.
  if (state === 'published') {
    delete host.failure;
    delete host.stagedFailure;
    delete host.pendingRestart;
  }
  // Withdrawing the last proposed gateway can resolve a routing notice
  // while a separate live change still needs maintenance.
  const withdrawn =
    (scope === 'live' || scope === 'access') &&
    host.state.current &&
    !host.state.restartRequired;
  if (withdrawn) {
    delete host.pendingRestart;
    if (host.failure?.kind === 'routing') {
      delete host.failure;
    }
  }

  if (error) {
    const { message } = error;
    const held = state === 'held';
    // A removal retry can append a transient lookup failure to the hook
    // error. The pending removal has its own notice and lifetime.
    if (
      held &&
      wasHeld &&
      access.revokedKeys?.length &&
      !outcome.accessConfirmed &&
      host.failure
    ) {
      throw error;
    }
    const routing = outcome.restartCause === 'routing' && !held;
    // Startup and live failures have independent lifetimes.
    if (startup || held || routing) {
      host.failure = { kind: routing ? 'routing' : 'restart', message };
    }
    if (scope !== 'startup' && !held) {
      host.syncFailure = message;
    }
    if (startup && host.state.current && !routing) {
      host.stagedFailure = {
        settings: stagedSettings(await database.interfaces.get()),
        message,
      };
      if (outcome.stagedOnly) {
        delete host.failure;
      }
    }
    throw error;
  }
  if (scope === 'access') {
    if (restartReason) {
      host.pendingRestart = restartReason;
    }
    if (!outcome.syncPending) {
      delete host.syncFailure;
    }
    return;
  }
  if (scope === 'live') {
    host.pendingRestart = restartReason;
  }
  if (startup) {
    delete host.stagedFailure;
  }
  if (startup || !host.state.current || !host.state.restartRequired) {
    delete host.failure;
  }
  if (pendingRoutes) {
    host.syncFailure = pendingRoutes;
    throw createError({ status: 409, message: pendingRoutes });
  }
  if (!outcome.syncPending) {
    delete host.syncFailure;
  }
  delete host.routeMaintenanceError;
}

function validationProblems(saved: Saved, now: number) {
  return new Set(
    savedValidationProblems(
      saved,
      activeClients(saved.clients, now),
      WG_ENV.WG_KIND === 'amneziawg',
      !WG_ENV.DISABLE_IPV6
    )
  );
}

function withReplacementAddresses(
  saved: Saved,
  changes: ReturnType<typeof replacementAddresses>
) {
  return changes.size
    ? {
        ...saved,
        clients: saved.clients.map((client) => ({
          ...client,
          ...changes.get(client.id),
        })),
      }
    : saved;
}

function planStartupAddresses(saved: Saved, now = Date.now()) {
  assertSubnetCapacity(saved.network, saved.clients.length);
  const changes = replacementAddresses(saved.clients, saved.network);
  const fingerprint = planId(saved, changes, now);
  const next = withReplacementAddresses(saved, changes);
  return {
    changes,
    next,
    publishedFingerprint: changes.size
      ? planId(next, new Map(), now)
      : undefined,
    fingerprint,
    addressPlan: changes.size ? fingerprint : undefined,
  };
}

function repairState(saved: Saved, now: number) {
  const savedProblems = validationProblems(saved, now);
  let preview = saved;
  try {
    preview = withReplacementAddresses(
      saved,
      replacementAddresses(saved.clients, saved.network)
    );
  } catch {
    // An invalid or exhausted pool cannot supply replacement addresses.
  }
  return {
    preview,
    savedProblems,
    blockers:
      preview === saved ? savedProblems : validationProblems(preview, now),
  };
}

function validateChange(
  saved: Saved,
  previous: ReturnType<typeof repairState> | undefined,
  now: number
) {
  // A recovered generation can request a live sync during this save. Only
  // validation and reply checks may use uncommitted startup addresses.
  let preview = saved;
  if (previous) {
    const next = repairState(saved, now);
    preview = next.preview;
    // Allow an admin to repair a saved address manually while another peer
    // still prevents startup.
    if (
      next.blockers.size &&
      next.blockers.isSubsetOf(previous.blockers) &&
      (next.blockers.size < previous.blockers.size ||
        (next.savedProblems.size < previous.savedProblems.size &&
          next.savedProblems.isSubsetOf(previous.savedProblems)))
    ) {
      return { saved, preview, remainingProblems: [...next.blockers] };
    }
  }
  return { saved, preview, settings: tunnelSettings(preview, options(), now) };
}

function savedReplyFamilies(saved: Saved, now: number) {
  if (!saved.network.firewallEnabled) {
    return new Set<string>();
  }
  return replyFamilies(activeClients(saved.clients, now));
}

export const unchanged = Symbol('unchanged');

function mayReadTunnelErrors(actor: Actor | undefined) {
  return actor === undefined || hasPermissions(actor, 'admin', 'any');
}

function failureStatus(error: unknown) {
  return error instanceof Error &&
    'status' in error &&
    typeof error.status === 'number'
    ? error.status
    : 500;
}

// Database edits have already committed when live synchronization fails.
// Only privileged callers may see the underlying manager diagnostic.
function savedChangeFailure(cause: unknown, detailed: boolean) {
  const reason = detailed
    ? cause instanceof Error
      ? cause.message
      : String(cause)
    : 'The tunnel could not apply the client settings.';
  const error = createError({
    status: failureStatus(cause),
    message: `Change saved. ${reason}`,
    data: { committed: true },
    cause: detailed ? cause : undefined,
  });
  if (detailed && cause instanceof Error && 'outcome' in cause) {
    Object.assign(error, { outcome: cause.outcome });
  }
  return error;
}

// Throwing this request rolls back the preview, releasing the SQLite writer
// before the manager runs the routed-reply checks.
class ReplyCheck extends Error {
  constructor(
    readonly source: Saved,
    readonly proposed: Saved,
    readonly families: Set<string>
  ) {
    super('Check routed replies before committing');
  }
}

// A change must only validate input/authorization and edit the supplied
// repositories. A new reply family runs it again after a rolled-back preview.
// Generate keys and perform other external effects outside this callback.
export function commit<T>(
  change: (tx: Repositories) => Promise<T>,
  mode?: CommitMode,
  actor?: Actor
) {
  let changed = false;
  const allowQueuedRead = mode === undefined;
  let phase: 'validation' | 'change' | 'apply' = 'validation';
  return enqueue(async () => {
    const database = getDatabase();
    let committed: Saved | undefined;
    let remainingProblems: string[] | undefined;
    const host = hosts.get(database);
    let reenabled: PeerIdentity[] = [];
    const edit = async (tx: Repositories, checked?: ReplyCheck) => {
      const now = Date.now();
      const source = await readSettings(tx);
      if (checked) {
        assertSameSnapshot(checked.source, source);
        if (actor) {
          const user = await tx.users.get(actor.id);
          if (!user?.enabled || user.role !== actor.role) {
            throw createError({ status: 403, statusText: 'Permission denied' });
          }
        }
      }
      const previous = isRepairingSavedSettings()
        ? repairState(source, now)
        : undefined;
      const before = savedReplyFamilies(previous?.preview ?? source, now);
      if (!allowQueuedRead || checked) {
        assertOpen(database);
      }
      phase = 'change';
      const value = await change(tx);
      phase = 'validation';
      if (value === unchanged) {
        if (checked) {
          throw staleEdit();
        }
        return value;
      }
      assertOpen(database);
      const next = validateChange(await readSettings(tx), previous, now);
      const added = savedReplyFamilies(next.preview, now).difference(before);
      if (checked) {
        assertSameSnapshot(checked.proposed, next.saved);
        if (!isDeepStrictEqual(checked.families, added)) {
          throw staleEdit();
        }
      } else if (added.size) {
        throw new ReplyCheck(source, next.saved, added);
      }
      if (host?.access.removalPending) {
        reenabled = host.access.regranted(next.saved.clients);
        await tx.peerWithdrawals.clear(reenabled);
      }
      committed = next.saved;
      remainingProblems = next.remainingProblems;
      assertOpen(database);
      return value;
    };
    const result = await database
      .transaction(edit)
      .catch(async (error: unknown) => {
        if (!(error instanceof ReplyCheck)) {
          throw error;
        }
        await checkReplies(
          connection(database).manager,
          error.proposed.network.name,
          error.families
        );
        assertOpen(database);
        return database.transaction((tx) => edit(tx, error));
      });
    changed = result !== unchanged;
    host?.access.release(reenabled);
    if (host && remainingProblems) {
      host.failure = { kind: 'restart', message: remainingProblems.join('. ') };
      return result;
    }
    if (result !== unchanged || hosts.has(database)) {
      phase = 'apply';
      await reconcile(
        database,
        mode === 'restart' ? { kind: 'boot' } : { kind: 'save', committed }
      );
    }
    return result;
  }, mode ?? 'read').catch((error: unknown) => {
    if (changed && phase === 'apply') {
      if (closing.has(getDatabase())) {
        throw shutdownAfterCommit();
      }
      if (actor) {
        throw savedChangeFailure(error, mayReadTunnelErrors(actor));
      }
    }
    // The change callback reports errors for the caller's own input and access.
    // Tunnel validation and synchronization can identify unrelated peers.
    if (phase === 'change' || mayReadTunnelErrors(actor)) {
      throw error;
    }
    const message =
      phase === 'apply'
        ? 'The tunnel could not apply the client settings.'
        : 'The tunnel could not validate the client settings.';
    throw createError({
      status: failureStatus(error),
      message,
    });
  });
}

function shutdownAfterCommit() {
  return createError({
    status: 503,
    message: 'Change saved. VPN shutdown interrupted synchronization.',
    data: { committed: true },
  });
}

export function commitClient<T>(
  actor: Actor,
  change: (tx: Repositories) => Promise<T>
) {
  return commit(change, 'peer', actor);
}

export function commitClientAccess<T>(
  actor: Actor,
  change: (tx: Repositories) => Promise<{ result: T; peers: PeerIdentity[] }>,
  mode: 'peer' | 'revoke'
) {
  if (mode === 'peer') {
    return commitClient(actor, async (tx) => (await change(tx)).result);
  }
  // Removing access must succeed even if a different saved row needs repair.
  return enqueue(async () => {
    const database = getDatabase();
    const { result, peers } = await withdrawalTransaction(database, change);
    await applyRevocation(database, result, peers, actor);
    return result;
  });
}

// Shutdown can begin while COMMIT is in progress. Only this short write
// may delay closing stdin, never a hook, a validation or a queued edit.
async function withdrawalTransaction<T>(
  database: DatabaseStore,
  change: (tx: Repositories) => Promise<{ result: T; peers: PeerIdentity[] }>
) {
  const host = hosts.get(database);
  const committing = Promise.withResolvers<PeerIdentity[]>();
  let committed: PeerIdentity[] = [];
  try {
    const saved = await database.transaction(async (tx) => {
      assertOpen(database);
      const { result, peers } = await change(tx);
      if (!peers.length) {
        return { result, peers };
      }
      const targets = await (host?.access ?? new PeerAccess()).record(
        tx,
        peers
      );
      assertOpen(database);
      if (host) {
        host.committing = committing.promise;
      }
      return { result, peers: targets };
    });
    committed = saved.peers;
    return saved;
  } finally {
    committing.resolve(committed);
    if (host) {
      delete host.committing;
    }
  }
}

async function applyRevocation<T>(
  database: DatabaseStore,
  result: T,
  peers: PeerIdentity[],
  actor?: Actor
) {
  const revocation: Revocation = { kind: 'revoke', peers, confirmed: false };
  try {
    await reconcile(database, revocation);
    if (!revocation.confirmed) {
      throw new Error('Could not verify the live peer set.');
    }
  } catch (cause) {
    if (revocation.confirmed) {
      return;
    }
    hosts.get(database)?.access.defer(peers);
    const detailed = mayReadTunnelErrors(actor);
    throw createError({
      status: 503,
      message: detailed
        ? `${pendingRemoval} ${cause instanceof Error ? cause.message : String(cause)}`
        : pendingRemoval,
      data: { committed: true, result },
      cause: detailed ? cause : undefined,
    });
  }
}

function snapshotFields(saved: Saved) {
  const fields = ({
    createdAt: _created,
    updatedAt: _updated,
    ...settings
  }: Saved['network'] | Saved['hooks']) => settings;
  return {
    network: fields(saved.network),
    hooks: fields(saved.hooks),
    clients: saved.clients,
    defaultAllowedIps: saved.defaultAllowedIps,
  };
}

function staleEdit() {
  return createError({
    status: 409,
    message: 'Tunnel settings changed during validation. Retry the save.',
  });
}

function assertSameSnapshot(checked: Saved, current: Saved) {
  if (!isDeepStrictEqual(snapshotFields(checked), snapshotFields(current))) {
    throw staleEdit();
  }
}

export function commitInterface(
  update: InterfaceUpdateType,
  checkSaved?: CheckSavedSettings
) {
  return enqueue(async () => {
    const database = getDatabase();
    const now = Date.now();
    const readSnapshot = (tx: Repositories) =>
      readSettings(tx, update.firewallEnabled);
    const snapshot = await database.transaction(readSnapshot);
    const previous = snapshot.network.firewallEnabled
      ? snapshot
      : { ...snapshot, defaultAllowedIps: [] };
    await checkSaved?.(previous.network);
    const repair = isRepairingSavedSettings()
      ? repairState(previous, now)
      : undefined;
    const next = validateChange(
      {
        ...previous,
        network: { ...previous.network, ...update },
        defaultAllowedIps: update.firewallEnabled
          ? snapshot.defaultAllowedIps
          : [],
      },
      repair,
      now
    );

    // Both endpoint DNS and firewall probes may take seconds. Keep the saved
    // interface visible and release SQLite until all host checks have passed.
    const check = next.settings && amneziaCheck(next.settings);
    if (check) {
      await connection(database).manager.check(check.name, check.options);
    }
    if (next.saved.network.firewallEnabled) {
      const { manager } = connection(database);
      const name = next.saved.network.name;
      await manager.check(name, {
        filterTables: true,
        disableIpv6: WG_ENV.DISABLE_IPV6,
      });
      const added = savedReplyFamilies(next.preview, now).difference(
        savedReplyFamilies(repair?.preview ?? previous, now)
      );
      await checkReplies(manager, name, added);
    }

    await database.transaction(async (tx) => {
      assertSameSnapshot(snapshot, await readSnapshot(tx));
      assertOpen(database);
      await tx.interfaces.update(update);
      assertOpen(database);
    });
    const host = hosts.get(database);
    if (host && next.remainingProblems) {
      host.failure = {
        kind: 'restart',
        message: next.remainingProblems.join('. '),
      };
      return;
    }
    try {
      await reconcile(database, { kind: 'save', committed: next.saved });
    } catch (cause) {
      if (closing.has(database)) {
        throw shutdownAfterCommit();
      }
      throw savedChangeFailure(cause, true);
    }
  });
}

function amneziaCheck(settings: ReturnType<typeof tunnelSettings>) {
  const { name, device, clients, mtu } = settings;
  if (device.amnezia) {
    return {
      name,
      options: {
        device: { amnezia: device.amnezia },
        mtu,
        clients: clients.map(({ publicKey, serverEndpoint }) => ({
          publicKey,
          serverEndpoint,
        })),
      },
    };
  }
}

export function maintain(run: 'startup' | 'scheduled' = 'scheduled') {
  return enqueue(async () => {
    const database = getDatabase();
    const { result: expired, peers } = await withdrawalTransaction(
      database,
      async (tx) => {
        const clients = await tx.clients.getAll();
        assertOpen(database);
        const timestamp = Date.now();
        const expired = clients.filter(
          (client) => client.enabled && isExpired(client.expiresAt, timestamp)
        );
        if (expired.length) {
          await tx.clients.setEnabled(
            expired.map((client) => client.id),
            false
          );
          assertOpen(database);
        }
        for (const client of clients) {
          if (
            client.oneTimeLink &&
            isExpired(client.oneTimeLink.expiresAt, timestamp)
          ) {
            await tx.oneTimeLinks.delete(client.id);
            assertOpen(database);
          }
        }
        return { result: expired, peers: expired };
      }
    );
    const host = hosts.get(database);
    if (expired.length) {
      const transfers =
        host?.manager &&
        host.state.current &&
        host.access.transferCandidates(expired);
      if (transfers) {
        try {
          // Tell the serving worker what teardown must exclude before the
          // grant read. Only a verified transfer can narrow the withdrawal.
          await reconcile(database, {
            kind: 'save',
            committed: undefined,
            transfers,
            shutdownKeys: peers.map(({ publicKey }) => publicKey),
          });
        } catch {
          // An unconfirmed transfer still requires every historical key
          // in the withdrawal below, even when the sync itself failed.
        }
      }
      const targets = host?.access.maintenanceTargets(expired) ?? peers;
      await applyRevocation(database, expired.length, targets);
    } else if (host && run === 'scheduled') {
      // Boot already reconciled the tunnel. Sweep expiries immediately,
      // but leave a second attempt to the timer or an explicit restart.
      await reconcile(database);
    }
  });
}

export function restart() {
  return enqueue(() => reconcile(getDatabase(), { kind: 'restart' }));
}

export function start() {
  return enqueue(async () => {
    const database = getDatabase();
    const { interfaces } = database;
    let network = await interfaces.get();
    if (
      network.privateKey === '---default---' &&
      network.publicKey === '---default---'
    ) {
      await interfaces.update(await wg.generateKeyPair());
      network = await interfaces.get();
    }
    // The migration seeded all four headers with zero. A single zero is a
    // valid header on modern AmneziaWG devices.
    if (
      [network.h1, network.h2, network.h3, network.h4].every((h) => h === '0')
    ) {
      const headers = new Set<number>();
      while (headers.size < 4) {
        headers.add(Math.floor(Math.random() * 2147483642) + 5);
      }
      const [h1, h2, h3, h4] = [...headers].map(String);
      await interfaces.update({
        h1: h1!,
        h2: h2!,
        h3: h3!,
        h4: h4!,
      });
    }
    // Load before requesting any grants. A recovered worker can retire the
    // previous generation and prove removal without reading a cold snapshot.
    const pending = await database.peerWithdrawals.list();
    if (pending.length) {
      hostFor(database).access.defer(pending);
    }
    try {
      await reconcile(database, { kind: 'boot' });
    } catch (error) {
      // Keep the admin panel available for a saved configuration or hook repair.
      console.error('Could not start the VPN from saved settings', error);
    }
  });
}

async function closeManager(host?: Host) {
  const manager = host?.manager;
  if (!manager) {
    return;
  }
  if (host.committing) {
    const peers = await host.committing;
    if (peers.length) {
      // The queue is closed. Give Go the committed keys for PreDown,
      // leaving SQLite pending until a future session supplies proof.
      void manager
        .exchange(WG_ENV.WG_INTERFACE, {
          intent: 'revoke',
          revokedKeys: peers.map(({ publicKey }) => publicKey),
        })
        .catch(() => {});
    }
  }
  await manager.close();
}

export function stop(httpDrained?: Promise<void>) {
  const database = getDatabase();
  const stopping = closing.get(database);
  if (stopping) {
    return stopping;
  }
  const host = hosts.get(database);
  hosts.delete(database);
  clearTimeout(host?.timer);
  // EOF cancels active hooks in Go. Waiting for the queue first deadlocks
  // shutdown when the operation at its head is waiting for one of them.
  const stopped = closeManager(host)
    .finally(() => pending)
    // A request already accepted by Nitro may still try to open a manager.
    .finally(() => httpDrained)
    .finally(() => closing.delete(database));
  closing.set(database, stopped);
  return stopped;
}
