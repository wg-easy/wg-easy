import { sha256 } from 'js-sha256';
import type { TypedInternalResponse } from 'nitropack/types';

type ApiClient = TypedInternalResponse<
  '/api/client',
  unknown,
  'get'
>['clients'][number];
type TrafficSeries = { name: string; data: number[] }[];
type TrafficSampleOptions = { updateCharts: boolean; elapsedSeconds: number };

export type LocalClient = ApiClient & {
  avatar?: string;
  transferRxCurrent: number;
  transferTxCurrent: number;
  transferRxSeries: TrafficSeries;
  transferTxSeries: TrafficSeries;
};

function trafficBaseline(client: ApiClient, previous?: LocalClient) {
  if (
    !previous ||
    previous.transferRx === null ||
    previous.transferTx === null
  ) {
    return;
  }
  // WireGuard resets both counters when it recreates a peer.
  if (
    client.publicKey !== previous.publicKey ||
    (client.transferRx !== null && client.transferRx < previous.transferRx) ||
    (client.transferTx !== null && client.transferTx < previous.transferTx)
  ) {
    return { transferRx: 0, transferTx: 0 };
  }
  return { transferRx: previous.transferRx, transferTx: previous.transferTx };
}

function sampleTraffic(
  name: string,
  total: number | null,
  previousTotal: number | undefined,
  previousSeries: TrafficSeries = [],
  { updateCharts, elapsedSeconds }: TrafficSampleOptions
) {
  const current =
    total === null || previousTotal === undefined || elapsedSeconds <= 0
      ? 0
      : (total - previousTotal) / elapsedSeconds;
  if (!updateCharts) {
    return { current, series: previousSeries };
  }

  const history = previousSeries[0]?.data ?? Array<number>(50).fill(0);
  return { current, series: [{ name, data: [...history.slice(1), current] }] };
}

export function toLocalClients(
  clients: ApiClient[],
  previousClients: LocalClient[] | null,
  options: TrafficSampleOptions
): LocalClient[] {
  // Only the displayed page supplies baselines; returning to a page starts fresh.
  const previousById = new Map(
    previousClients?.map((client) => [client.id, client])
  );
  return clients.map((client) => {
    const previous = previousById.get(client.id);
    const baseline = trafficBaseline(client, previous);
    const rx = sampleTraffic(
      'Rx',
      client.transferRx,
      baseline?.transferRx,
      previous?.transferRxSeries,
      options
    );
    const tx = sampleTraffic(
      'Tx',
      client.transferTx,
      baseline?.transferTx,
      previous?.transferTxSeries,
      options
    );
    const avatar =
      client.name.includes('@') && client.name.includes('.')
        ? `https://gravatar.com/avatar/${sha256(client.name.toLowerCase().trim())}.jpg`
        : undefined;
    return {
      ...client,
      avatar,
      transferRxCurrent: rx.current,
      transferTxCurrent: tx.current,
      transferRxSeries: rx.series,
      transferTxSeries: tx.series,
    };
  });
}
