import { readFileSync } from 'node:fs';

import { isIPv4, isIPv6 } from 'is-ip';
import isCidr from 'is-cidr';

import { serverAmnezia, validateTunnelSettings } from './tunnelValidation';
import { expiryTime, isExpired } from './policies';

import { normalizePrefix, normalizeStoredAddress } from '#server/utils/ip';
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

// Read the container's local aliases once per snapshot, only if a saved
// fallback uses one. xtables selected the IPv4 table for hostnames.
function ipv4HostAliases() {
  const aliases = new Map<string, string[]>();
  let hosts: string;
  try {
    hosts = readFileSync('/etc/hosts', 'utf8');
  } catch {
    return aliases;
  }
  // The 15.5 Alpine resolver read 512-byte lines and required whitespace
  // around each alias. Skip ambiguous long or unterminated records.
  for (const line of hosts.split('\n').slice(0, -1)) {
    if (Buffer.byteLength(line) + 1 >= 512 || line.includes('\0')) {
      continue;
    }
    const [address, ...names] = line
      .split('#', 1)[0]!
      .replace(/[ \t\r\n]+$/, '')
      .split(/[ \t]+/);
    if (!address || !isIPv4(address)) {
      continue;
    }
    for (const name of names) {
      const addresses = aliases.get(name) ?? [];
      // musl returns at most 48 addresses per lookup, including duplicates.
      if (addresses.length < 48) {
        addresses.push(address);
      }
      aliases.set(name, addresses);
    }
  }
  return aliases;
}

function savedIpv4Destinations(
  entry: string,
  lookup?: (name: string) => string[] | undefined
) {
  const [host, mask, extra] = entry.split('/');
  if (!host || extra !== undefined) {
    return [entry];
  }
  let suffix = mask === undefined ? '' : `/${mask}`;
  if (mask && isIPv4(mask)) {
    const bits = mask
      .split('.')
      .map((octet) => Number(octet).toString(2).padStart(8, '0'))
      .join('');
    if (!/^1*0*$/.test(bits)) {
      return [entry];
    }
    suffix = `/${bits.lastIndexOf('1') + 1}`;
  }
  if (isIPv4(host)) {
    return [host + suffix];
  }
  // Numeric forms take precedence over aliases in xtables. Only substitute
  // a local name when its spelling can unambiguously denote a hostname.
  if (
    /^[a-z\d_][a-z\d_.-]*$/i.test(host) &&
    !/^(?:\d+|0x[\da-f]+)(?:\.(?:\d+|0x[\da-f]+))*$/i.test(host)
  ) {
    const addresses = lookup?.(host);
    if (addresses) {
      return Array.from(new Set(addresses), (address) => address + suffix);
    }
  }
  return [entry];
}

function savedFirewallDestinations(
  rows: string[],
  enableIpv6: boolean,
  lookup?: (name: string) => string[] | undefined
) {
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
    const destinations = words[0]!.split(',').flatMap((entry) => {
      // xtables read a leading zero as octal for both address families.
      const prefix = entry.replace(
        /\/(0[0-7]+)$/,
        (_, bits) => `/${parseInt(bits, 8)}`
      );
      return ipv6 ? [prefix] : savedIpv4Destinations(prefix, lookup);
    });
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
  const withdrawn = new Set<string>();
  const withdrawnClaims = new Set<string>();
  if (!Array.isArray(rows)) {
    return { sites: rows, withdrawn, withdrawnClaims };
  }
  const commentRow = rows.findIndex(
    (row) => typeof row === 'string' && row.includes('#')
  );
  let hasRemoval = false;
  let invalid = false;
  const routes = rows.flatMap((row, i) => {
    // A control character anywhere in the saved row is invalid.
    if (!controlStringRefine.safeParse(row).success) {
      invalid = true;
      return [row];
    }
    if (commentRow !== -1 && i > commentRow) {
      return [];
    }
    const value = i === commentRow ? row.slice(0, row.indexOf('#')) : row;
    const tokens = value.replaceAll(' ', '').split(',');
    const sites: string[] = [];
    let valid = true;
    for (const token of tokens) {
      const remove = token.startsWith('-');
      hasRemoval ||= remove;
      const site = token.replace(/^[+-]/, '').replace(/\/0+(?=\d)/, '/');
      if (!enableIpv6 && isIpv6Prefix(site)) {
        continue;
      }
      valid &&= AllowedIpEntrySchema.safeParse(site).success;
      sites.push(remove ? `-${site}` : site);
    }
    if (!valid) {
      invalid = true;
      return [row];
    }
    return sites;
  });
  if (!hasRemoval) {
    return { sites: routes, withdrawn, withdrawnClaims };
  }
  // With a malformed signed line, granting even earlier rows could undo a removal.
  if (invalid) {
    return {
      sites: [rows.filter((row) => typeof row === 'string').join(', ')],
      withdrawn,
      withdrawnClaims,
    };
  }
  const sites = new Map<string, string>();
  for (const route of routes) {
    if (route.startsWith('-')) {
      const prefix = normalizePrefix(route.slice(1));
      withdrawn.add(prefix);
      if (sites.delete(prefix)) {
        withdrawnClaims.add(prefix);
      }
    } else {
      const prefix = normalizePrefix(route);
      sites.set(prefix, route);
      withdrawn.delete(prefix);
      withdrawnClaims.delete(prefix);
    }
  }
  return { sites: [...sites.values()], withdrawn, withdrawnClaims };
}

type PeerRoutes = Pick<
  Saved['clients'][number],
  'serverAllowedIps' | 'ipv4Address' | 'ipv6Address' | 'expiresAt'
>;

export function clientsWithSiteRoutes<T extends PeerRoutes>(
  clients: T[],
  enableIpv6: boolean,
  includeFutureOwners = false
) {
  // Process later peers first. An add-then-remove displaced the previous
  // owner, whereas removing a prefix this peer never held was a no-op.
  const withdrawnUntil = new Map<string, number>();
  return clients
    .toReversed()
    .map((client) => {
      const { sites, withdrawn, withdrawnClaims } = savedSiteRoutes(
        client.serverAllowedIps,
        enableIpv6
      );
      const until = includeFutureOwners
        ? expiryTime(client.expiresAt)
        : Infinity;
      const serverAllowedIps =
        !withdrawnUntil.size || !Array.isArray(sites)
          ? sites
          : sites.filter(
              (site) =>
                !AllowedIpEntrySchema.safeParse(site).success ||
                (withdrawnUntil.get(normalizePrefix(site)) ?? -Infinity) < until
            );
      const withdrawnHosts: string[] = [];
      if (withdrawn.size) {
        // The exporter adds the assigned hosts before the saved site routes.
        for (const host of [
          `${normalizeStoredAddress(client.ipv4Address)}/32`,
          `${normalizeStoredAddress(client.ipv6Address)}/128`,
        ]) {
          if (withdrawn.has(host)) {
            withdrawnHosts.push(host);
            withdrawnClaims.add(host);
          }
        }
      }
      for (const prefix of withdrawnClaims) {
        withdrawnUntil.set(
          prefix,
          Math.max(until, withdrawnUntil.get(prefix) ?? -Infinity)
        );
      }
      return {
        ...client,
        serverAllowedIps,
        ...(withdrawnHosts.length && { withdrawnHosts }),
      };
    })
    .reverse();
}

export function activeClients(
  clients: Saved['clients'],
  now: number,
  enableIpv6: boolean,
  includeFutureOwners = false
) {
  const active = clients.filter(
    (client) => client.enabled && !isExpired(client.expiresAt, now)
  );
  return clientsWithSiteRoutes(active, enableIpv6, includeFutureOwners);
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
  let aliases: ReturnType<typeof ipv4HostAliases> | undefined;
  const lookup = (name: string) => (aliases ??= ipv4HostAliases()).get(name);
  const usesDefaults = clients.some(
    (client) => !client.firewallIps?.length && client.allowedIps === null
  );
  return {
    ...saved,
    defaultAllowedIps: savedFirewallDestinations(
      saved.defaultAllowedIps,
      enableIpv6,
      usesDefaults ? lookup : undefined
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
          savedFirewallDestinations(client.allowedIps, enableIpv6, lookup),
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
      ...(client.withdrawnHosts && { withdrawnHosts: client.withdrawnHosts }),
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
