import { amneziaSettings } from './configuration';
import { isExpired } from './policies';
import { renumberClients } from './subnets';

import type { Repositories } from '#db/store';
import { assertSubnetCapacity } from '#server/utils/ip';
import { minimumIpv6Mtu, MtuSchema } from '#shared/contracts/validation';

export async function readSettings(tx: Repositories, renumber = false) {
  const network = await tx.interfaces.get();
  const clients = await tx.clients.getAll();
  if (renumber) {
    assertSubnetCapacity(network, clients.length);
    await renumberClients(tx, clients, network);
  }
  const defaultAllowedIps = network.firewallEnabled
    ? (await tx.userConfigs.get()).defaultAllowedIps
    : [];
  return { network, clients, defaultAllowedIps, hooks: await tx.hooks.get() };
}

type Saved = Awaited<ReturnType<typeof readSettings>>;

export function tunnelSettings(
  saved: Saved,
  options: {
    kind: 'wireguard' | 'amneziawg';
    enableIpv6: boolean;
    uiPort: string;
  }
) {
  const { network, hooks } = saved;
  const now = Date.now();
  const clients = saved.clients.filter(
    (client) => client.enabled && !isExpired(client.expiresAt, now)
  );
  const { kind, enableIpv6, uiPort } = options;
  const savedMtu = MtuSchema.parse(network.mtu);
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
      amnezia: kind === 'amneziawg' ? amneziaSettings(network) : undefined,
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
