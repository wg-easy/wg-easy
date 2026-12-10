import { isDeepStrictEqual } from 'node:util';

import { createError } from 'nuxt/server';

import { isExpired, type Actor } from './policies';
import { renumberClients, replacementAddresses } from './subnets';
import { startTunnelManager, type Manager } from './tunnelManager';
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
  activeNetwork?: ReturnType<typeof stagedSettings>;
  servingInterface?: Pick<Saved, 'network' | 'hooks'>;
  requestedKeys?: Map<number, string>;
  previousKeys?: Map<number, Set<string>>;
  retry?: 'start' | 'sync' | 'repair' | 'held';
  failure?: { kind: 'restart' | 'routing' | 'sync'; message: string };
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

function stagedSettings({ port, device, ipv4Cidr, ipv6Cidr }: InterfaceType) {
  return { port, device, ipv4Cidr, ipv6Cidr };
}

function changedStagedFields(
  active: ReturnType<typeof stagedSettings>,
  saved: InterfaceType
) {
  return (Object.keys(active) as (keyof typeof active)[]).filter(
    (field) => active[field] !== saved[field]
  );
}

export function runningSettings(saved: InterfaceType) {
  return { ...saved, ...hosts.get(getDatabase())?.activeNetwork };
}

export function isRepairingSavedSettings() {
  const host = hosts.get(getDatabase());
  // Both saved-data validation and Go's startup checks can leave client
  // addresses awaiting the next cold start's renumbering.
  return (
    (host?.retry === 'repair' || host?.retry === 'start') && !host.activeNetwork
  );
}

export function stageCidrs(cidrs: InterfaceCidrUpdateType) {
  const database = getDatabase();
  return enqueue(() =>
    database.transaction(async (tx) => {
      interfaceCidrSchema(!WG_ENV.DISABLE_IPV6).parse(cidrs);
      assertSubnetCapacity(cidrs, await tx.clients.count());
      assertOpen(database);
      await tx.interfaces.update(cidrs);
      assertOpen(database);
    })
  );
}

export function interfaceStatus(saved: InterfaceType) {
  const host = hosts.get(getDatabase());
  const failure = host?.failure;
  const restartFailure = failure?.kind === 'sync' ? undefined : failure;
  const active = host?.activeNetwork;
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
      !!restartFailure ||
      host?.retry === 'start' ||
      host?.retry === 'repair' ||
      host?.retry === 'held' ||
      pendingFields.length > 0,
    restartReason: restartFailure?.message ?? stagedReason,
    routingRestartReason:
      failure?.kind === 'routing' ? failure.message : undefined,
    syncReason:
      failure?.kind === 'sync' ? failure.message : host?.routeMaintenanceError,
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
  const host: Host = hosts.get(database) ?? {};
  if (host.manager) {
    return { host, manager: host.manager };
  }
  clearTimeout(host.timer);
  const manager = startTunnelManager('tunnel-manager');
  host.manager = manager;
  host.retry = 'start';
  hosts.set(database, host);
  void manager.exited.then((failure) => {
    if (hosts.get(database)?.manager !== manager) {
      return;
    }
    delete host.manager;
    delete host.activeNetwork;
    host.failure = {
      kind: 'restart',
      message: failure?.message ?? 'Tunnel manager exited',
    };
    host.retry = 'start';
    console.error(
      'Tunnel manager exited. Restarting from saved settings.',
      failure
    );
    host.timer = setTimeout(() => {
      void enqueue(async () => {
        if (hosts.get(database) === host && !host.manager) {
          await apply(database);
        }
      }).catch((error) => console.error('VPN recovery failed', error));
    }, 1000);
    host.timer.unref();
  });
  return { host, manager };
}

export async function tunnelReady() {
  const database = getDatabaseIfReady();
  const manager = database && hosts.get(database)?.manager;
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

async function settingsForHost(
  saved: Saved,
  host: Host,
  manager: Manager,
  now?: number,
  onAccessApplied?: () => void
) {
  try {
    return tunnelSettings(saved, options(), now);
  } catch (error) {
    if (host.activeNetwork && host.servingInterface) {
      let access;
      try {
        access = peerAccessSettings(
          {
            ...saved,
            ...host.servingInterface,
            network: {
              ...host.servingInterface.network,
              firewallEnabled: saved.network.firewallEnabled,
            },
          },
          options()
        );
      } catch {
        // Ambiguous keys or an unreadable access policy cannot grant traffic.
        access = {
          settings: tunnelSettings(
            {
              ...host.servingInterface,
              clients: [],
              defaultAllowedIps: [],
            },
            options()
          ),
          exportFields: {},
        };
      }
      await trackPeerUpdate(
        host,
        access.settings.clients,
        manager.reconcileAccess(access)
      );
      onAccessApplied?.();
    }
    throw error;
  }
}

async function startSavedTunnel(
  database: DatabaseStore,
  host: Host,
  manager: Manager,
  manual: boolean,
  onAccessApplied?: () => void
) {
  const network = await database.interfaces.get();
  let checkedEndpoints:
    Awaited<ReturnType<Manager['prepareRestart']>> | undefined;
  // Use one membership snapshot across teardown, even if a hook takes long
  // enough for a peer to expire. Maintenance reconciles subsequent expirations.
  const checkedAt = Date.now();
  let saved: Saved | undefined;
  let preflightAddresses: ReturnType<typeof planStartupAddresses> | undefined;
  if (host.activeNetwork) {
    // Go needs the committed peers even when a restart prerequisite fails.
    saved = await database.transaction((tx) => readSettings(tx));
    const settings = await settingsForHost(
      saved,
      host,
      manager,
      checkedAt,
      onAccessApplied
    );
    if (host.retry === 'start' || onAccessApplied) {
      // A retry can fail before Go reaches its restart preflight.
      await trackPeerUpdate(
        host,
        settings.clients,
        manager.reconcileAccess({ settings, exportFields: {} })
      );
      onAccessApplied?.();
    }
    preflightAddresses = planStartupAddresses(saved);
    const { changes, next } = preflightAddresses;
    const clients = changes.size
      ? tunnelSettings(next, options(), checkedAt).clients
      : undefined;
    checkedEndpoints = await trackPeerUpdate(
      host,
      settings.clients,
      manager.prepareRestart(
        settings,
        [...savedReplyFamilies(next, checkedAt)],
        clients
      ),
      'preflight'
    );
  }
  const previousRetry = host.retry;
  host.retry = 'start';
  try {
    await manager.recover(network.name, manual);
  } catch (error) {
    if (
      error instanceof Error &&
      'restartRejected' in error &&
      error.restartRejected
    ) {
      host.retry = previousRetry;
    }
    throw error;
  }
  onAccessApplied?.();
  const preflighted = checkedEndpoints != null;
  delete host.activeNetwork;
  if (
    !MtuSchema.safeParse(network.mtu).success ||
    !RoutingTableSchema.safeParse(network.routingTable).success
  ) {
    host.retry = 'repair';
    throw createError({
      status: 422,
      message: 'Correct the saved MTU or routing table in the admin panel.',
    });
  }
  const original =
    saved ?? (await database.transaction((tx) => readSettings(tx)));
  let addresses;
  const now = preflighted ? checkedAt : Date.now();
  let settings;
  try {
    addresses = preflightAddresses ?? planStartupAddresses(original);
    settings = tunnelSettings(addresses.next, options(), now);
  } catch (error) {
    host.retry = 'repair';
    throw error;
  }
  const { changes, next } = addresses;
  const families = preflighted
    ? new Set<string>()
    : savedReplyFamilies(next, now);
  if (changes.size && !preflighted) {
    await manager.checkStart(settings, [...families]);
  } else {
    await checkReplies(manager, network.name, families);
  }
  if (saved || changes.size || families.size) {
    await database.transaction(async (tx) => {
      assertOpen(database);
      assertSameSnapshot(original, await readSettings(tx));
      await renumberClients(tx, original.clients, changes);
      assertOpen(database);
    });
  }
  const link = await trackPeerUpdate(
    host,
    settings.clients,
    manager.startTunnel({
      ...settings,
      checkedEndpoints,
    })
  );
  host.servingInterface = { network: next.network, hooks: next.hooks };
  host.activeNetwork = stagedSettings(next.network);
  return link.pendingRoutes;
}

async function apply(
  database: DatabaseStore,
  {
    restart = false,
    manual = false,
    committed,
    onAccessApplied,
  }: {
    restart?: boolean;
    manual?: boolean;
    committed?: Saved;
    onAccessApplied?: () => void;
  } = {}
) {
  const { host, manager } = connection(database);
  const startup = restart || !host.activeNetwork || host.retry === 'start';
  let pendingRoutes: string | undefined;
  try {
    if (startup) {
      pendingRoutes = await startSavedTunnel(
        database,
        host,
        manager,
        manual,
        onAccessApplied
      );
    } else {
      host.retry = 'sync';
      const saved =
        committed ?? (await database.transaction((tx) => readSettings(tx)));
      const settings = await settingsForHost(
        saved,
        host,
        manager,
        undefined,
        onAccessApplied
      );
      await trackPeerUpdate(
        host,
        settings.clients,
        manager.applyTunnel(settings)
      );
      if (
        host.stagedFailure &&
        changedStagedFields(host.stagedFailure.settings, saved.network).length
      ) {
        delete host.stagedFailure;
      }
      host.servingInterface = { network: saved.network, hooks: saved.hooks };
    }
  } catch (error) {
    const held =
      error instanceof Error && 'status' in error && error.status === 503;
    if (held) {
      delete host.activeNetwork;
      host.retry = 'held';
      try {
        const saved =
          committed ?? (await database.transaction((tx) => readSettings(tx)));
        await manager.saveHeldConfig(tunnelSettings(saved, options()));
      } catch (cause) {
        console.error('Could not export held VPN settings', cause);
      }
    } else if (
      host.activeNetwork &&
      host.retry !== 'start' &&
      error instanceof Error &&
      'syncRequired' in error &&
      error.syncRequired === true
    ) {
      // Rejected preflight can leave the link guarded or stopped. A live
      // apply restores access with the serving port and address pools.
      host.retry = 'sync';
    }
    const routing =
      error instanceof Error &&
      'routingRestart' in error &&
      error.routingRestart === true;
    host.failure = {
      kind: routing && !held ? 'routing' : startup || held ? 'restart' : 'sync',
      message: error instanceof Error ? error.message : String(error),
    };
    if (startup && host.activeNetwork && host.failure.kind === 'restart') {
      host.stagedFailure = {
        settings: stagedSettings(await database.interfaces.get()),
        message: host.failure.message,
      };
    }
    throw error;
  }
  if (startup) {
    delete host.stagedFailure;
  }
  if (pendingRoutes) {
    host.failure = { kind: 'sync', message: pendingRoutes };
    host.retry = 'sync';
    throw createError({ status: 409, message: pendingRoutes });
  }
  delete host.failure;
  delete host.retry;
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
  return { changes, next: withReplacementAddresses(saved, changes) };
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
    if (result !== unchanged || hosts.get(database)?.retry) {
      phase = 'apply';
      await apply(database, { restart: mode === 'restart', committed });
    }
    return result;
  }, mode === undefined).catch((error: unknown) => {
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

async function trackPeerUpdate<T>(
  host: Host,
  clients: PeerIdentity[],
  request: Promise<T>,
  operation?: 'preflight'
) {
  const next = new Map(
    clients.map(({ id, publicKey }) => [id, canonicalPeerKey(publicKey)])
  );
  try {
    const result = await request;
    // A successful restart preflight leaves the serving peers in place.
    if (operation !== 'preflight') {
      host.requestedKeys = next;
      delete host.previousKeys;
    }
    return result;
  } catch (error) {
    // Failed updates, including rejected preflights, can apply part of a
    // snapshot. Either key may still identify a client until a full sync.
    for (const [id, key] of host.requestedKeys ?? []) {
      if (next.get(id) !== key) {
        const previous = (host.previousKeys ??= new Map());
        const keys = previous.get(id) ?? new Set<string>();
        keys.add(key);
        previous.set(id, keys);
      }
    }
    host.requestedKeys = next;
    throw error;
  }
}

async function applyRevocation<T>(
  database: DatabaseStore,
  result: T,
  peers: PeerIdentity[],
  actor: Actor
) {
  const before = hosts.get(database)?.requestedKeys;
  let accessApplied = false;
  try {
    await apply(database, {
      onAccessApplied: () => {
        accessApplied = true;
      },
    });
  } catch (cause) {
    // Recovery removed the old tunnel, or Go acknowledged the reduced peer set.
    if (
      accessApplied ||
      (cause instanceof Error &&
        'tunnelGone' in cause &&
        cause.tunnelGone === true)
    ) {
      return;
    }
    const host = hosts.get(database);
    if (host?.activeNetwork && host.servingInterface && host.manager) {
      // A route or endpoint error can follow a successful peer removal.
      // The manager checks the serving generation when reading its peers.
      try {
        const live = await host.manager.peerStats(
          host.servingInterface.network.name,
          'fresh'
        );
        if (live.length === 0) {
          return;
        }
        if (host.requestedKeys && host.requestedKeys !== before) {
          const unrelated = new Set(host.requestedKeys.values());
          // A peer that expired before the request can also remain live.
          for (const keys of host.previousKeys?.values() ?? []) {
            for (const key of keys) {
              unrelated.add(key);
            }
          }
          for (const { id, publicKey } of peers) {
            unrelated.delete(canonicalPeerKey(publicKey));
            for (const key of host.previousKeys?.get(id) ?? []) {
              unrelated.delete(key);
            }
          }
          if (live.every((peer) => unrelated.has(peer.publicKey))) {
            return;
          }
        }
      } catch {
        // A failed dump leaves live access unconfirmed.
      }
    }
    const pending = 'Change saved. Live access removal is pending.';
    const detailed = mayReadTunnelErrors(actor);
    throw createError({
      status: 503,
      message: detailed
        ? `${pending} ${cause instanceof Error ? cause.message : String(cause)}`
        : pending,
      data: { committed: true, result },
      cause: detailed ? cause : undefined,
    });
  }
}

function assertSameSnapshot(checked: Saved, current: Saved) {
  const fields = ({
    createdAt: _created,
    updatedAt: _updated,
    ...settings
  }: Saved['network'] | Saved['hooks']) => settings;
  if (
    !isDeepStrictEqual(fields(checked.network), fields(current.network)) ||
    !isDeepStrictEqual(fields(checked.hooks), fields(current.hooks)) ||
    !isDeepStrictEqual(checked.clients, current.clients) ||
    !isDeepStrictEqual(checked.defaultAllowedIps, current.defaultAllowedIps)
  ) {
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
      await apply(database, { committed: next.saved });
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
    const changed = await database.transaction(async (tx) => {
      const clients = await tx.clients.getAll();
      const timestamp = Date.now();
      const expired = clients.filter(
        (client) => client.enabled && isExpired(client.expiresAt, timestamp)
      );
      if (expired.length) {
        await tx.clients.setEnabled(
          expired.map((client) => client.id),
          false
        );
      }
      for (const client of clients) {
        if (
          client.oneTimeLink &&
          isExpired(client.oneTimeLink.expiresAt, timestamp)
        ) {
          await tx.oneTimeLinks.delete(client.id);
        }
      }
      return expired.length > 0;
    });
    const host = hosts.get(database);
    const retry = host?.retry;
    if (changed || retry === 'sync' || retry === 'start') {
      await apply(database);
    } else if (host?.activeNetwork && host.servingInterface && host.manager) {
      try {
        await host.manager.maintainRoutes(host.servingInterface.network.name);
        delete host.routeMaintenanceError;
      } catch (error) {
        host.routeMaintenanceError =
          error instanceof Error ? error.message : String(error);
        throw error;
      }
    }
  });
}

export function restart() {
  return enqueue(() => apply(getDatabase(), { restart: true, manual: true }));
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
      await apply(database, { restart: true });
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
