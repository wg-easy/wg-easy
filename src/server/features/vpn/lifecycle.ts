import { isDeepStrictEqual } from 'node:util';

import { createError } from 'nuxt/server';

import { amneziaSettings } from './configuration';
import { isExpired } from './policies';
import { startTunnelManager, type Manager } from './tunnelManager';
import { readSettings, tunnelSettings } from './tunnelSettings';

import { getDatabase } from '#db';
import type { DatabaseStore, Repositories } from '#db/store';
import type { InterfaceType } from '#db/repositories/interface/types';
import type { InterfaceCidrUpdateType } from '#shared/contracts/interface';
import { MtuSchema, RoutingTableSchema } from '#shared/contracts/validation';
import { assertSubnetCapacity, normalizePrefix } from '#server/utils/ip';
import { wg } from '#server/utils/wgHelper';
import { WG_ENV } from '#server/utils/config';

type Host = {
  manager?: Manager;
  activeNetwork?: ReturnType<typeof stagedSettings>;
  retry?: 'start' | 'sync' | 'repair';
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

export function stageCidrs(cidrs: InterfaceCidrUpdateType) {
  return enqueue(() =>
    getDatabase().transaction(async (tx) => {
      assertSubnetCapacity(cidrs, await tx.clients.count());
      await tx.interfaces.update(cidrs);
    })
  );
}

export function interfaceStatus(saved: InterfaceType) {
  const host = hosts.get(getDatabase());
  const failure = host?.failure;
  const restartFailure = failure?.kind === 'sync' ? undefined : failure;
  return {
    restartRequired:
      !!restartFailure ||
      host?.retry === 'start' ||
      host?.retry === 'repair' ||
      (!!host?.activeNetwork &&
        !isDeepStrictEqual(host.activeNetwork, stagedSettings(saved))),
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
  const families = new Set<string>();
  if ((await tx.interfaces.get()).firewallEnabled) {
    for (const gateway of await tx.clients.getEnabledSiteGateways()) {
      for (const prefix of gateway.serverAllowedIps) {
        const ipv6 = prefix.includes(':');
        const address = ipv6 ? gateway.ipv6Address : gateway.ipv4Address;
        if (
          address &&
          !(ipv6 && WG_ENV.DISABLE_IPV6) &&
          normalizePrefix(prefix) !== normalizePrefix(address)
        ) {
          families.add(ipv6 ? 'IPv6' : 'IPv4');
        }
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

async function startSavedTunnel(
  database: DatabaseStore,
  host: Host,
  manager: Manager,
  manual: boolean
) {
  const network = await database.interfaces.get();
  const families = await database.transaction(requiredReplyFamilies);
  let checkedEndpoints:
    Awaited<ReturnType<Manager['prepareRestart']>> | undefined;
  host.retry = 'start';
  if (host.activeNetwork) {
    // Go needs the committed peers even when a restart prerequisite fails.
    const saved = await database.transaction((tx) => readSettings(tx));
    checkedEndpoints = await manager.prepareRestart(
      tunnelSettings(saved, options()),
      [...families]
    );
  }
  try {
    await manager.recover(network.name, manual);
  } catch (error) {
    if (error instanceof Error && 'status' in error && error.status === 503) {
      // Go has torn down this generation and recorded a hook inspection hold.
      delete host.activeNetwork;
      host.retry = 'repair';
      const saved = await database.transaction((tx) => readSettings(tx));
      await manager
        .saveHeldConfig(tunnelSettings(saved, options()))
        .catch((cause) =>
          console.error('Could not export held VPN settings', cause)
        );
    }
    throw error;
  }
  const wasRunning = !!host.activeNetwork;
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
  if (!wasRunning) {
    await checkReplies(manager, network.name, families);
  }
  const next = await database.transaction((tx) => readSettings(tx, true));
  const link = await manager.startTunnel({
    ...tunnelSettings(next, options()),
    checkedEndpoints,
  });
  host.activeNetwork = stagedSettings(next.network);
  return link.pendingRoutes;
}

async function apply(database: DatabaseStore, restart = false, manual = false) {
  const { host, manager } = connection(database);
  const startup = restart || !host.activeNetwork || host.retry === 'start';
  let pendingRoutes: string | undefined;
  try {
    if (startup) {
      pendingRoutes = await startSavedTunnel(database, host, manager, manual);
    } else {
      host.retry = 'sync';
      const saved = await database.transaction((tx) => readSettings(tx));
      await manager.applyTunnel(tunnelSettings(saved, options()));
    }
  } catch (error) {
    const routing =
      error instanceof Error &&
      'routingRestart' in error &&
      error.routingRestart === true;
    host.failure = {
      kind: routing ? 'routing' : startup ? 'restart' : 'sync',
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

export const unchanged = Symbol('unchanged');

export function commit<T>(
  change: (tx: Repositories) => Promise<T>,
  mode?: 'restart'
) {
  return enqueue(async () => {
    const database = getDatabase();
    const result = await database.transaction(async (tx) => {
      const before = await requiredReplyFamilies(tx);
      const value = await change(tx);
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
    if (result !== unchanged || hosts.get(database)?.retry) {
      await apply(database, mode === 'restart');
    }
    return result;
  });
}

export async function checkInterfaceAmnezia(
  tx: Repositories,
  network: InterfaceType
) {
  if (WG_ENV.WG_KIND === 'amneziawg') {
    await connection(getDatabase()).manager.check(network.name, {
      device: { amnezia: amneziaSettings(network) },
      mtu: network.mtu,
      clients: await tx.clients.getEnabledEndpoints(),
    });
  }
}

export async function checkFirewall() {
  const database = getDatabase();
  const { name } = await database.interfaces.get();
  try {
    await connection(database).manager.check(name, {
      filterTables: true,
      disableIpv6: WG_ENV.DISABLE_IPV6,
    });
  } catch (cause) {
    if (cause instanceof Error && 'status' in cause) {
      throw cause;
    }
    const tools = WG_ENV.DISABLE_IPV6 ? 'iptables' : 'iptables and ip6tables';
    throw createError({
      status: 400,
      statusText: `Per-Client Firewall requires ${tools} to be installed on the host system.`,
      cause,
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
  return enqueue(() => apply(getDatabase(), true, true));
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
      await apply(database, true);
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
