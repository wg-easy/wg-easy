import {
  eq,
  ne,
  sql,
  or,
  like,
  and,
  inArray,
  isNull,
  isNotNull,
  gt,
  lte,
} from 'drizzle-orm';

import { client } from './schema';

import { isExpired } from '#shared/utils/time';
import type { ClientQueryType } from '#shared/contracts/client';
import type { DBExecutor } from '#db/types';

const publicColumns = { privateKey: false, preSharedKey: false } as const;
const hasPrivateKey = sql<number>`${client.privateKey} IS NOT NULL`.as(
  'has_private_key'
);

function withTimestamps<T extends { createdAt: string; updatedAt: string }>(
  row: T
) {
  const { createdAt, updatedAt, ...fields } = row;
  return {
    ...fields,
    createdAt: new Date(createdAt),
    updatedAt: new Date(updatedAt),
  };
}

function publicListRow<
  T extends { createdAt: string; updatedAt: string; hasPrivateKey: number },
>({ hasPrivateKey, ...row }: T) {
  return { ...withTimestamps(row), hasPrivateKey: Boolean(hasPrivateKey) };
}

// Bind the entire list once to stay within SQLite's parameter limit.
function hasPeerKey(keys: string[]) {
  return sql`${client.publicKey} IN (SELECT value FROM json_each(${JSON.stringify(keys)}))`;
}

function clientFilter(
  query: ClientQueryType,
  matchingPeerKeys: string[],
  now: number
) {
  const filter = query.filter?.trim();
  const pattern = filter ? `%${filter.toLowerCase()}%` : undefined;
  const expiry = sql`julianday(${client.expiresAt})`;
  const today = sql`julianday(${new Date(now).toISOString()})`;
  const nextWeek = sql`julianday(${new Date(now + 7 * 86400000).toISOString()})`;
  const matchingPeers = and(
    eq(client.enabled, true),
    hasPeerKey(matchingPeerKeys)
  );
  const statusFilters = {
    all: undefined,
    enabled: eq(client.enabled, true),
    disabled: eq(client.enabled, false),
    online: matchingPeers,
    offline: matchingPeers,
  };
  const expiryFilters = {
    all: undefined,
    permanent: isNull(client.expiresAt),
    expired: lte(expiry, today),
    expiring: and(gt(expiry, today), lte(expiry, nextWeek)),
  };

  return and(
    pattern === undefined
      ? undefined
      : or(
          like(client.name, pattern),
          like(client.ipv4Address, pattern),
          like(client.ipv6Address, pattern)
        ),
    statusFilters[query.status ?? 'all'],
    expiryFilters[query.expiry ?? 'all']
  );
}

export class ClientRepository {
  constructor(private readonly db: DBExecutor) {}

  /**
   * Never return values directly from this function. Use {@link getAllPublic} instead.
   */
  async getAll() {
    const result = await this.db.query.client.findMany({
      with: { oneTimeLink: true },
    });
    return result.map(withTimestamps);
  }

  getTunnelPeers() {
    return this.db.query.client.findMany({
      // The last client claiming a site owns that route.
      orderBy: (t, { asc }) => asc(t.id),
      columns: {
        id: true,
        name: true,
        enabled: true,
        expiresAt: true,
        publicKey: true,
        preSharedKey: true,
        serverEndpoint: true,
        ipv4Address: true,
        ipv6Address: true,
        serverAllowedIps: true,
        allowedIps: true,
        firewallIps: true,
      },
    });
  }

  count() {
    return this.db.$count(client);
  }

  getEnabledRoutes() {
    return this.db.query.client.findMany({
      columns: {
        ipv4Address: true,
        ipv6Address: true,
        serverAllowedIps: true,
        expiresAt: true,
      },
      where: eq(client.enabled, true),
    });
  }

  /**
   * Returns all clients without sensitive data
   */
  async getAllPublic() {
    const result = await this.db.query.client.findMany({
      with: { oneTimeLink: true },
      columns: publicColumns,
      extras: { hasPrivateKey },
      orderBy: (t, { asc }) => asc(t.name),
    });

    return result.map(publicListRow);
  }

  /**
   * Counts and pages the same filtered, permission-scoped snapshot.
   */
  async getPage(
    query: ClientQueryType,
    userId?: number,
    matchingPeerKeys: string[] = [],
    now = Date.now()
  ) {
    const owner = userId === undefined ? undefined : eq(client.userId, userId);
    return this.db.transaction(async (tx) => {
      let keys = matchingPeerKeys;
      if (
        keys.length &&
        (query.status === 'online' || query.status === 'offline')
      ) {
        // Use the same timestamp parser as the displayed connection status.
        // SQLite cannot parse all timezone offsets accepted in saved dates.
        const expiring = await tx.query.client.findMany({
          where: and(owner, isNotNull(client.expiresAt), hasPeerKey(keys)),
          columns: { publicKey: true, expiresAt: true },
        });
        const expired = new Set(
          expiring
            .filter((c) => isExpired(c.expiresAt, now))
            .map((c) => c.publicKey)
        );
        keys = keys.filter((key) => !expired.has(key));
      }
      const where = and(owner, clientFilter(query, keys, now));
      const total = await tx.$count(client, where);
      const page = Math.min(
        query.page,
        Math.max(1, Math.ceil(total / query.pageSize))
      );
      const result = await tx.query.client.findMany({
        where,
        with: { oneTimeLink: true },
        columns: publicColumns,
        extras: { hasPrivateKey },
        orderBy: (t, { asc, desc }) => {
          const order = query.sort === 'desc' ? desc : asc;
          if (query.sortBy === 'createdAt') {
            return [order(sql`julianday(${t.createdAt})`), order(t.id)];
          }
          if (query.sortBy === 'expiresAt') {
            // Keep permanent clients last in either direction.
            return [
              asc(isNull(t.expiresAt)),
              order(sql`julianday(${t.expiresAt})`),
              order(t.id),
            ];
          }
          if (query.sortBy === 'ipv4Address') {
            // Compare numeric octets, so .2 sorts before .10.
            const octets = [0, 1, 2, 3].map((index) =>
              order(
                sql`json_extract('[' || replace(${t.ipv4Address}, '.', ',') || ']', ${`$[${index}]`})`
              )
            );
            return [...octets, order(t.id)];
          }
          return [order(t.name), order(t.id)];
        },
        limit: query.pageSize,
        offset: (page - 1) * query.pageSize,
      });

      return {
        clients: result.map(publicListRow),
        total,
        page,
        pageSize: query.pageSize,
      };
    });
  }

  /**
   * Includes WireGuard secrets. JSON API responses should use {@link getPublic}.
   */
  async get(id: number) {
    return this.db.query.client.findFirst({ where: eq(client.id, id) });
  }

  /**
   * Returns one client without sensitive data
   */
  async getPublic(id: number) {
    const result = await this.db.query.client.findFirst({
      where: eq(client.id, id),
      columns: publicColumns,
      extras: {
        hasPrivateKey,
        hasPreSharedKey: sql<number>`${client.preSharedKey} IS NOT NULL`.as(
          'has_pre_shared_key'
        ),
      },
    });
    if (!result) {
      return undefined;
    }

    return {
      ...result,
      hasPrivateKey: Boolean(result.hasPrivateKey),
      hasPreSharedKey: Boolean(result.hasPreSharedKey),
    };
  }

  async insert(data: typeof client.$inferInsert) {
    return this.db
      .insert(client)
      .values({ ...data, privateKey: data.privateKey || null })
      .returning({ clientId: client.id });
  }

  async hasPublicKey(
    interfaceId: string,
    publicKey: string,
    exceptId?: number
  ) {
    const count = await this.db.$count(
      client,
      and(
        eq(client.interfaceId, interfaceId),
        eq(client.publicKey, publicKey),
        exceptId === undefined ? undefined : ne(client.id, exceptId)
      )
    );
    return count > 0;
  }

  async findByIds(ids: number[]) {
    return this.db.query.client.findMany({
      where: inArray(client.id, ids),
      columns: { id: true, userId: true, publicKey: true, expiresAt: true },
    });
  }

  async deleteMany(ids: number[]) {
    return this.db.delete(client).where(inArray(client.id, ids));
  }

  async setEnabled(ids: number[], enabled: boolean) {
    return this.db
      .update(client)
      .set({ enabled })
      .where(inArray(client.id, ids));
  }

  async update(id: number, data: Partial<typeof client.$inferInsert>) {
    return this.db.update(client).set(data).where(eq(client.id, id));
  }
}
