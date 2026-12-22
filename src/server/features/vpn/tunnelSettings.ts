import { serverAmnezia, validateTunnelSettings } from './tunnelValidation';
import { isExpired } from './policies';

import type { Repositories } from '#db/store';
import {
  AllowedIpEntrySchema,
  EndpointSchema,
  minimumIpv6Mtu,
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

export function activeClients(clients: Saved['clients'], now: number) {
  return clients.filter(
    (client) => client.enabled && !isExpired(client.expiresAt, now)
  );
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
  const clients = activeClients(saved.clients, now);
  const { kind, enableIpv6, uiPort } = options;
  validateTunnelSettings(saved, clients, enableIpv6);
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
      // Hooks and DNS can outlive a peer on any startup or restoration.
      ...(client.expiresAt && { grantExpiresAt: Date.parse(client.expiresAt) }),
      name: client.name,
      publicKey: client.publicKey,
      preSharedKey: client.preSharedKey,
      serverEndpoint: client.serverEndpoint,
      ipv4Address: client.ipv4Address,
      ipv6Address: client.ipv6Address,
      serverAllowedIps: client.serverAllowedIps,
      allowedIps: client.allowedIps,
      firewallIps: client.firewallIps,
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

// Keep malformed legacy values in SQLite for repair. Every consumer of the
// fallback snapshot gets only the usable fields of each active peer.
export function peerAccessSettings(
  saved: Saved,
  options: Parameters<typeof tunnelSettings>[1]
) {
  const now = Date.now();
  const clients = activeClients(saved.clients, now).map((client) => ({
    ...client,
    serverAllowedIps: client.serverAllowedIps.filter(
      (site) => AllowedIpEntrySchema.safeParse(site).success
    ),
    serverEndpoint:
      client.serverEndpoint &&
      EndpointSchema.safeParse(client.serverEndpoint).success
        ? client.serverEndpoint
        : null,
  }));
  return tunnelSettings({ ...saved, clients }, options, now);
}
