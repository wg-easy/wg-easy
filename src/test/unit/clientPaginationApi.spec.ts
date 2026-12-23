import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { eq, gt } from 'drizzle-orm';
import { beforeEach, describe, expect, onTestFinished, test, vi } from 'vitest';

import { requestEvent } from '../helpers/request';
import { databaseFixture } from '../helpers/database';

import * as monitoring from '#server/features/vpn/monitoring';
import * as schema from '#db/schema';
import { ClientRepository } from '#db/repositories/client/repository';
import {
  ClientCreateSchema,
  ClientUpdateSchema,
} from '#shared/contracts/client';
import listClients from '#server/api/client/index.get';
import getClient from '#server/api/client/[clientId]/index.get';
import { clientSortFields } from '#shared/utils/clientList';

const { getCurrentUser, peerStats } = vi.hoisted(() => ({
  getCurrentUser: vi.fn(),
  peerStats: vi.fn(),
}));

vi.mock('#server/features/identity/session', () => ({ getCurrentUser }));
vi.mock('#server/features/vpn/lifecycle', () => ({ peerStats }));
vi.mock('#server/utils/config', () => ({
  OLD_ENV: {},
  WG_ENV: { WG_KIND: 'wireguard', WG_INTERFACE: 'wg0', PORT: '51821' },
}));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));

let clients: ClientRepository;
let db: Awaited<ReturnType<typeof databaseFixture>>['db'];

function request(query = '') {
  return listClients(requestEvent(`http://localhost/api/client${query}`));
}

beforeEach(() => {
  vi.resetAllMocks();
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  peerStats.mockResolvedValue([]);
});

async function seedClients(url?: string) {
  const fixture = await databaseFixture(url);
  db = fixture.db;
  await db.insert(schema.user).values(
    [1, 2, 3].map((id) => ({
      id,
      username: `user-${id}`,
      name: `User ${id}`,
      role: id === 1 ? 1 : 2,
      totpVerified: false,
      enabled: true,
    }))
  );
  await db.insert(schema.client).values(
    Array.from({ length: 60 }, (_, index) => {
      const id = index + 1;
      return {
        id,
        userId: id <= 35 ? 2 : 1,
        interfaceId: 'wg0',
        name: `Client ${String(id).padStart(3, '0')}`,
        ipv4Address: `10.8.0.${id + 1}`,
        ipv6Address: `fd00::${id}`,
        privateKey: `private-${id}`,
        publicKey: `public-${id}`,
        preSharedKey: `preshared-${id}`,
        serverAllowedIps: [],
        persistentKeepalive: 0,
        enabled: true,
      };
    })
  );
  clients = new ClientRepository(db);
  return fixture;
}

describe('paginated client API', () => {
  beforeEach(async () => {
    await seedClients();
  });

  test('serves overlapping pages and monitoring reads on one in-memory database', async () => {
    const [first, second, metrics] = await Promise.all([
      request(),
      request('?page=2'),
      monitoring.json(),
    ]);
    expect(first).toMatchObject({ page: 1, total: 60 });
    expect(second).toMatchObject({ page: 2, total: 60 });
    expect(metrics.clients).toHaveLength(60);
  });

  test('defaults to 25 clients and includes the total without exposing secrets', async () => {
    const result = await request();
    expect(result).toMatchObject({ page: 1, pageSize: 25, total: 60 });
    expect(result.clients).toHaveLength(25);
    expect(result.clients[0]?.id).toBe(1);
    expect(result.clients.at(-1)?.id).toBe(25);
    for (const client of result.clients) {
      expect(client).not.toHaveProperty('privateKey');
      expect(client).not.toHaveProperty('preSharedKey');
    }
  });

  test.each([
    ['2038-01-15T12:00:00', new Date(2038, 0, 15, 12).toISOString()],
    ['2038-01-15', '2038-01-15T00:00:00.000Z'],
    ['2038-01-15T12:00:00+0530', '2038-01-15T06:30:00.000Z'],
    ['1970-01-01', '1970-01-01T00:00:00.000Z'],
    ['bad date', null],
    ['', null],
    [null, null],
  ])(
    'returns the saved expiry %j and its instant for display',
    async (expiresAt, expiresAtInstant) => {
      await clients.update(1, { expiresAt });
      const event = requestEvent('http://localhost/api/client/1');
      event.context.params = { clientId: '1' };
      const detail = await getClient(event);
      const list = await request('?pageSize=1');
      for (const client of [detail, list.clients[0]]) {
        expect(client).toMatchObject({ id: 1, expiresAt, expiresAtInstant });
      }
    }
  );

  test('returns the requested page with live status matched to each client', async () => {
    const handshake = new Date('2026-10-26T10:00:00Z');
    peerStats.mockResolvedValue([
      {
        publicKey: 'public-26',
        latestHandshakeAt: handshake,
        endpoint: '192.0.2.1:51820',
        transferRx: 123,
        transferTx: 456,
      },
    ]);
    const result = await request('?page=2');
    expect(result).toMatchObject({ page: 2, pageSize: 25, total: 60 });
    expect(result.clients).toHaveLength(25);
    expect(result.clients[0]).toMatchObject({
      id: 26,
      statsAvailable: true,
      latestHandshakeAt: handshake,
      transferRx: 123,
      transferTx: 456,
    });
    expect(result.clients.at(-1)?.id).toBe(50);
    expect(result.clients[1]).toMatchObject({
      id: 27,
      statsAvailable: false,
      latestHandshakeAt: null,
      transferRx: null,
      transferTx: null,
    });
    const event = requestEvent('http://localhost/api/client/27');
    event.context.params = { clientId: '27' };
    expect(await getClient(event)).toMatchObject({ statsAvailable: false });
    expect((await request('?page=3')).clients).toHaveLength(10);
  });

  test('keeps stored clients and settings available when live statistics fail', async () => {
    peerStats.mockRejectedValue(new Error('Interface unavailable'));
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    const page = await request();
    expect(page.total).toBe(35);
    expect(page.clients[0]).toMatchObject({
      id: 1,
      statsAvailable: false,
      latestHandshakeAt: null,
      transferRx: null,
    });
    for (const status of ['online', 'offline']) {
      await expect(request(`?status=${status}`)).rejects.toThrow(
        'Interface unavailable'
      );
    }
    const event = requestEvent('http://localhost/api/client/1');
    event.context.params = { clientId: '1' };
    expect(await getClient(event)).toMatchObject({
      id: 1,
      name: 'Client 001',
      statsAvailable: false,
    });
    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    expect((await request()).total).toBe(60);
    expect(await getClient(event)).toMatchObject({
      id: 1,
      statsAvailable: false,
    });
  });

  test.each([{ enabled: false }, { expiresAt: '2000-01-01' }])(
    'reports a known disconnected endpoint for an inactive peer (%j)',
    async (settings) => {
      await clients.update(1, settings);
      const event = requestEvent('http://localhost/api/client/1');
      event.context.params = { clientId: '1' };
      expect((await request()).clients[0]).toMatchObject({
        statsAvailable: true,
        endpoint: null,
        latestHandshakeAt: null,
        transferRx: null,
        transferTx: null,
      });
      expect(await getClient(event)).toMatchObject({ statsAvailable: true });
      peerStats.mockRejectedValue(new Error('Interface unavailable'));
      expect((await request()).clients[0]?.statsAvailable).toBe(false);
      expect((await getClient(event)).statsAvailable).toBe(false);
    }
  );

  test('applies ownership to both rows and counts before pagination', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    const result = await request('?page=2');
    expect(result).toMatchObject({ page: 2, total: 35 });
    expect(result.clients).toHaveLength(10);
    expect(result.clients.every((client) => client.userId === 2)).toBe(true);
    expect(result.clients.map(({ id }) => id)).toEqual([
      26, 27, 28, 29, 30, 31, 32, 33, 34, 35,
    ]);

    const hidden = await request('?filter=Client%20060');
    expect(hidden).toMatchObject({ clients: [], total: 0, page: 1 });
    getCurrentUser.mockResolvedValue({ id: 3, role: 2 });
    expect(await request('?page=5')).toMatchObject({
      clients: [],
      total: 0,
      page: 1,
    });
  });

  test('filters and sorts the full matching set before applying the page boundary', async () => {
    const result = await request(
      '?filter=client%200&sort=desc&page=2&pageSize=10'
    );
    expect(result).toMatchObject({ total: 60, page: 2, pageSize: 10 });
    expect(result.clients.map(({ id }) => id)).toEqual([
      50, 49, 48, 47, 46, 45, 44, 43, 42, 41,
    ]);
    const filtered = await request('?filter=Client%2003&pageSize=5&page=2');
    expect(filtered).toMatchObject({ total: 10, page: 2, pageSize: 5 });
    expect(filtered.clients.map(({ id }) => id)).toEqual([35, 36, 37, 38, 39]);
  });

  test.each(['10.8.0.61', 'fd00::60'])(
    'finds clients by address %s across the full list',
    async (address) => {
      const result = await request(`?filter=${encodeURIComponent(address)}`);
      expect(result.total).toBe(1);
      expect(result.clients.map(({ id }) => id)).toEqual([60]);
    }
  );

  test.each(clientSortFields)(
    'changing page size preserves every client and its %s ordering',
    async (sortBy) => {
      await db.update(schema.client).set({ name: 'Same name' });
      for (const sort of ['asc', 'desc']) {
        const query = `?sortBy=${sortBy}&sort=${sort}`;
        const whole = await request(`${query}&pageSize=100`);
        const expectedIds = whole.clients.map(({ id }) => id);
        expect(whole.total).toBe(60);
        expect(new Set(expectedIds).size).toBe(whole.total);
        if (sortBy === 'name') {
          // Equal names must use IDs as a deterministic tiebreaker.
          expect(expectedIds).toEqual(
            [...expectedIds].sort((a, b) => (sort === 'asc' ? a - b : b - a))
          );
        }

        for (const pageSize of [7, 25]) {
          const collected = [];
          for (
            let page = 1;
            page <= Math.ceil(whole.total / pageSize);
            page++
          ) {
            const result = await request(
              `${query}&pageSize=${pageSize}&page=${page}`
            );
            expect(result).toMatchObject({
              page,
              pageSize,
              total: whole.total,
            });
            expect(result.clients.length).toBeLessThanOrEqual(pageSize);
            collected.push(...result.clients);
          }
          expect(collected).toEqual(whole.clients);
        }
      }
    }
  );

  test('clamps a deleted last page and returns an empty first page when no clients remain', async () => {
    await db.delete(schema.client).where(gt(schema.client.id, 50));
    const result = await request('?page=3');
    expect(result).toMatchObject({ page: 2, total: 50 });
    expect(result.clients).toHaveLength(25);
    await db.delete(schema.client);
    expect(await request('?page=3')).toEqual({
      clients: [],
      total: 0,
      page: 1,
      pageSize: 25,
    });
  });

  test('combines status, expiry, search, and ownership before counting and paging', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await db
      .update(schema.client)
      .set({ enabled: false })
      .where(gt(schema.client.id, 20));
    const result = await request(
      '?status=disabled&expiry=permanent&filter=Client%200&pageSize=10&page=2'
    );
    expect(result).toMatchObject({ total: 15, page: 2 });
    expect(result.clients.map(({ id }) => id)).toEqual([31, 32, 33, 34, 35]);
    expect((await request('?status=enabled')).total).toBe(20);
  });

  test('filters online and offline clients using live handshakes and excludes disabled peers', async () => {
    const now = Date.now();
    peerStats.mockResolvedValue([
      { publicKey: 'public-1', latestHandshakeAt: new Date(now - 1000) },
      { publicKey: 'public-26', latestHandshakeAt: new Date(now - 1000) },
      { publicKey: 'public-27', latestHandshakeAt: new Date(now - 600_000) },
      { publicKey: 'public-28', latestHandshakeAt: null },
      { publicKey: 'public-59', latestHandshakeAt: null },
      { publicKey: 'public-60', latestHandshakeAt: new Date(now - 1000) },
    ]);
    await db
      .update(schema.client)
      .set({ enabled: false })
      .where(eq(schema.client.id, 1));
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    const online = await request('?status=online&pageSize=1&page=5');
    expect(online).toMatchObject({ total: 1, page: 1 });
    expect(online.clients.map(({ id }) => id)).toEqual([26]);
    const offline = await request('?status=offline&pageSize=1&page=5');
    expect(offline).toMatchObject({ total: 2, page: 2 });
    expect(offline.clients.map(({ id }) => id)).toEqual([28]);
    peerStats.mockResolvedValue([]);
    expect((await request('?status=online')).total).toBe(0);
    expect((await request('?status=offline')).total).toBe(0);
  });

  test('excludes expired clients from online and offline filters even with a recent handshake', async () => {
    await clients.update(1, { expiresAt: '2000-01-01' });
    peerStats.mockResolvedValue([
      {
        publicKey: 'public-1',
        latestHandshakeAt: new Date(),
        endpoint: null,
        transferRx: 0,
        transferTx: 0,
      },
    ]);
    expect((await request('?status=online')).total).toBe(0);
    expect((await request('?status=offline')).total).toBe(0);
    expect(
      (await request('?expiry=expired')).clients[0]?.connectionStatus
    ).toBe('expired');

    await clients.update(1, { expiresAt: '2000-01-01T00:00:00+15:00' });
    expect((await request('?status=online')).total).toBe(0);
    peerStats.mockResolvedValue([
      { publicKey: 'public-1', latestHandshakeAt: null },
    ]);
    expect((await request('?status=offline')).total).toBe(0);
    await clients.update(1, { expiresAt: '2000-01-01' });
    peerStats.mockResolvedValue([]);
    expect(await request('?status=offline')).toMatchObject({
      total: 0,
      clients: [],
    });
    expect(await request('?status=enabled&expiry=expired')).toMatchObject({
      total: 1,
      clients: [{ id: 1, connectionStatus: 'expired', statsAvailable: true }],
    });
  });

  test('handles expiry boundaries and timezone offsets', async () => {
    const now = new Date('2026-10-27T12:00:00Z').getTime();
    const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
    onTestFinished(() => clock.mockRestore());
    for (const [id, expiresAt] of [
      [1, '2026-10-27T13:00:00+02:00'],
      [2, '2026-10-27T12:00:00Z'],
      [3, '2026-10-27T12:00:01Z'],
      [4, '2026-11-03T12:00:00Z'],
      [5, '2026-11-03T12:00:01Z'],
      [6, '2026-10-27'],
      [7, '2026-10-28'],
    ] as const) {
      await db
        .update(schema.client)
        .set({ expiresAt })
        .where(eq(schema.client.id, id));
    }
    expect(
      (await request('?expiry=expired')).clients.map(({ id }) => id)
    ).toEqual([1, 2, 6]);
    expect(
      (await request('?expiry=expiring')).clients.map(({ id }) => id)
    ).toEqual([3, 4, 7]);
    expect((await request('?expiry=permanent')).total).toBe(53);
  });

  test('uses the saved expiry instant for filtering, connection status, and ordering', async () => {
    const now = Date.parse('2026-10-27T12:00:00Z');
    const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
    onTestFinished(() => clock.mockRestore());
    const dates = [
      '2026-10-27T12:00:00.001Z',
      '2026-10-27T12:00:00.0009Z',
      '2026-10-28T02:59:59+15:00',
      '2026-10-26T20:30:01-15:30',
    ];
    for (const [index, expiresAt] of dates.entries()) {
      await clients.update(index + 1, { expiresAt });
    }
    expect((await request('?expiry=expired')).clients.map((c) => c.id)).toEqual(
      [2, 3]
    );
    expect(
      (await request('?expiry=expiring')).clients.map((c) => c.id)
    ).toEqual([1, 4]);
    expect(
      (await request('?sortBy=expiresAt&pageSize=4')).clients.map((c) => c.id)
    ).toEqual([3, 2, 1, 4]);
    for (const status of ['online', 'offline']) {
      peerStats.mockResolvedValue(
        dates.map((_, i) => ({
          publicKey: `public-${i + 1}`,
          latestHandshakeAt: status === 'online' ? new Date(now) : null,
        }))
      );
      const { clients } = await request(`?status=${status}`);
      expect(clients.map((c) => [c.id, c.connectionStatus])).toEqual([
        [1, status],
        [4, status],
      ]);
    }
  });

  test('uses the access check instant for legacy expiries saved by v15.5', async () => {
    const now = Date.parse('2026-10-27T12:00:00Z');
    const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
    onTestFinished(() => clock.mockRestore());
    const localNow = new Date(now - new Date(now).getTimezoneOffset() * 60000)
      .toISOString()
      .slice(0, -1);
    const dates = [
      '2026-10-27T12:59:58+0100',
      'Tue, 27 Oct 2026 12:00:01 GMT',
      '2026-10-27T12:00:00.000Z-invalid',
      localNow,
      '-4712-01-01',
    ];
    for (const [i, expiresAt] of dates.entries()) {
      await db
        .update(schema.client)
        .set({ expiresAt })
        .where(eq(schema.client.id, i + 1));
    }

    expect(
      await request('?expiry=expired&sortBy=expiresAt&pageSize=1&page=2')
    ).toMatchObject({
      total: 2,
      page: 2,
      clients: [{ id: 4, connectionStatus: 'expired', expiresAt: localNow }],
    });
    expect(await request('?expiry=expiring')).toMatchObject({
      total: 1,
      clients: [{ id: 2, expiresAt: dates[1] }],
    });
    expect((await request('?expiry=permanent')).total).toBe(55);
    for (const status of ['online', 'offline']) {
      peerStats.mockResolvedValue(
        dates.map((_, i) => ({
          publicKey: `public-${i + 1}`,
          latestHandshakeAt: status === 'online' ? new Date(now) : null,
        }))
      );
      expect(await request(`?status=${status}`)).toMatchObject({
        total: 3,
        clients: [
          { id: 2, connectionStatus: status, expiresAt: dates[1] },
          { id: 3, connectionStatus: status, expiresAt: dates[2] },
          { id: 5, connectionStatus: status, expiresAt: dates[4] },
        ],
      });
    }
    const sorted = await request('?sortBy=expiresAt&pageSize=100');
    expect(
      sorted.clients
        .filter(
          (c) =>
            c.expiresAt !== null && Number.isFinite(Date.parse(c.expiresAt))
        )
        .map((c) => c.id)
    ).toEqual([1, 4, 2, 5]);
  });

  test.each(['2026-10-27', '2026-10-27T14:35:00.000Z', null])(
    'accepts and preserves expiry %s when saving a client',
    async (expiresAt) => {
      expect(
        ClientCreateSchema.parse({ name: 'Test client', expiresAt }).expiresAt
      ).toBe(expiresAt);
      const client = await clients.get(1);
      await clients.update(
        1,
        ClientUpdateSchema.parse({
          ...client,
          expiresAt,
          ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:2',
        })
      );
      expect((await clients.getPublic(1))?.expiresAt).toBe(expiresAt);
    }
  );

  test.each(['asc', 'desc'])(
    'sorts numeric IPv4 addresses across page boundaries in %s order',
    async (sort) => {
      // Cross an octet boundary as well as .9 / .10.
      await db
        .update(schema.client)
        .set({ ipv4Address: '10.8.1.1' })
        .where(eq(schema.client.id, 1));
      const result = await request(
        `?sortBy=ipv4Address&sort=${sort}&pageSize=10&page=2`
      );
      expect(result.clients.map(({ id }) => id)).toEqual(
        sort === 'asc'
          ? [12, 13, 14, 15, 16, 17, 18, 19, 20, 21]
          : [51, 50, 49, 48, 47, 46, 45, 44, 43, 42]
      );
    }
  );

  test.each(['asc', 'desc'])(
    'keeps a peer with a malformed saved address visible in %s IPv4 order',
    async (sort) => {
      await db
        .update(schema.client)
        .set({ ipv4Address: 'broken address' })
        .where(eq(schema.client.id, 1));
      await db
        .update(schema.client)
        .set({ ipv4Address: '10.8.0.020' })
        .where(eq(schema.client.id, 19));
      const { clients: rows, total } = await request(
        `?sortBy=ipv4Address&sort=${sort}&pageSize=100`
      );
      expect(total).toBe(60);
      expect(rows.find(({ id }) => id === 1)?.ipv4Address).toBe(
        'broken address'
      );
      const validIds = rows.filter(({ id }) => id !== 1).map(({ id }) => id);
      const ascending = Array.from({ length: 59 }, (_, i) => i + 2);
      expect(validIds).toEqual(
        sort === 'asc' ? ascending : ascending.reverse()
      );
    }
  );

  test('sorts creation dates chronologically with stable ties', async () => {
    await db.update(schema.client).set({ createdAt: '2026-10-27 10:00:00' });
    await db
      .update(schema.client)
      .set({ createdAt: '2026-10-27T09:00:00Z' })
      .where(eq(schema.client.id, 60));
    await db
      .update(schema.client)
      .set({ createdAt: '2026-10-27T12:00:00Z' })
      .where(eq(schema.client.id, 1));
    expect(
      (await request('?sortBy=createdAt&sort=desc&pageSize=3')).clients.map(
        ({ id }) => id
      )
    ).toEqual([1, 59, 58]);
    expect(
      (await request('?sortBy=createdAt&sort=asc&pageSize=3')).clients.map(
        ({ id }) => id
      )
    ).toEqual([60, 2, 3]);
  });

  test.each(['asc', 'desc'])(
    'keeps permanent clients last when sorting expiry %s',
    async (sort) => {
      await db
        .update(schema.client)
        .set({ expiresAt: '2026-11-01T00:00:00Z' })
        .where(eq(schema.client.id, 40));
      await db
        .update(schema.client)
        .set({ expiresAt: '2026-12-01T00:00:00Z' })
        .where(eq(schema.client.id, 50));
      const result = await request(
        `?sortBy=expiresAt&sort=${sort}&pageSize=100`
      );
      expect(result.clients.slice(0, 2).map(({ id }) => id)).toEqual(
        sort === 'asc' ? [40, 50] : [50, 40]
      );
      expect(
        result.clients.slice(2).every(({ expiresAt }) => expiresAt === null)
      ).toBe(true);
    }
  );

  test('preserves paginated one-time links while monitoring includes every client', async () => {
    await db.insert(schema.oneTimeLink).values({
      id: 26,
      oneTimeLink: 'test-link',
      expiresAt: '2099-01-01T00:00:00.000Z',
    });
    expect((await request('?page=2')).clients[0]?.oneTimeLink).toMatchObject({
      oneTimeLink: 'test-link',
    });
    const { clients: allClients } = await monitoring.json();
    expect(allClients).toHaveLength(60);
    expect(allClients.map(({ name }) => name)).toEqual(
      allClients.map(({ name }) => name).sort()
    );
    for (const client of allClients) {
      expect(client).not.toHaveProperty('privateKey');
      expect(client).not.toHaveProperty('preSharedKey');
    }
  });
});

test('pages and monitoring can read a file database while a writer holds its transaction', async () => {
  const directory = await mkdtemp(join(tmpdir(), 'wg-easy-pages-'));
  onTestFinished(() => rm(directory, { recursive: true, force: true }));
  const { connection } = await seedClients(`file:${join(directory, 'db')}`);
  await clients.update(1, { expiresAt: '2000-01-01T00:00:00+0100' });
  const writer = await connection.transaction('write');
  try {
    await writer.execute('delete from clients_table');
    const [page, expired, metrics] = await Promise.all([
      request('?page=4'),
      request('?expiry=expired'),
      monitoring.json(),
    ]);
    expect(page).toMatchObject({ total: 60, page: 3 });
    expect(page.clients).toHaveLength(10);
    expect(expired).toMatchObject({ total: 1, clients: [{ id: 1 }] });
    expect(metrics.clients).toHaveLength(60);
  } finally {
    await writer.rollback();
  }
});

describe('client list query validation', () => {
  test.each([
    'page=0',
    'page=1.5',
    'page=invalid',
    'pageSize=0',
    'pageSize=1.5',
    'pageSize=101',
    'status=unknown',
    'expiry=unknown',
    'sortBy=privateKey',
    'sort=unknown',
  ])('rejects invalid queries: %s', async (query) => {
    await expect(request(`?${query}`)).rejects.toMatchObject({
      status: 400,
      statusText: 'Validation Error',
    });
  });
});
