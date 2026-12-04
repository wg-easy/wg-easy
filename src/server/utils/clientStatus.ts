import { isExpired } from '#server/features/vpn/policies';
import { isPeerConnected } from '#shared/utils/time';

type StatusFields = {
  publicKey: string;
  latestHandshakeAt: Date | null;
  endpoint: string | null;
  transferRx: number | null;
  transferTx: number | null;
};

type Client = { publicKey: string; enabled: boolean; expiresAt: string | null };

export function clientStatsAvailable(
  client: Client,
  statuses: readonly StatusFields[] | null,
  status: StatusFields | undefined,
  now: number
) {
  return (
    statuses !== null &&
    (status !== undefined ||
      !client.enabled ||
      isExpired(client.expiresAt, now))
  );
}

function connectionStatus(
  client: Client,
  status: StatusFields | undefined,
  statsAvailable: boolean,
  now: number
) {
  if (!client.enabled) {
    return 'disabled';
  }
  if (status) {
    return isPeerConnected(status, now) ? 'online' : 'offline';
  }
  // Expiry is the only expected reason for an enabled peer to be absent.
  return statsAvailable ? 'expired' : 'unavailable';
}

export function mergeClientStatuses<T extends Client>(
  clients: T[],
  statuses: readonly StatusFields[] | null,
  now: number
) {
  const byPublicKey = new Map(
    statuses?.map((status) => [status.publicKey, status])
  );
  return clients.map((client) => {
    const status = byPublicKey.get(client.publicKey);
    const statsAvailable = clientStatsAvailable(client, statuses, status, now);
    return {
      ...client,
      statsAvailable,
      connectionStatus: connectionStatus(client, status, statsAvailable, now),
      latestHandshakeAt: status?.latestHandshakeAt ?? null,
      endpoint: status?.endpoint ?? null,
      transferRx: status?.transferRx ?? null,
      transferTx: status?.transferTx ?? null,
    };
  });
}
