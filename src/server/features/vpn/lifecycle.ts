import { createHash } from 'node:crypto';
import { isDeepStrictEqual } from 'node:util';

import { createError } from 'nuxt/server';

import { isExpired, type Actor } from './policies';
import { renumberClients, replacementAddresses } from './subnets';
import {
  startTunnelManager,
  type Manager,
  type LifecycleOutcome,
  type Command,
  type DataResponse,
  type ReconcileReply,
} from './tunnelManager';
import {
  afterOutcome,
  errorOutcome,
  failedTransition,
  serving,
  stagedSettings,
  type TunnelState,
} from './tunnelState';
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

type PeerIdentity = Pick<Saved['clients'][number], 'id' | 'publicKey'>;
type Host = {
  manager?: Manager;
  state: TunnelState;
  requestedKeys?: Map<number, string>;
  previousKeys?: Map<number, Set<string>>;
  // Deleted clients can no longer be reconstructed from a later SQLite read.
  pendingRemovals?: Map<number, PeerIdentity>;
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
    syncReason:
      host?.syncFailure ??
      (host?.pendingRemovals?.size
        ? pendingRemoval
        : host?.routeMaintenanceError),
  };
}

/** Each caller waits for its own update; a failure must not block later updates. */
async function enqueue<T>(
  operation: () => Promise<T>,
  allowQueuedRead = false
) {
  const database = getDatabase();
  assertOpen(database);
  const result = pending.then(() => {
    if (!allowQueuedRead) {
      assertOpen(database);
    }
    return operation();
  });
  pending = result.catch(() => {});
  return result;
}

function assertOpen(database: DatabaseStore) {
  if (closing.has(database)) {
    throw new Error('VPN is shutting down');
  }
}

function connection(database: DatabaseStore) {
  assertOpen(database);
  const host: Host = hosts.get(database) ?? { state: { phase: 'starting' } };
  if (host.manager) {
    return { host, manager: host.manager };
  }
  clearTimeout(host.timer);
  const manager = startTunnelManager('tunnel-manager');
  host.manager = manager;
  hosts.set(database, host);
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
  if (!host?.state.current || !host.state.ready) {
    return false;
  }
  const manager = host.manager;
  return (
    (await manager?.ready(WG_ENV.WG_INTERFACE).catch(() => false)) ?? false
  );
}

export function peerStats(name: string) {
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

async function requiredReplyFamilies(tx: Repositories, now: number) {
  if (!(await tx.interfaces.get()).firewallEnabled) {
    return new Set<string>();
  }
  const routes = await tx.clients.getEnabledRoutes();
  return replyFamilies(
    routes.filter((peer) => !isExpired(peer.expiresAt, now))
  );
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

function peerKeys(host: Host | undefined, { id, publicKey }: PeerIdentity) {
  const requested = host?.requestedKeys?.get(id);
  return [
    canonicalPeerKey(publicKey),
    ...(requested ? [requested] : []),
    ...(host?.previousKeys?.get(id) ?? []),
  ];
}

// A failed transfer can leave an earlier key assigned to a different
// client in SQLite. A rebuild must not silently activate that assignment.
// An explicit re-enable of the same client is a new grant.
function currentSettings(host: Host, saved: Saved, now?: number) {
  const settings = tunnelSettings(saved, options(), now);
  const conflict = pendingTransfer(host);
  const peer = conflict && settings.clients.find(conflict);
  if (peer) {
    throw createError({
      status: 409,
      message: `Client ${peer.id} uses a key pending removal. Correct the key before retrying.`,
    });
  }
  return settings;
}

function pendingTransfer(host: Host) {
  if (!host.pendingRemovals?.size) {
    return;
  }
  const keys = new Map<string, number>();
  for (const peer of host.pendingRemovals.values()) {
    for (const key of peerKeys(host, peer)) {
      keys.set(key, peer.id);
    }
  }
  return ({ id, publicKey }: PeerIdentity) => {
    const owner = keys.get(canonicalPeerKey(publicKey));
    return owner !== undefined && owner !== id;
  };
}

function fallbackGrants(
  host: Host,
  saved: Saved,
  current: NonNullable<TunnelState['current']>
) {
  try {
    const conflict = pendingTransfer(host);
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
  const saved = await database.transaction((tx) => readSettings(tx));
  try {
    return { settings: currentSettings(host, saved), exportFields: {} };
  } catch (error) {
    if (!host.state.current) {
      throw error;
    }
    return fallbackGrants(host, saved, host.state.current);
  }
}

function setServing(
  host: Host,
  saved: Saved,
  outcome: Parameters<typeof serving>[1]
) {
  delete host.pendingRestart;
  host.state = serving(saved, outcome);
}

// The journal needs only a fingerprint. The saved rows still contain the
// source addresses, and the allocator visits clients in stable ID order.
function planId(
  saved: Saved,
  changes: ReturnType<typeof replacementAddresses>
) {
  return createHash('sha256')
    .update(JSON.stringify([options(), snapshotFields(saved), [...changes]]))
    .digest('hex');
}

async function currentFingerprint(database: DatabaseStore) {
  const saved = await database.transaction((tx) => readSettings(tx));
  try {
    return planStartupAddresses(saved).fingerprint;
  } catch {
    // Invalid settings also supersede the checked snapshot.
    return planId(saved, new Map());
  }
}

function publishStartedPlan(
  database: DatabaseStore,
  manager: Manager,
  id: string,
  publishedFingerprint?: string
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
    if (plan.id !== id) {
      return;
    }
    await renumberClients(tx, saved.clients, changes, assertActive);
    // A trigger can rewrite another peer even if every UPDATE affected a row.
    assertSameSnapshot(next, await readSettings(tx));
    assertActive();
    return next;
  });
}

// A known removal survives a later error applying unrelated settings.
type Revocation = { kind: 'revoke'; revokedKeys: string[]; confirmed: boolean };
type Intent =
  | { kind: 'boot' | 'restart' | 'maintain' }
  | { kind: 'save'; committed: Saved | undefined }
  | Revocation;

type Request = Exclude<
  ReconcileReply['result'],
  true | { restartReason: string }
>;
type Snapshot = {
  proposed?: Saved;
  addressPlan?: string;
  published?: Saved;
  live?: Saved;
  pendingRoutes?: string;
  validation?: unknown;
};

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

// Keep SQLite transactions local to each answer. In particular neither an
// address assignment nor a grant read spans the next host operation.
async function answer(
  database: DatabaseStore,
  host: Host,
  manager: Manager,
  name: string,
  request: Request,
  outcome: LifecycleOutcome,
  snapshot: Snapshot,
  committed?: Saved
): Promise<DataResponse> {
  if ('request' in request) {
    const link = request;
    const { operation } = outcome;
    const { token } = link.request;
    if (
      (operation !== 'activate' && operation !== 'start') ||
      outcome.generation !== 'started' ||
      !outcome.ready ||
      !outcome.accessConfirmed ||
      !snapshot.proposed ||
      link.addressPlan !== snapshot.addressPlan ||
      (link.request.kind === 'publish'
        ? link.request.addressPlan !== snapshot.addressPlan
        : !!snapshot.addressPlan) ||
      link.name !== name ||
      link.kind !== WG_ENV.WG_KIND ||
      !link.owned ||
      !link.up
    ) {
      throw createError({
        status: 409,
        message: 'Could not verify the newly started tunnel.',
      });
    }
    snapshot.pendingRoutes = link.pendingRoutes;
    if (link.request.kind === 'confirm') {
      return { token, operation, snapshot: await currentFingerprint(database) };
    }
    const { addressPlan } = link.request;
    const saved = await publishStartedPlan(database, manager, addressPlan);
    return {
      token,
      operation,
      publication: { addressPlan, status: saved ? 'committed' : 'stale' },
    };
  }
  const { token, kind } = request;
  switch (kind) {
    case 'publish': {
      if (outcome.operation !== 'recover') {
        throw createError({
          status: 409,
          message: 'Could not verify the recovered allocation.',
        });
      }
      const { addressPlan, publishedFingerprint } = request;
      snapshot.published = await publishStartedPlan(
        database,
        manager,
        addressPlan,
        publishedFingerprint
      );
      return {
        token,
        operation: 'recover',
        publication: {
          addressPlan,
          status: snapshot.published ? 'committed' : 'stale',
        },
      };
    }
    case 'snapshot':
      host.state = { phase: 'starting' };
      return {
        token,
        operation: 'activate',
        snapshot: await currentFingerprint(database),
      };
    case 'grants': {
      const { settings, exportFields } = await currentGrants(database, host);
      return {
        token,
        grants: { ...settingsFor(name, settings), exportFields },
      };
    }
    case 'held': {
      const saved = await database.transaction((tx) => readSettings(tx));
      return {
        token,
        serving: settingsFor(name, tunnelSettings(saved, options())),
      };
    }
    case 'serving':
    case 'rebuild': {
      if (snapshot.published) {
        setServing(host, snapshot.published, outcome);
      }
      const saved =
        snapshot.published ??
        committed ??
        (await database.transaction((tx) => readSettings(tx)));
      forgetReplacedProposal(host, saved.network);
      snapshot.live = saved;
      try {
        return {
          token,
          serving: settingsFor(name, currentSettings(host, saved)),
        };
      } catch (error) {
        snapshot.validation = error;
        throw error;
      }
    }
    case 'cold':
    case 'replacement': {
      if (kind === 'cold') {
        host.state = { phase: 'starting' };
      }
      const saved = await database.transaction((tx) => readSettings(tx));
      const now = Date.now();
      try {
        const { network } = saved;
        if (
          !MtuSchema.safeParse(network.mtu).success ||
          !RoutingTableSchema.safeParse(network.routingTable).success
        ) {
          throw createError({
            status: 422,
            message:
              'Correct the saved MTU or routing table in the admin panel.',
          });
        }
        const {
          changes,
          next,
          id: addressPlan,
          fingerprint,
          publishedFingerprint,
        } = planStartupAddresses(saved);
        const proposed = currentSettings(host, next, now);
        const proposal = {
          fingerprint,
          publishedFingerprint,
          addressPlan,
          replyFamilies: [...savedReplyFamilies(next, now)],
        };
        snapshot.proposed = next;
        snapshot.addressPlan = addressPlan;
        if (kind === 'cold') {
          return {
            token,
            cold: { ...settingsFor(name, proposed), ...proposal },
          };
        }
        return {
          token,
          replacement: {
            ...settingsFor(name, currentSettings(host, saved, now)),
            ...proposal,
            replacementClients: changes.size ? proposed.clients : undefined,
          },
        };
      } catch (error) {
        snapshot.validation = error;
        if (kind === 'cold') {
          host.state = { phase: 'repair' };
        }
        throw error;
      }
    }
  }
}

function failedAnswer(
  request: Request,
  outcome: LifecycleOutcome,
  invalid: boolean
): DataResponse {
  if ('request' in request) {
    return {
      token: request.request.token,
      operation: outcome.operation === 'start' ? 'start' : 'activate',
      failure: 'Could not confirm the saved client addresses.',
    };
  }
  const { token, kind } = request;
  if (kind === 'publish') {
    return {
      token,
      operation: 'recover',
      failure: 'Could not confirm the saved client addresses.',
    };
  }
  if (kind === 'snapshot') {
    return {
      token,
      operation: 'activate',
      failure: 'Could not read the saved tunnel snapshot.',
    };
  }
  if (kind === 'grants') {
    return { token, failure: 'Could not read current tunnel grants.' };
  }
  return {
    token,
    invalid,
    failure: invalid
      ? 'Invalid saved tunnel settings.'
      : 'Could not read the saved tunnel settings.',
  };
}

async function reconcile(
  database: DatabaseStore,
  intent: Intent = { kind: 'maintain' }
) {
  const { host, manager } = connection(database);
  const name = WG_ENV.WG_INTERFACE;
  const committed = intent.kind === 'save' ? intent.committed : undefined;
  const revocation = intent.kind === 'revoke' ? intent : undefined;
  const removals =
    intent.kind === 'maintain' && host.pendingRemovals?.size
      ? [...host.pendingRemovals.values()]
      : [];
  const revokedKeys =
    revocation?.revokedKeys ??
    (removals.length
      ? [...new Set(removals.flatMap((peer) => peerKeys(host, peer)))]
      : undefined);
  const command: Command = {
    intent: intent.kind,
    revokedKeys,
    unchanged: intent.kind === 'save' && !committed,
  };
  const snapshot: Snapshot = {};
  let startup =
    intent.kind === 'boot' || intent.kind === 'restart' || !host.state.current;
  let received: ReconcileReply;
  let localFailure: unknown;
  try {
    received = await manager.reconcile(name, command);
    while (received.result !== true && !('restartReason' in received.result)) {
      const { result: request, outcome } = received;
      if (
        'kind' in request &&
        (request.kind === 'replacement' || request.kind === 'cold')
      ) {
        startup = true;
      }
      let resume: DataResponse;
      try {
        resume = await answer(
          database,
          host,
          manager,
          name,
          request,
          outcome,
          snapshot,
          committed
        );
      } catch (error) {
        assertOpen(database);
        resume = failedAnswer(request, outcome, !!snapshot.validation);
        if (
          'request' in request ||
          snapshot.validation ||
          !['grants', 'held'].includes(request.kind)
        ) {
          localFailure = error;
        }
      }
      assertOpen(database);
      const data =
        'serving' in resume
          ? resume.serving
          : 'grants' in resume
            ? resume.grants
            : 'replacement' in resume
              ? resume.replacement
              : 'cold' in resume
                ? resume.cold
                : undefined;
      const call = manager.reconcile(name, { intent: intent.kind, resume });
      received =
        data && !('kind' in request && request.kind === 'held')
          ? await trackPeerUpdate(host, data.clients, call, !!revokedKeys)
          : await call;
    }
    const { outcome, result } = received;
    if (localFailure) {
      throw Object.assign(localFailure, { outcome });
    }
    confirmRemovals(host, outcome, revocation, removals);
    if (outcome.operation === 'idle') {
      return;
    }
    if (outcome.operation === 'routes') {
      delete host.routeMaintenanceError;
      return;
    }
    if (outcome.operation === 'access' || outcome.operation === 'recover') {
      host.state = afterOutcome(host.state, outcome);
      return;
    }
    if (snapshot.proposed) {
      setServing(host, snapshot.proposed, outcome);
    } else {
      startup = false;
      host.pendingRestart = result === true ? undefined : result.restartReason;
      host.state = afterOutcome(host.state, outcome);
      if (host.manager === manager && host.state.current && snapshot.live) {
        const { network, hooks } = snapshot.live;
        host.state.current.settings = { network, hooks };
      }
    }
  } catch (cause) {
    const observed = errorOutcome(cause);
    confirmRemovals(host, observed, revocation, removals);
    const error =
      localFailure instanceof Error
        ? Object.assign(localFailure, { outcome: observed })
        : cause;
    const failure = failedTransition(host.state, error);
    if (observed?.operation === 'routes') {
      host.routeMaintenanceError = failure.message;
      throw error;
    }
    host.state = failure.state;
    const held = host.state.phase === 'held';
    // A restart rejection and unfinished live work can coexist. Each
    // diagnostic lasts until its own operation succeeds or is withdrawn.
    if (startup || held || failure.routing) {
      host.failure = {
        kind: failure.routing ? 'routing' : 'restart',
        message: failure.message,
      };
    }
    if (!startup && !held) {
      host.syncFailure = failure.message;
      if (
        failure.outcome?.operation === 'apply' &&
        host.state.current &&
        !host.state.restartRequired
      ) {
        delete host.pendingRestart;
        if (host.failure?.kind === 'routing') {
          delete host.failure;
        }
      }
    }
    if (startup && host.state.current && !failure.routing) {
      host.stagedFailure = {
        settings: stagedSettings(await database.interfaces.get()),
        message: failure.message,
      };
      if (failure.outcome?.stagedOnly) {
        delete host.failure;
      }
    }
    throw error;
  }
  if (startup) {
    delete host.stagedFailure;
  }
  if (startup || !host.state.current || !host.state.restartRequired) {
    delete host.failure;
  }
  const { pendingRoutes } = snapshot;
  if (pendingRoutes) {
    host.syncFailure = pendingRoutes;
    throw createError({ status: 409, message: pendingRoutes });
  }
  if (!received.outcome.syncPending) {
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

function planStartupAddresses(saved: Saved) {
  assertSubnetCapacity(saved.network, saved.clients.length);
  const changes = replacementAddresses(saved.clients, saved.network);
  const fingerprint = planId(saved, changes);
  const next = withReplacementAddresses(saved, changes);
  return {
    changes,
    next,
    publishedFingerprint: changes.size ? planId(next, new Map()) : undefined,
    fingerprint,
    id: changes.size ? fingerprint : undefined,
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
  if (previous) {
    const next = repairState(saved, now);
    saved = next.preview;
    // Allow an admin to repair a saved address manually while another peer
    // still prevents startup.
    if (
      next.blockers.size &&
      next.blockers.isSubsetOf(previous.blockers) &&
      (next.blockers.size < previous.blockers.size ||
        (next.savedProblems.size < previous.savedProblems.size &&
          next.savedProblems.isSubsetOf(previous.savedProblems)))
    ) {
      return { saved, remainingProblems: [...next.blockers] };
    }
  }
  return { saved, settings: tunnelSettings(saved, options(), now) };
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

export function commit<T>(
  change: (tx: Repositories) => Promise<T>,
  mode?: 'restart' | 'peer' | 'live',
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
    const now = Date.now();
    const result = await database.transaction(async (tx) => {
      const previous = isRepairingSavedSettings()
        ? repairState(await readSettings(tx), now)
        : undefined;
      const before = previous
        ? savedReplyFamilies(previous.preview, now)
        : await requiredReplyFamilies(tx, now);
      if (!allowQueuedRead) {
        assertOpen(database);
      }
      phase = 'change';
      const value = await change(tx);
      phase = 'validation';
      if (value !== unchanged) {
        // A callback that can return unchanged is allowed to drain a read.
        // Roll back any write if shutdown started inside the transaction.
        assertOpen(database);
        const next = validateChange(await readSettings(tx), previous, now);
        committed = next.saved;
        remainingProblems = next.remainingProblems;
        const added = savedReplyFamilies(committed, now).difference(before);
        if (added.size) {
          await checkReplies(
            connection(database).manager,
            committed.network.name,
            added
          );
        }
        assertOpen(database);
      }
      return value;
    });
    changed = result !== unchanged;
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
  }, allowQueuedRead).catch((error: unknown) => {
    if (changed && phase === 'apply' && closing.has(getDatabase())) {
      throw shutdownAfterCommit();
    }
    // The change callback reports errors for the caller's own input and access.
    // Tunnel validation and synchronization can identify unrelated peers.
    if (phase === 'change' || mayReadTunnelErrors(actor)) {
      throw error;
    }
    const saved = phase === 'apply';
    throw createError({
      status:
        error instanceof Error &&
        'status' in error &&
        typeof error.status === 'number'
          ? error.status
          : 500,
      message: saved
        ? 'Change saved. The tunnel could not apply the client settings.'
        : 'The tunnel could not validate the client settings.',
      data: saved ? { committed: true } : undefined,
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
    const { result, peers } = await database.transaction(async (tx) => {
      assertOpen(database);
      const changed = await change(tx);
      assertOpen(database);
      return changed;
    });
    await applyRevocation(database, result, peers, actor);
    return result;
  });
}

// WireGuard returns canonical base64 even when an older row used nonzero padding bits.
function canonicalPeerKey(key: string) {
  const compact = key.replace(/[\r\n]/g, '');
  return /^[A-Za-z0-9+/]{43}=$/.test(compact)
    ? Buffer.from(compact, 'base64').toString('base64')
    : key;
}

function confirmRemovals(
  host: Host,
  outcome: LifecycleOutcome | undefined,
  revocation: Revocation | undefined,
  removals: PeerIdentity[]
) {
  if (
    !outcome ||
    !outcome.accessConfirmed ||
    outcome.generation === 'unknown'
  ) {
    return;
  }
  if (
    (outcome.operation === 'start' || outcome.operation === 'activate') &&
    outcome.generation === 'started' &&
    outcome.ready
  ) {
    // The final confirmation, unlike the preparation reply, proves the
    // complete peer set on the published generation.
    delete host.pendingRemovals;
    delete host.previousKeys;
    return;
  }
  if (
    revocation &&
    ['access', 'recover', 'apply'].includes(outcome.operation)
  ) {
    revocation.confirmed = true;
  }
  if (['apply', 'access', 'rebuild'].includes(outcome.operation)) {
    for (const { id } of removals) {
      host.pendingRemovals?.delete(id);
      host.previousKeys?.delete(id);
    }
  }
}

async function trackPeerUpdate(
  host: Host,
  clients: PeerIdentity[],
  request: Promise<ReconcileReply>,
  targeted: boolean
) {
  const next = new Map(
    clients.map(({ id, publicKey }) => [id, canonicalPeerKey(publicKey)])
  );
  // An explicit re-enable supersedes a queued removal, including when
  // this write fails. The rotation history still needs a verified reply.
  if (host.pendingRemovals) {
    for (const id of host.pendingRemovals.keys()) {
      if (next.has(id)) {
        host.pendingRemovals.delete(id);
      }
    }
  }
  function rememberPartialUpdate() {
    // A failed update can leave either key live, even on a rejected preflight.
    for (const [id, key] of host.requestedKeys ?? []) {
      if (next.get(id) !== key) {
        const previous = (host.previousKeys ??= new Map());
        const keys = previous.get(id) ?? new Set<string>();
        keys.add(key);
        previous.set(id, keys);
      }
    }
    host.requestedKeys = next;
  }
  const result = await request.catch((error: unknown) => {
    rememberPartialUpdate();
    throw error;
  });
  // A preparation ticket cannot confirm the replacement peer set. A
  // targeted proof says nothing about another client's pending rotation.
  if (
    targeted ||
    (result.result !== true && !('restartReason' in result.result)) ||
    (host.pendingRemovals?.size && result.outcome.operation === 'access') ||
    !result.outcome.accessConfirmed ||
    result.outcome.generation === 'unknown'
  ) {
    rememberPartialUpdate();
  } else {
    host.requestedKeys = next;
    delete host.previousKeys;
    delete host.pendingRemovals;
  }
  return result;
}

async function applyRevocation<T>(
  database: DatabaseStore,
  result: T,
  peers: PeerIdentity[],
  actor?: Actor
) {
  const host = hosts.get(database);
  const revocation: Revocation = {
    kind: 'revoke',
    revokedKeys: [...new Set(peers.flatMap((peer) => peerKeys(host, peer)))],
    confirmed: false,
  };
  try {
    await reconcile(database, revocation);
    if (!revocation.confirmed) {
      throw new Error('Could not verify the live peer set.');
    }
  } catch (cause) {
    if (revocation.confirmed) {
      return;
    }
    const current = hosts.get(database);
    if (current) {
      const pending = (current.pendingRemovals ??= new Map());
      for (const { id, publicKey } of peers) {
        pending.set(id, { id, publicKey });
      }
    }
    const detailed = mayReadTunnelErrors(actor);
    throw createError({
      status: 503,
      message: detailed
        ? `${pendingRemoval} ${cause instanceof Error ? cause.message : String(cause)}`
        : pendingRemoval,
      data: { committed: true, result },
      cause: detailed ? cause : undefined,
    });
  } finally {
    if (revocation.confirmed) {
      for (const { id } of peers) {
        host?.previousKeys?.delete(id);
        host?.pendingRemovals?.delete(id);
      }
    }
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

function assertSameSnapshot(checked: Saved, current: Saved) {
  if (!isDeepStrictEqual(snapshotFields(checked), snapshotFields(current))) {
    throw createError({
      status: 409,
      message: 'Tunnel settings changed during validation. Retry the save.',
    });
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
      const added = savedReplyFamilies(next.saved, now).difference(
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
    } catch (error) {
      if (closing.has(database)) {
        throw shutdownAfterCommit();
      }
      throw error;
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

export function maintain() {
  return enqueue(async () => {
    const database = getDatabase();
    const expired = await database.transaction(async (tx) => {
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
      return expired;
    });
    if (expired.length) {
      await applyRevocation(database, expired.length, expired);
    } else if (hosts.has(database)) {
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
    try {
      await reconcile(database, { kind: 'boot' });
    } catch (error) {
      // Keep the admin panel available for a saved configuration or hook repair.
      console.error('Could not start the VPN from saved settings', error);
    }
  });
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
  const stopped = (host?.manager?.close() ?? Promise.resolve())
    .finally(() => pending)
    // A request already accepted by Nitro may still try to open a manager.
    .finally(() => httpDrained)
    .finally(() => closing.delete(database));
  closing.set(database, stopped);
  return stopped;
}
