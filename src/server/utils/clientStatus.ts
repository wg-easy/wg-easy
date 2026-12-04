import { isExpired } from '#server/features/vpn/policies';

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
    return {
      ...client,
      statsAvailable: clientStatsAvailable(client, statuses, status, now),
      latestHandshakeAt: status?.latestHandshakeAt ?? null,
      endpoint: status?.endpoint ?? null,
      transferRx: status?.transferRx ?? null,
      transferTx: status?.transferTx ?? null,
    };
  });
}
