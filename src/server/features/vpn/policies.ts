import { containsCidr, parseCidr } from 'cidr-tools';
import { createError } from 'nuxt/server';

import { authorize } from '#server/features/authorization';
import type { Actor } from '#shared/contracts/identity';
import {
  isClientAddress,
  normalizeAddress,
  normalizeStoredAddress,
} from '#server/utils/ip';
import { isExpired } from '#shared/utils/time';

export { authorize, isExpired, type Actor };

export function authorizeClient<T extends { id: number; userId: number }>(
  actor: Actor,
  action: 'view' | 'update' | 'delete',
  client: T | undefined
) {
  // Check ownership first so a missing client does not disclose existence.
  authorize(actor, 'clients', action, client);
  if (!client) {
    throw createError({ status: 404, statusText: 'Client not found' });
  }
  return client;
}

export function assertClientEnabled(
  enabled: boolean,
  expiresAt: string | null
) {
  if (enabled && isExpired(expiresAt, Date.now())) {
    throw createError({
      status: 422,
      statusText: 'Client is expired. Please update the expiration date first.',
    });
  }
}

export function assertClientAddresses(
  settings: { ipv4Address: string; ipv6Address: string },
  current: { ipv4Address: string; ipv6Address: string },
  network: { ipv4Cidr: string; ipv6Cidr: string },
  otherClients: { ipv4Address: string; ipv6Address: string }[],
  repairing: boolean
) {
  const addresses = {
    ipv4Address: normalizeAddress(settings.ipv4Address),
    ipv6Address: normalizeAddress(settings.ipv6Address),
  };
  for (const version of [4, 6] as const) {
    const field = `ipv${version}Address` as const;
    const cidr = network[`ipv${version}Cidr`];
    // A failed cold start can leave the old peer address in a staged pool.
    // The next successful start commits its replacement address.
    const changed = addresses[field] !== normalizeStoredAddress(current[field]);
    if (repairing && !changed) {
      // Preserve the exact legacy spelling until publication. Normalizing
      // now can collide with another row that startup will renumber.
      addresses[field] = current[field];
      continue;
    }
    if (!containsCidr(cidr, addresses[field])) {
      if (changed) {
        throw createError({
          status: 422,
          statusText: `IPv${version} address is not within the CIDR range`,
        });
      }
    } else if (!isClientAddress(addresses[field], parseCidr(cidr))) {
      throw createError({
        status: 422,
        statusText: `IPv${version} address is reserved`,
      });
    }
    if (
      otherClients.some(
        (client) => normalizeStoredAddress(client[field]) === addresses[field]
      )
    ) {
      throw createError({
        status: 409,
        statusText: `IPv${version} address is already in use`,
      });
    }
  }
  return addresses;
}
