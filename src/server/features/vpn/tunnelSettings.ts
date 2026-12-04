import { isIPv6 } from 'is-ip';
import isCidr from 'is-cidr';

import { serverAmnezia, validateTunnelSettings } from './tunnelValidation';
import { isExpired } from './policies';

import type { Repositories } from '#db/store';
import type { InterfaceType } from '#db/repositories/interface/types';
import {
  AllowedIpEntrySchema,
  EndpointSchema,
  minimumIpv6Mtu,
} from '#shared/contracts/validation';

export async function readSettings(tx: Repositories, proposed?: InterfaceType) {
  const network = proposed ?? (await tx.interfaces.get());
  const clients = await tx.clients.getAll();
  const defaultAllowedIps = network.firewallEnabled
    ? (await tx.userConfigs.get()).defaultAllowedIps
    : [];
  return { network, clients, defaultAllowedIps, hooks: await tx.hooks.get() };
}

export type Saved = Awaited<ReturnType<typeof readSettings>>;

export type CheckSavedSettings = (
  saved: Record<string, unknown>
) => Promise<void>;

// Older versions accepted scoped IPv6 sites. Only omit recognized IPv6
// addresses and prefixes so malformed IPv4 sites still reach validation.
export function withoutIpv6Sites(sites: string[]) {
  if (!Array.isArray(sites)) {
    return sites;
  }
  return sites.filter(
    (site) => !(typeof site === 'string' && (isIPv6(site) || isCidr.v6(site)))
  );
}

export function activeClients(
  clients: Saved['clients'],
  now: number,
  enableIpv6: boolean
) {
  const active = clients.filter(
    (client) => client.enabled && !isExpired(client.expiresAt, now)
  );
  return enableIpv6
    ? active
    : active.map((client) => ({
        ...client,
        serverAllowedIps: withoutIpv6Sites(client.serverAllowedIps),
      }));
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
  const { network, hooks } = saved;
  const { kind, enableIpv6, uiPort } = options;
  const clients = activeClients(saved.clients, now, enableIpv6);
  validateTunnelSettings(saved, clients);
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
      serverEndpoint: client.serverEndpoint,
      ipv4Address: client.ipv4Address,
      ipv6Address: client.ipv6Address,
      serverAllowedIps: client.serverAllowedIps,
      allowedIps: client.allowedIps,
      ...(network.firewallEnabled && { firewallIps: client.firewallIps }),
    })),
    firewall: network.firewallEnabled
      ? { enabled: true as const, defaultAllowedIps: saved.defaultAllowedIps }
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
        !EndpointSchema.safeParse(client.serverEndpoint).success;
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
