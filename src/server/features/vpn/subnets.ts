import { parseCidr } from 'cidr-tools';

import type { ClientType } from '#db/repositories/client/types';
import type { Repositories } from '#db/store';
import type { InterfaceCidrUpdateType } from '#shared/contracts/interface';
import {
  createClientAddressAllocator,
  isClientAddress,
  normalizeStoredAddress,
} from '#server/utils/ip';

export async function changeCidr(
  tx: Repositories,
  cidrs: InterfaceCidrUpdateType
) {
  await tx.interfaces.update(cidrs);
  const clients = await tx.clients.getAll();
  await renumberClients(tx, clients, replacementAddresses(clients, cidrs));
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
    const allocate = createClientAddressAllocator(pool, used);
    for (const client of moved) {
      changes.set(client.id, {
        ...changes.get(client.id),
        [field]: allocate(),
      });
    }
  }
  return changes;
}

export async function renumberClients(
  tx: Repositories,
  clients: PeerAddress[],
  changes: ReturnType<typeof replacementAddresses>,
  assertActive?: () => void
) {
  for (const client of clients) {
    const update = changes.get(client.id);
    if (update) {
      const { rowsAffected } = await tx.clients.update(client.id, update);
      assertActive?.();
      if (rowsAffected !== 1) {
        throw new Error('Could not publish every replacement client address');
      }
      Object.assign(client, update);
    }
  }
}
