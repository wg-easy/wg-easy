import { createPinia, disposePinia, setActivePinia } from 'pinia';
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest';
import { computed, ref, toRaw, type ComputedRef } from 'vue';

import { useClientsStore } from '../../app/stores/clients';
import type { LocalClient } from '../../app/utils/client';

type Client = Pick<
  LocalClient,
  'id' | 'name' | 'publicKey' | 'transferRx' | 'transferTx' | 'statsAvailable'
>;
type Query = {
  page: number;
  pageSize: number;
  filter?: string;
  sort: string;
  sortBy: string;
  status: string;
  expiry: string;
};
type Page = {
  clients: Client[];
  total: number;
  page: number;
  pageSize: number;
};

const data = ref<Page>();
const error = ref<Error | null>(null);
const refresh = vi.fn(async () => {});
const bulkFetch = vi.fn();
let params: ComputedRef<Query>;
let pinia: ReturnType<typeof createPinia>;

function chartHistory(client: LocalClient) {
  const { transferRxSeries, transferTxSeries } = toRaw(client);
  return structuredClone({ transferRxSeries, transferTxSeries });
}

function page(pageNumber = 1, total = 51, pageSize = 25): Page {
  const start = (pageNumber - 1) * pageSize;
  return {
    page: pageNumber,
    pageSize,
    total,
    clients: Array.from(
      { length: Math.min(pageSize, total - start) },
      (_, index) => ({
        id: start + index + 1,
        name: `Client ${start + index + 1}`,
        publicKey: `public-${start + index + 1}`,
        statsAvailable: true,
        transferRx: 100,
        transferTx: 200,
      })
    ),
  };
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'] });
  pinia = createPinia();
  setActivePinia(pinia);
  data.value = page();
  error.value = null;
  refresh.mockReset();
  refresh.mockImplementation(async () => {
    vi.setSystemTime(Date.now() + 1000);
  });
  bulkFetch.mockReset();
  bulkFetch.mockResolvedValue({ success: true });
  vi.stubGlobal('$fetch', bulkFetch);
  vi.stubGlobal('ref', ref);
  vi.stubGlobal('computed', computed);
  vi.stubGlobal(
    'useFetch',
    (_url: string, options: { query: ComputedRef<Query> }) => {
      params = options.query;
      return { data, error, refresh };
    }
  );
});

afterEach(() => {
  disposePinia(pinia);
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('client bulk selection', () => {
  test('selects individual clients and only the displayed page, with mixed state', async () => {
    const store = useClientsStore();
    await store.refresh();
    expect(store.pageSelection).toBe(false);
    store.selectClient(1, true);
    store.selectClient(1, true);
    store.selectClient(26, true);
    expect(store.selectedIds).toEqual([1]);
    expect(store.pageSelection).toBe('indeterminate');
    store.selectPage(true);
    expect(store.selectedClients).toHaveLength(25);
    expect(store.pageSelection).toBe(true);
    store.selectClient(1, false);
    expect(store.selectedIds).not.toContain(1);
    expect(store.pageSelection).toBe('indeterminate');
    store.selectPage(false);
    expect(store.selectedIds).toEqual([]);
  });

  test('preserves selection on polls and drops clients that disappear', async () => {
    const store = useClientsStore();
    await store.refresh();
    store.selectClient(1, true);
    store.selectClient(2, true);
    await store.refresh();
    expect(store.selectedIds).toEqual([1, 2]);
    data.value!.clients = data.value!.clients.filter(({ id }) => id !== 1);
    await store.refresh();
    expect(store.selectedIds).toEqual([2]);
  });

  test('blocks duplicate submissions, selection changes, and polls during an action', async () => {
    const store = useClientsStore();
    await store.refresh();
    store.selectClient(1, true);
    const request = Promise.withResolvers<undefined>();
    bulkFetch.mockReturnValueOnce(request.promise);
    const action = store.applyBulkAction('disable');
    expect(store.isApplyingBulk).toBe(true);
    store.selectClient(2, true);
    store.selectPage(true);
    expect(store.selectedIds).toEqual([1]);
    await store.refresh();
    expect(refresh).toHaveBeenCalledTimes(1);
    expect(await store.applyBulkAction('delete')).toBe(false);
    expect(bulkFetch).toHaveBeenCalledExactlyOnceWith('/api/client/bulk', {
      method: 'post',
      body: { action: 'disable', clientIds: [1] },
    });
    request.resolve(undefined);
    expect(await action).toBe(true);
    expect(store.isApplyingBulk).toBe(false);
    expect(store.selectedIds).toEqual([]);
    expect(refresh).toHaveBeenCalledTimes(2);
  });

  test('retains selection after a rejected action and refreshes the displayed state', async () => {
    const store = useClientsStore();
    await store.refresh();
    store.selectClient(1, true);
    bulkFetch.mockRejectedValueOnce(new Error('Permission denied'));
    await expect(store.applyBulkAction('delete')).rejects.toThrow(
      'Permission denied'
    );
    expect(store.selectedIds).toEqual([1]);
    expect(store.isApplyingBulk).toBe(false);
    expect(refresh).toHaveBeenCalledTimes(2);
  });

  test('does not submit an empty selection', async () => {
    const store = useClientsStore();
    await store.refresh();
    expect(await store.applyBulkAction('delete')).toBe(false);
    expect(bulkFetch).not.toHaveBeenCalled();
  });
});

describe('client list pagination', () => {
  test('uses server totals and requests 25 clients per page', async () => {
    const store = useClientsStore();
    await store.refresh();
    expect(params.value).toMatchObject({ page: 1, pageSize: 25 });
    expect(store.clients).toHaveLength(25);
    expect(store.pagination.total).toBe(51);
    expect(store.totalPages).toBe(3);

    store.selectPage(true);
    data.value = page(2);
    await store.setPage(2);
    expect(store.selectedIds).toEqual([]);
    expect(params.value.page).toBe(2);
    expect(refresh).toHaveBeenCalledTimes(2);
    expect(store.pagination.page).toBe(2);
    expect(store.clients?.[0]?.id).toBe(26);
    expect(store.clients).toHaveLength(25);

    data.value = page(3);
    await store.setPage(99);
    expect(params.value.page).toBe(3);
    expect(store.clients?.map(({ id }) => id)).toEqual([51]);
  });

  test.each([
    [{ filter: ' Client ' }, { filter: 'Client' }],
    [{ filter: undefined }, { filter: undefined }],
    [{ status: 'online' }, { status: 'online' }],
    [{ expiry: 'expiring' }, { expiry: 'expiring' }],
    [{ sortOrder: 'createdAt:desc' }, { sortBy: 'createdAt', sort: 'desc' }],
    [{ pageSize: 10 }, { pageSize: 10 }],
  ] as const)(
    'query changes reset the page and selection: %j',
    async (query, expected) => {
      const store = useClientsStore();
      await store.updateQuery({ filter: 'Previous search' });
      data.value = page(2);
      await store.setPage(2);
      store.selectPage(true);
      data.value = page(1, 51, 'pageSize' in query ? query.pageSize : 25);
      await store.updateQuery(query);
      expect(params.value).toMatchObject({ page: 1, ...expected });
      expect(store.pagination.page).toBe(1);
      expect(store.selectedIds).toEqual([]);
    }
  );

  test('accepts a clamped server page after deletions and handles an empty list', async () => {
    const store = useClientsStore();
    await store.refresh();
    data.value = page(3);
    await store.setPage(3);

    data.value = page(2, 50);
    await store.refresh();
    expect(store.pagination.page).toBe(2);
    expect(params.value.page).toBe(2);
    expect(store.clients).toHaveLength(25);

    data.value = page(1, 0);
    await store.refresh();
    expect(store.pagination.page).toBe(1);
    expect(store.totalPages).toBe(1);
    expect(store.clients).toEqual([]);
  });

  test('polls the selected page and resets traffic baselines when returning to a page', async () => {
    const store = useClientsStore();
    await store.refresh();
    data.value = page(2);
    await store.setPage(2);
    expect(store.clients?.some(({ id }) => id === 1)).toBe(false);

    data.value = page(2);
    data.value.clients[0]!.transferRx = 150;
    await store.refresh({ updateCharts: true });
    expect(params.value.page).toBe(2);
    expect(store.pagination.page).toBe(2);
    expect(store.clients?.[0]?.transferRxCurrent).toBe(50);

    data.value = page();
    data.value.clients[0]!.transferRx = 10000;
    await store.setPage(1);
    expect(store.clients?.[0]?.transferRxCurrent).toBe(0);
    expect(store.clients).toHaveLength(25);
  });

  test('retains traffic baselines by client ID when sorting changes their order', async () => {
    const store = useClientsStore();
    data.value = page(1, 2);
    await store.refresh({ updateCharts: true });

    data.value = page(1, 2);
    data.value.clients[0]!.transferRx = 130;
    data.value.clients[0]!.transferTx = 270;
    data.value.clients[1]!.transferRx = 180;
    data.value.clients[1]!.transferTx = 240;
    data.value.clients.reverse();
    await store.updateQuery({ sortOrder: 'name:desc' });
    expect(
      store.clients?.map(({ id, transferRxCurrent, transferTxCurrent }) => [
        id,
        transferRxCurrent,
        transferTxCurrent,
      ])
    ).toEqual([
      [2, 80, 40],
      [1, 30, 70],
    ]);
  });

  test('keeps 50 chart samples and resumes from the latest totals after charts are paused', async () => {
    const store = useClientsStore();
    data.value = page(1, 1);
    await store.refresh({ updateCharts: true });
    for (let sample = 1; sample <= 55; sample++) {
      data.value = page(1, 1);
      data.value.clients[0]!.transferRx = 100 + sample * sample;
      data.value.clients[0]!.transferTx = 200 + sample * 3;
      await store.refresh({ updateCharts: true });
    }
    const history = chartHistory(store.clients![0]!);
    expect(history.transferRxSeries).toEqual([
      { name: 'Rx', data: Array.from({ length: 50 }, (_, i) => 11 + i * 2) },
    ]);
    expect(store.clients![0]!.transferTxSeries).toEqual([
      { name: 'Tx', data: Array(50).fill(3) },
    ]);

    data.value!.clients[0]!.transferRx! += 100;
    data.value!.clients[0]!.transferTx! += 50;
    await store.refresh();
    expect(store.clients![0]!.transferRxCurrent).toBe(100);
    expect(store.clients![0]!).toMatchObject({
      ...history,
      transferTxCurrent: 50,
    });

    data.value!.clients[0]!.transferRx! += 20;
    await store.refresh({ updateCharts: true });
    expect(store.clients![0]!.transferRxCurrent).toBe(20);
    expect(store.clients![0]!.transferRxSeries[0]?.data).toHaveLength(50);
    expect(store.clients![0]!.transferRxSeries[0]?.data.at(-1)).toBe(20);
  });

  test('uses the time between observations for delayed polls and manual refreshes', async () => {
    const store = useClientsStore();
    data.value = page(1, 1);
    await store.refresh();
    const peer = data.value.clients[0]!;

    vi.setSystemTime(Date.now() + 59_000);
    Object.assign(peer, { transferRx: 130, transferTx: 800 });
    await store.refresh({ updateCharts: true });
    expect(store.clients![0]!).toMatchObject({
      transferRxCurrent: 0.5,
      transferTxCurrent: 10,
    });
    const history = chartHistory(store.clients![0]!);
    expect(history.transferRxSeries[0]?.data.at(-1)).toBe(0.5);

    refresh.mockImplementationOnce(async () => {
      vi.setSystemTime(Date.now() + 250);
    });
    Object.assign(peer, { transferRx: 135, transferTx: 810 });
    await store.refresh();
    expect(store.clients![0]!).toMatchObject({
      transferRxCurrent: 20,
      transferTxCurrent: 40,
      ...history,
    });
  });

  test('keeps chart history when a manual refresh supersedes the first request after navigation', async () => {
    const store = useClientsStore();
    data.value = page(1, 1);
    await store.refresh();
    const peer = data.value.clients[0]!;
    Object.assign(peer, { transferRx: 120, transferTx: 270 });
    await store.refresh({ updateCharts: true });

    const request = Promise.withResolvers<undefined>();
    refresh.mockReturnValueOnce(request.promise);
    const entering = store.refresh({ resetTrafficBaseline: true });
    Object.assign(peer, { transferRx: 600, transferTx: 900 });
    await store.refresh();
    expect(store.clients![0]!).toMatchObject({
      transferRxCurrent: 0,
      transferTxCurrent: 0,
    });
    expect(store.clients![0]!.transferRxSeries[0]?.data.at(-1)).toBe(20);

    data.value = page(1, 1);
    request.resolve(undefined);
    await entering;
    expect(store.clients![0]!).toMatchObject({
      transferRx: 600,
      transferTx: 900,
    });
    Object.assign(data.value.clients[0]!, { transferRx: 630, transferTx: 940 });
    await store.refresh({ updateCharts: true });
    expect(store.clients![0]!.transferRxSeries[0]?.data.slice(-2)).toEqual([
      20, 30,
    ]);
    expect(store.clients![0]!.transferTxSeries[0]?.data.slice(-2)).toEqual([
      70, 40,
    ]);
  });

  test('samples the new counters when a peer restarts between polls', async () => {
    const store = useClientsStore();
    data.value = page(1, 1);
    await store.refresh();
    data.value.clients[0]!.transferRx = 12;
    data.value.clients[0]!.transferTx = 250;
    await store.refresh({ updateCharts: true });
    expect(store.clients![0]!.transferRxSeries[0]?.data.at(-1)).toBe(12);
    expect(store.clients![0]!.transferTxCurrent).toBe(250);
    data.value.clients[0]!.transferRx = 19;
    data.value.clients[0]!.transferTx = 0;
    await store.refresh({ updateCharts: true });
    expect(store.clients![0]!.transferRxCurrent).toBe(19);
    expect(store.clients![0]!.transferTxCurrent).toBe(0);
  });

  test('samples both new counters after a key rotation even when both increased', async () => {
    const store = useClientsStore();
    data.value = page(1, 1);
    await store.refresh();
    Object.assign(data.value.clients[0]!, {
      publicKey: 'replacement',
      transferRx: 110,
      transferTx: 280,
    });
    await store.refresh({ updateCharts: true });
    expect(store.clients![0]!.transferRxCurrent).toBe(110);
    expect(store.clients![0]!.transferTxSeries[0]?.data.at(-1)).toBe(280);
    data.value.clients[0]!.transferRx = 120;
    data.value.clients[0]!.transferTx = 300;
    await store.refresh({ updateCharts: true });
    expect(store.clients![0]!.transferRxCurrent).toBe(10);
    expect(store.clients![0]!.transferTxCurrent).toBe(20);
  });

  test('starts counting traffic when a new peer has reported zero counters', async () => {
    const store = useClientsStore();
    data.value = page(1, 1);
    data.value.clients[0]!.transferRx = 0;
    data.value.clients[0]!.transferTx = 0;
    await store.refresh();
    expect(store.clients![0]!.transferRxCurrent).toBe(0);
    expect(store.clients![0]!.transferRxSeries).toEqual([]);
    data.value = page(1, 1);
    await store.refresh({ updateCharts: true });
    expect(store.clients![0]!.transferRxCurrent).toBe(100);
    expect(store.clients![0]!.transferTxCurrent).toBe(200);
  });

  test.each([true, false])(
    'resumes without counting an entire session after absent counters (status available: %s)',
    async (statsAvailable) => {
      const store = useClientsStore();
      data.value = page(1, 1);
      await store.refresh();
      Object.assign(data.value.clients[0]!, {
        statsAvailable,
        transferRx: null,
        transferTx: null,
      });
      await store.refresh({ updateCharts: true });
      expect(store.clients![0]!.transferRxCurrent).toBe(0);
      data.value = page(1, 1);
      Object.assign(data.value.clients[0]!, {
        transferRx: 115,
        transferTx: 230,
      });
      await store.refresh({ updateCharts: true });
      expect(store.clients![0]!.transferRxCurrent).toBe(0);
      expect(store.clients![0]!.transferTxCurrent).toBe(0);
      data.value.clients[0]!.transferRx = 125;
      data.value.clients[0]!.transferTx = 260;
      await store.refresh({ updateCharts: true });
      expect(store.clients![0]!.transferRxCurrent).toBe(10);
      expect(store.clients![0]!.transferTxCurrent).toBe(30);
    }
  );

  test.each(['throw', 'error ref'])(
    'starts a fresh traffic baseline after a failed filtered poll (%s)',
    async (failure) => {
      const store = useClientsStore();
      data.value = page(1, 1);
      await store.updateQuery({ status: 'online' });
      const peer = data.value.clients[0]!;
      Object.assign(peer, { transferRx: 130, transferTx: 270 });
      await store.refresh({ updateCharts: true });
      store.selectClient(peer.id, true);
      const displayed = store.clients;

      if (failure === 'throw') {
        refresh.mockRejectedValueOnce(new Error('Network failure'));
        await expect(store.refresh({ updateCharts: true })).rejects.toThrow(
          'Network failure'
        );
      } else {
        error.value = new Error('Network failure');
        await store.refresh({ updateCharts: true });
      }
      expect(store.clients).toBe(displayed);
      expect(store.selectedIds).toEqual([peer.id]);
      expect(store.pagination).toMatchObject({ page: 1, total: 1 });

      error.value = null;
      Object.assign(peer, { transferRx: 500, transferTx: 800 });
      await store.refresh({ updateCharts: true });
      const recovered = store.clients![0]!;
      expect(recovered).toMatchObject({
        id: peer.id,
        transferRxCurrent: 0,
        transferTxCurrent: 0,
      });
      expect(recovered.transferRxSeries[0]!.data.slice(-2)).toEqual([30, 0]);
      expect(recovered.transferTxSeries[0]!.data.slice(-2)).toEqual([70, 0]);

      Object.assign(peer, { transferRx: 510, transferTx: 820 });
      await store.refresh({ updateCharts: true });
      expect(store.clients![0]!).toMatchObject({
        id: peer.id,
        transferRxCurrent: 10,
        transferTxCurrent: 20,
      });
    }
  );

  test.each(['throw', 'error ref'])(
    'ignores a superseded poll failure when sampling traffic (%s)',
    async (failure) => {
      const store = useClientsStore();
      data.value = page(1, 1);
      await store.refresh();
      const request = Promise.withResolvers<undefined>();
      refresh.mockReturnValueOnce(request.promise);
      const oldPoll = store.refresh();
      const peer = data.value.clients[0]!;
      Object.assign(peer, { transferRx: 130, transferTx: 270 });
      await store.refresh();
      if (failure === 'throw') {
        request.reject(new Error('Network failure'));
        await expect(oldPoll).rejects.toThrow('Network failure');
      } else {
        error.value = new Error('Network failure');
        request.resolve(undefined);
        await oldPoll;
        error.value = null;
      }
      Object.assign(peer, { transferRx: 170, transferTx: 320 });
      await store.refresh({ updateCharts: true });
      expect(store.clients![0]!).toMatchObject({
        id: peer.id,
        transferRxCurrent: 40,
        transferTxCurrent: 50,
      });
    }
  );

  test.each(['throw', 'error ref'])(
    'preserves the displayed page on fetch failure (%s) and allows retry',
    async (failure) => {
      const store = useClientsStore();
      await store.refresh();
      const displayed = page().clients;
      if (failure === 'throw') {
        refresh.mockRejectedValueOnce(new Error('Network failure'));
        await expect(store.setPage(2)).rejects.toThrow('Network failure');
      } else {
        error.value = new Error('Network failure');
        data.value = undefined;
        await store.setPage(2);
      }
      expect(store.pagination).toMatchObject({ page: 1, total: 51 });
      expect(store.clients).toMatchObject(displayed);
      expect(store.isUpdatingList).toBe(false);

      error.value = null;
      data.value = page(2);
      await store.refresh();
      expect(params.value.page).toBe(2);
      expect(store.pagination.page).toBe(2);
    }
  );

  test('keeps the newest result when polls finish out of order', async () => {
    const store = useClientsStore();
    await store.refresh();
    const request = Promise.withResolvers<undefined>();
    refresh.mockReturnValueOnce(request.promise);
    const oldPoll = store.refresh();

    data.value = page(1, 50);
    data.value.clients[0]!.name = 'Updated client';
    await store.refresh();
    data.value = page();
    request.resolve(undefined);
    await oldPoll;
    expect(store.pagination.total).toBe(50);
    expect(store.clients?.[0]?.name).toBe('Updated client');
  });

  test('retains the displayed range until a new page size loads', async () => {
    const store = useClientsStore();
    await store.refresh();
    data.value = page(2);
    await store.setPage(2);
    const request = Promise.withResolvers<undefined>();
    refresh.mockReturnValueOnce(request.promise);
    const updating = store.updateQuery({ pageSize: 10 });
    expect(params.value).toMatchObject({ page: 1, pageSize: 10 });
    expect(store.isUpdatingList).toBe(true);
    expect(store.pagination.page).toBe(2);
    expect(store.pagination.pageSize).toBe(25);
    expect(store.clients?.[0]?.id).toBe(26);
    data.value = page(1, 51, 10);
    request.resolve(undefined);
    await updating;
    expect(store.isUpdatingList).toBe(false);
    expect(store.pagination.page).toBe(1);
    expect(store.pagination.pageSize).toBe(10);
    expect(store.totalPages).toBe(6);
  });

  test('updates multiple query options in one request and keeps sort and page size when clearing filters', async () => {
    const store = useClientsStore();
    await store.updateQuery({
      filter: ' Client ',
      status: 'enabled',
      expiry: 'permanent',
      sortOrder: 'createdAt:desc',
      pageSize: 50,
    });
    expect(refresh).toHaveBeenCalledTimes(1);
    expect(params.value).toMatchObject({
      filter: 'Client',
      status: 'enabled',
      expiry: 'permanent',
      sortBy: 'createdAt',
      sort: 'desc',
      pageSize: 50,
      page: 1,
    });
    expect(store.hasActiveFilters).toBe(true);
    await store.clearFilters();
    expect(store.hasActiveFilters).toBe(false);
    expect(refresh).toHaveBeenCalledTimes(2);
    expect(store.query).toMatchObject({
      filter: undefined,
      status: 'all',
      expiry: 'all',
      sortOrder: 'createdAt:desc',
      pageSize: 50,
    });
  });
});
