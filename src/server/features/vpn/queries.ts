import { authorize, authorizeClient, type Actor } from './policies';
import { peerStats } from './lifecycle';

import { getDatabase } from '#db';
import type { ClientQueryType } from '#shared/contracts/client';
import {
  clientStatsAvailable,
  mergeClientStatuses,
} from '#server/utils/clientStatus';
import { roles } from '#shared/utils/permissions';
import { isPeerConnected } from '#shared/utils/time';

async function readPeerStats(required = false) {
  const { name } = await getDatabase().interfaces.get();
  try {
    return await peerStats(name);
  } catch (error) {
    // Administrators still need the stored settings to repair a failed start.
    if (required) {
      throw error;
    }
    return null;
  }
}

function withExpiryInstant<T extends { expiresAt: string | null }>(client: T) {
  // Interpret offset-free legacy values in the timezone that enforces expiry.
  return {
    ...client,
    expiresAtInstant:
      client.expiresAt === null ? null : new Date(client.expiresAt).toJSON(),
  };
}

export async function list(actor: Actor, query: ClientQueryType) {
  authorize(actor, 'clients', 'custom');
  const filterByHandshake =
    query.status === 'online' || query.status === 'offline';
  const peers = await readPeerStats(filterByHandshake);
  const timestamp = Date.now();
  const matchingPeerKeys =
    filterByHandshake && peers
      ? peers
          .filter(
            (peer) =>
              isPeerConnected(peer, timestamp) === (query.status === 'online')
          )
          .map((peer) => peer.publicKey)
      : [];
  const result = await getDatabase().clients.getPage(
    query,
    actor.role === roles.ADMIN ? undefined : actor.id,
    matchingPeerKeys,
    timestamp
  );
  return {
    ...result,
    clients: mergeClientStatuses(result.clients, peers, timestamp).map(
      withExpiryInstant
    ),
  };
}

export async function get(actor: Actor, id: number) {
  const client = authorizeClient(
    actor,
    'view',
    await getDatabase().clients.getPublic(id)
  );
  const peers = await readPeerStats();
  const peer = peers?.find((peer) => peer.publicKey === client.publicKey);
  return {
    ...withExpiryInstant(client),
    endpoint: peer?.endpoint,
    statsAvailable: clientStatsAvailable(client, peers, peer, Date.now()),
  };
}
