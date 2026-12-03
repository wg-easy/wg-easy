import { parseCidr } from 'cidr-tools';

import type { ClientType } from '#db/repositories/client/types';
import type { Repositories } from '#db/store';
import type { InterfaceCidrUpdateType } from '#shared/contracts/interface';
import {
  isClientAddress,
  nextIPFromUsedAddresses,
  normalizeStoredAddress,
} from '#server/utils/ip';

export async function changeCidr(
  tx: Repositories,
  cidrs: InterfaceCidrUpdateType
) {
  await tx.interfaces.update(cidrs);
  const clients = await tx.clients.getAll();
  await renumberClients(tx, clients, cidrs);
  return clients;
}

type PeerAddress = Pick<ClientType, 'id' | 'ipv4Address' | 'ipv6Address'>;

/** Reserve usable addresses before assigning any replacements. */
export function replacementAddresses(
  clients: PeerAddress[],
  cidrs: InterfaceCidrUpdateType
) {
  const changes = new Map<number, Partial<Omit<PeerAddress, 'id'>>>();
  for (const family of ['ipv4', 'ipv6'] as const) {
    const pool = parseCidr(cidrs[`${family}Cidr`]);
    const field = `${family}Address` as const;
    const used = new Set<string>();
    const moved = [];
    for (const client of clients) {
      const address = normalizeStoredAddress(client[field]);
      if (address && isClientAddress(address, pool) && !used.has(address)) {
        used.add(address);
      } else {
        moved.push(client);
      }
    }
    for (const client of moved) {
      const address = nextIPFromUsedAddresses(pool, used);
      used.add(address);
      changes.set(client.id, { ...changes.get(client.id), [field]: address });
    }
  }
  return changes;
}

export async function renumberClients(
  tx: Repositories,
  clients: PeerAddress[],
  cidrs: InterfaceCidrUpdateType
) {
  const changes = replacementAddresses(clients, cidrs);
  for (const client of clients) {
    const update = changes.get(client.id);
    if (update) {
      await tx.clients.update(client.id, update);
      Object.assign(client, update);
    }
  }
}
