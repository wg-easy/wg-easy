import { isIPv6 } from 'is-ip';
import isCidr from 'is-cidr';

import { serverAmnezia, validateTunnelSettings } from './tunnelValidation';
import { isExpired } from './policies';

import type { Repositories } from '#db/store';
import {
  AllowedIpEntrySchema,
  SavedEndpointSchema,
  controlStringRefine,
  matchesFirewallDestination,
  minimumIpv6Mtu,
  savedEndpointValue,
} from '#shared/contracts/validation';

export async function readSettings(tx: Repositories, enablingFirewall = false) {
  const network = await tx.interfaces.get();
  const clients = await tx.clients.getTunnelPeers();
  const defaultAllowedIps =
    network.firewallEnabled || enablingFirewall
      ? (await tx.userConfigs.get()).defaultAllowedIps
      : [];
  return { network, clients, defaultAllowedIps, hooks: await tx.hooks.get() };
}

export type Saved = Awaited<ReturnType<typeof readSettings>>;

export type CheckSavedSettings = (
  saved: Record<string, unknown>
) => Promise<void>;

// Older versions accepted scoped IPv6 prefixes. Only omit recognized IPv6
// entries so malformed IPv4 destinations still reach validation.
function isIpv6Prefix(value: string) {
  return isIPv6(value) || isCidr.v6(value);
}

export function withoutIpv6Entries(entries: string[], matches = isIpv6Prefix) {
  if (!Array.isArray(entries)) {
    return entries;
  }
  return entries.filter(
    (entry) => !(typeof entry === 'string' && matches(entry))
  );
}

export function withoutIpv6FirewallRules(rules: string[]) {
  return withoutIpv6Entries(rules, (rule) =>
    matchesFirewallDestination(rule, isIpv6Prefix)
  );
}

function savedFirewallDestinations(rows: string[], enableIpv6: boolean) {
  if (!Array.isArray(rows)) {
    return rows;
  }
  return rows.flatMap((row) => {
    if (!controlStringRefine.safeParse(row).success) {
      return [row];
    }
    // 15.5 extracted the port and protocol before selecting ip(6)tables.
    const rule =
      /^(?:\[([^\]]+)\](?::(\d+))?|([^:]+):(\d+))(\/(?:tcp|udp))?$/.exec(row);
    const address = rule?.[1] ?? rule?.[3] ?? row;
    const port = rule?.[2] ?? rule?.[4];
    const protocol = rule?.[5] ?? '';
    if ((protocol && !port) || (port && (+port < 1 || +port > 65535))) {
      return [row];
    }
    // The family was selected before the shell split the unquoted -d value.
    // Accept exactly one destination argument, including an xtables list.
    const ipv6 = isIPv6(address.split('/', 1)[0]!);
    const words = address.split(' ').filter(Boolean);
    if (words.length !== 1) {
      return [row];
    }
    const destinations = words[0]!.split(',').map((entry) =>
      // xtables read a leading zero as octal for both address families.
      entry.replace(/\/(0[0-7]+)$/, (_, bits) => `/${parseInt(bits, 8)}`)
    );
    if (ipv6 && !enableIpv6) {
      return destinations.every(isIpv6Prefix) ? [] : [row];
    }
    return destinations.every(
      (entry) =>
        AllowedIpEntrySchema.safeParse(entry).success &&
        entry.includes(':') === ipv6
    )
      ? destinations.map((entry) =>
          port
            ? `${ipv6 ? `[${entry}]` : entry}:${Number(port)}${protocol}`
            : entry
        )
      : [row];
  });
}

// The old exporter joined every row on one AllowedIPs line. Its first
// comment therefore hides the remaining rows as well as the rest of that row.
export function savedSiteRoutes(rows: string[], enableIpv6: boolean) {
  if (!Array.isArray(rows)) {
    return rows;
  }
  const commentRow = rows.findIndex(
    (row) => typeof row === 'string' && row.includes('#')
  );
  let hasRemoval = false;
  const routes = rows.flatMap((row, i) => {
    // A control character anywhere in the saved row is invalid.
    if (!controlStringRefine.safeParse(row).success) {
      return [row];
    }
    if (commentRow !== -1 && i > commentRow) {
      return [];
    }
    const value = i === commentRow ? row.slice(0, row.indexOf('#')) : row;
    // wg(8) removed ASCII spaces, accepted '+' for an addition and read
    // each CIDR length in base ten.
    const prefixes = value
      .replaceAll(' ', '')
      .split(',')
      .map((site) => {
        hasRemoval ||= site.startsWith('-');
        return site.replace(/^\+/, '').replace(/\/0+(?=\d)/, '/');
      });
    const sites = enableIpv6 ? prefixes : withoutIpv6Entries(prefixes);
    // A malformed list grants no partial routes during access reconciliation.
    if (!sites.every((site) => AllowedIpEntrySchema.safeParse(site).success)) {
      return [row];
    }
    return sites;
  });
  // A subtraction can undo an addition in any preceding row. Keep the
  // unsupported line together so partial reconciliation cannot grant it.
  return hasRemoval
    ? [rows.filter((row) => typeof row === 'string').join(', ')]
    : routes;
}

export function activeClients(
  clients: Saved['clients'],
  now: number,
  enableIpv6: boolean
) {
  const active = clients.filter(
    (client) => client.enabled && !isExpired(client.expiresAt, now)
  );
  return active.map((client) => ({
    ...client,
    serverAllowedIps: savedSiteRoutes(client.serverAllowedIps, enableIpv6),
  }));
}

export function activeSettings(saved: Saved, now: number, enableIpv6: boolean) {
  const { ipv6Cidr } = saved.network;
  if (!enableIpv6 && ipv6Cidr.includes('%') && isCidr.v6(ipv6Cidr)) {
    // Older versions accepted a zone on the saved pool. Hooks still expand
    // its network prefix on IPv4-only servers.
    saved = {
      ...saved,
      network: { ...saved.network, ipv6Cidr: ipv6Cidr.replace(/%[^/]+/, '') },
    };
  }
  const clients = activeClients(saved.clients, now, enableIpv6);
  if (!saved.network.firewallEnabled) {
    return { ...saved, clients };
  }
  return {
    ...saved,
    defaultAllowedIps: savedFirewallDestinations(
      saved.defaultAllowedIps,
      enableIpv6
    ),
    clients: clients.map((client) => {
      if (client.firewallIps?.length) {
        if (enableIpv6) {
          return client;
        }
        const firewallIps = withoutIpv6FirewallRules(client.firewallIps);
        // An explicit IPv6-only override grants no IPv4 access. An empty
        // override on its own would fall through to the client's routes.
        return {
          ...client,
          firewallIps,
          allowedIps: firewallIps.length ? client.allowedIps : [],
        };
      }
      return {
        ...client,
        allowedIps:
          client.allowedIps &&
          savedFirewallDestinations(client.allowedIps, enableIpv6),
      };
    }),
  };
}

export function tunnelSettings(
  saved: Saved,
  options: {
    kind: 'wireguard' | 'amneziawg';
    enableIpv6: boolean;
    uiPort: string;
  },
  now = Date.now()
) {
  const { kind, enableIpv6, uiPort } = options;
  const active = activeSettings(saved, now, enableIpv6);
  validateTunnelSettings(active);
  const { network, hooks, clients, defaultAllowedIps } = active;
  const savedMtu = network.mtu;
  const mtu =
    enableIpv6 && savedMtu !== null
      ? Math.max(minimumIpv6Mtu, savedMtu)
      : savedMtu;
  return {
    name: network.name,
    kind,
    network: {
      uplink: network.device,
      ipv4Cidr: network.ipv4Cidr,
      ipv6Cidr: network.ipv6Cidr,
      uiPort,
    },
    device: {
      privateKey: network.privateKey,
      listenPort: network.port,
      amnezia: kind === 'amneziawg' ? serverAmnezia(network) : undefined,
    },
    clients: clients.map((client) => ({
      id: client.id,
      name: client.name,
      publicKey: client.publicKey,
      preSharedKey: client.preSharedKey,
      ...peerEndpoint(client.serverEndpoint),
      ipv4Address: client.ipv4Address,
      ipv6Address: client.ipv6Address,
      serverAllowedIps: client.serverAllowedIps,
      allowedIps: client.allowedIps,
      ...(network.firewallEnabled && { firewallIps: client.firewallIps }),
    })),
    firewall: network.firewallEnabled
      ? { enabled: true as const, defaultAllowedIps }
      : { enabled: false as const },
    mtu,
    routingTable: network.routingTable,
    disableIpv6: !enableIpv6,
    hooks: {
      preUp: hooks.preUp,
      postUp: hooks.postUp,
      preDown: hooks.preDown,
      postDown: hooks.postDown,
    },
  };
}

// wg(8) accepted port zero. Keep the saved spelling in the export, and
// let authenticated traffic establish the peer's usable transport address.
function peerEndpoint(saved: string | null) {
  return saved && /:0+$/.test(savedEndpointValue(saved))
    ? { serverEndpoint: null, exportEndpoint: saved }
    : { serverEndpoint: saved };
}

// Old rows can contain a broken endpoint or site. Preserve their text in the
// exported file while sending only usable prefixes to access reconciliation.
export function peerAccessSettings(
  saved: Saved,
  options: Parameters<typeof tunnelSettings>[1]
) {
  const exportFields: Record<
    number,
    { endpoint?: string; invalidSites?: string[] }
  > = {};
  const now = Date.now();
  const clients = activeClients(saved.clients, now, options.enableIpv6).map(
    (client) => {
      const validSites: string[] = [];
      const invalidSites: string[] = [];
      for (const site of client.serverAllowedIps) {
        if (AllowedIpEntrySchema.safeParse(site).success) {
          validSites.push(site);
        } else if (typeof site === 'string') {
          invalidSites.push(site);
        }
      }
      const invalidEndpoint =
        client.serverEndpoint !== null &&
        !SavedEndpointSchema.safeParse(client.serverEndpoint).success;
      if (invalidEndpoint || invalidSites.length) {
        exportFields[client.id] = {
          endpoint: invalidEndpoint ? client.serverEndpoint! : undefined,
          invalidSites,
        };
      }
      return {
        ...client,
        serverAllowedIps: validSites,
        serverEndpoint: invalidEndpoint ? null : client.serverEndpoint,
      };
    }
  );
  return {
    settings: tunnelSettings({ ...saved, clients }, options, now),
    exportFields,
  };
}
