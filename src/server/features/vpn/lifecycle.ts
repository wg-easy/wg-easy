import { createError } from 'nuxt/server';

import { isExpired } from './policies';
import { renumberClients, replacementAddresses } from './subnets';
import { startTunnelManager, type Manager } from './tunnelManager';
import {
  activeClients,
  readSettings,
  tunnelSettings,
  peerAccessSettings,
  type Saved,
} from './tunnelSettings';
import { savedValidationProblems } from './tunnelValidation';

import { getDatabase } from '#db';
import type { DatabaseStore, Repositories } from '#db/store';
import type { InterfaceType } from '#db/repositories/interface/types';
import {
  InterfaceCidrUpdateSchema,
  type InterfaceCidrUpdateType,
} from '#shared/contracts/interface';
import {
  AllowedIpEntrySchema,
  MtuSchema,
  RoutingTableSchema,
} from '#shared/contracts/validation';
import { assertSubnetCapacity, normalizePrefix } from '#server/utils/ip';
import { wg } from '#server/utils/wgHelper';
import { WG_ENV } from '#server/utils/config';

type Host = {
  manager?: Manager;
  activeNetwork?: ReturnType<typeof stagedSettings>;
  servingInterface?: Pick<Saved, 'network' | 'hooks'>;
  retry?: 'start' | 'sync' | 'repair' | 'held';
  failure?: { kind: 'restart' | 'routing' | 'sync'; message: string };
  timer?: ReturnType<typeof setTimeout>;
};
const hosts = new WeakMap<DatabaseStore, Host>();
let pending: Promise<unknown> = Promise.resolve();

function stagedSettings({ port, device, ipv4Cidr, ipv6Cidr }: InterfaceType) {
  return { port, device, ipv4Cidr, ipv6Cidr };
}

export function runningSettings(saved: InterfaceType) {
  return { ...saved, ...hosts.get(getDatabase())?.activeNetwork };
}

export function isRepairingSavedSettings() {
  const host = hosts.get(getDatabase());
  return host?.retry === 'repair' && !host.activeNetwork;
}

export function stageCidrs(cidrs: InterfaceCidrUpdateType) {
  return enqueue(() =>
    getDatabase().transaction(async (tx) => {
      InterfaceCidrUpdateSchema.parse(cidrs);
      assertSubnetCapacity(cidrs, await tx.clients.count());
      await tx.interfaces.update(cidrs);
    })
  );
}

export function interfaceStatus(saved: InterfaceType) {
  const host = hosts.get(getDatabase());
  const failure = host?.failure;
  const restartFailure = failure?.kind === 'sync' ? undefined : failure;
  const active = host?.activeNetwork;
  const pendingFields = active
    ? (Object.keys(active) as (keyof typeof active)[]).filter(
        (field) => active[field] !== saved[field]
      )
    : [];
  return {
    pendingFields,
    restartRequired:
      !!restartFailure ||
      host?.retry === 'start' ||
      host?.retry === 'repair' ||
      host?.retry === 'held' ||
      pendingFields.length > 0,
    restartReason: restartFailure?.message,
    routingRestartReason:
      failure?.kind === 'routing' ? failure.message : undefined,
    syncReason: failure?.kind === 'sync' ? failure.message : undefined,
  };
}

/** Each caller waits for its own update; a failure must not block later updates. */
function enqueue<T>(operation: () => Promise<T>) {
  const result = pending.then(operation);
  pending = result.catch(() => {});
  return result;
}

function connection(database: DatabaseStore) {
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

async function requiredReplyFamilies(tx: Repositories) {
  if (!(await tx.interfaces.get()).firewallEnabled) {
    return new Set<string>();
  }
  return replyFamilies(await tx.clients.getEnabledSiteGateways());
}

function replyFamilies(
  gateways: Pick<
    Saved['clients'][number],
    'ipv4Address' | 'ipv6Address' | 'serverAllowedIps'
  >[]
) {
  const families = new Set<string>();
  for (const gateway of gateways) {
    for (const prefix of gateway.serverAllowedIps) {
      // A corrupt saved site grants no route. It must not block a revocation.
      if (!AllowedIpEntrySchema.safeParse(prefix).success) {
        continue;
      }
      const ipv6 = prefix.includes(':');
      const address = ipv6 ? gateway.ipv6Address : gateway.ipv4Address;
      if (
        AllowedIpEntrySchema.safeParse(address).success &&
        !(ipv6 && WG_ENV.DISABLE_IPV6) &&
        normalizePrefix(prefix) !== normalizePrefix(address)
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
      await manager.reconcileAccess(access);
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
  const checkedAt = host.activeNetwork ? Date.now() : undefined;
  let saved: Saved | undefined;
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
      await manager.reconcileAccess({ settings, exportFields: {} });
      onAccessApplied?.();
    }
    assertSubnetCapacity(saved.network, saved.clients.length);
    const changes = replacementAddresses(saved.clients, saved.network);
    const clients = settings.clients.map((peer) => ({
      ...peer,
      ...changes.get(peer.id),
    }));
    checkedEndpoints = await manager.prepareRestart(
      settings,
      settings.firewall.enabled ? [...replyFamilies(clients)] : [],
      changes.size ? clients : undefined
    );
  }
  host.retry = 'start';
  await manager.recover(network.name, manual);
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
  const { next, settings } = await database.transaction(async (tx) => {
    const next = saved ?? (await readSettings(tx));
    assertSubnetCapacity(next.network, next.clients.length);
    await renumberClients(tx, next.clients, next.network);
    let settings;
    try {
      settings = tunnelSettings(
        next,
        options(),
        preflighted ? checkedAt : undefined
      );
    } catch (error) {
      host.retry = 'repair';
      throw error;
    }
    if (!preflighted && settings.firewall.enabled) {
      await checkReplies(
        manager,
        network.name,
        replyFamilies(settings.clients)
      );
    }
    return { next, settings };
  });
  const link = await manager.startTunnel({
    ...settings,
    checkedEndpoints,
  });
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
      await manager.applyTunnel(
        await settingsForHost(saved, host, manager, undefined, onAccessApplied)
      );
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
    }
    const routing =
      error instanceof Error &&
      'routingRestart' in error &&
      error.routingRestart === true;
    host.failure = {
      kind: routing && !held ? 'routing' : startup || held ? 'restart' : 'sync',
      message: error instanceof Error ? error.message : String(error),
    };
    throw error;
  }
  if (pendingRoutes) {
    host.failure = { kind: 'sync', message: pendingRoutes };
    host.retry = 'sync';
    throw createError({ status: 409, message: pendingRoutes });
  }
  delete host.failure;
  delete host.retry;
}

function validationProblems(saved: Saved, now: number) {
  return new Set(
    savedValidationProblems(
      saved,
      activeClients(saved.clients, now),
      WG_ENV.WG_KIND === 'amneziawg'
    )
  );
}

export const unchanged = Symbol('unchanged');

export function commit<T>(
  change: (tx: Repositories) => Promise<T>,
  mode?: 'interface' | 'restart' | 'revoke' | 'peer'
) {
  return enqueue(async () => {
    const database = getDatabase();
    let committed: Saved | undefined;
    let remainingProblems: string[] | undefined;
    const host = hosts.get(database);
    const result = await database.transaction(async (tx) => {
      // Removing access must succeed even if a different saved row needs repair.
      if (mode === 'revoke') {
        return change(tx);
      }
      const before = await requiredReplyFamilies(tx);
      const now = Date.now();
      const previousProblems = isRepairingSavedSettings()
        ? validationProblems(await readSettings(tx), now)
        : undefined;
      const value = await change(tx);
      if (value !== unchanged) {
        committed = await readSettings(tx);
        if (previousProblems?.size) {
          const problems = validationProblems(committed, now);
          if (
            problems.size &&
            problems.size < previousProblems.size &&
            problems.isSubsetOf(previousProblems)
          ) {
            remainingProblems = [...problems];
          }
        }
        if (!remainingProblems) {
          const settings = tunnelSettings(committed, options(), now);
          if (mode === 'interface') {
            await checkInterface(database, settings);
          }
        }
        if (mode === 'interface' && committed.network.firewallEnabled) {
          await connection(database).manager.check(committed.network.name, {
            filterTables: true,
            disableIpv6: WG_ENV.DISABLE_IPV6,
          });
        }
      }
      const added = (await requiredReplyFamilies(tx)).difference(before);
      if (added.size) {
        await checkReplies(
          connection(database).manager,
          (await tx.interfaces.get()).name,
          added
        );
      }
      return value;
    });
    if (host && remainingProblems) {
      host.failure = { kind: 'restart', message: remainingProblems.join('. ') };
      return result;
    }
    if (result !== unchanged || hosts.get(database)?.retry) {
      if (mode === 'revoke') {
        await applyRevocation(database, result);
      } else {
        await apply(database, { restart: mode === 'restart', committed });
      }
    }
    return result;
  });
}

async function applyRevocation<T>(database: DatabaseStore, result: T) {
  let accessApplied = false;
  try {
    await apply(database, {
      onAccessApplied: () => {
        accessApplied = true;
      },
    });
  } catch (cause) {
    // Recovery removed the old tunnel, or Go acknowledged the reduced peer set.
    if (accessApplied) {
      return;
    }
    const host = hosts.get(database);
    if (host?.activeNetwork && host.servingInterface && host.manager) {
      // A route or endpoint error can follow a successful peer removal.
      // The manager checks the serving generation when reading its peers.
      try {
        const allowed = new Set(
          activeClients(await database.clients.getAll(), Date.now()).map(
            (peer) => peer.publicKey
          )
        );
        const live = await host.manager.peerStats(
          host.servingInterface.network.name
        );
        if (live.every((peer) => allowed.has(peer.publicKey))) {
          return;
        }
      } catch {
        // A failed dump leaves live access unconfirmed.
      }
    }
    throw createError({
      status: 503,
      message: `Change saved. Live access removal is pending. ${cause instanceof Error ? cause.message : String(cause)}`,
      data: { committed: true, result },
      cause,
    });
  }
}

async function checkInterface(
  database: DatabaseStore,
  settings: ReturnType<typeof tunnelSettings>
) {
  const { name, device, clients, mtu } = settings;
  if (device.amnezia) {
    await connection(database).manager.check(name, {
      device: { amnezia: device.amnezia },
      mtu,
      clients: clients.map(({ publicKey, serverEndpoint }) => ({
        publicKey,
        serverEndpoint,
      })),
    });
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
    const retry = hosts.get(database)?.retry;
    if (changed || retry === 'sync' || retry === 'start') {
      await apply(database);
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
    if (network.h1 === '0') {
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

export function stop() {
  return enqueue(async () => {
    const database = getDatabase();
    const host = hosts.get(database);
    hosts.delete(database);
    clearTimeout(host?.timer);
    await host?.manager?.close();
  });
}
