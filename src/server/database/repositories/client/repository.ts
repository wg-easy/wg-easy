import {
  eq,
  ne,
  sql,
  or,
  like,
  and,
  inArray,
  notInArray,
  isNull,
  gt,
  lte,
  type SQL,
} from 'drizzle-orm';

import { clientTag, tag } from '../tag/schema';

import { client } from './schema';

import type { ClientQueryType } from '#shared/contracts/client';
import type { DBExecutor } from '#db/types';

const publicColumns = { privateKey: false, preSharedKey: false } as const;
const withTags = { clientTags: { with: { tag: true } } } as const;

function flattenTags<
  T extends { clientTags: { tag: typeof tag.$inferSelect }[] },
>({ clientTags, ...row }: T) {
  return { ...row, tags: clientTags.map(({ tag }) => tag) };
}

/**
 * Matches clients carrying any of the given tags (by id or by name).
 *
 * The explicit return type keeps the inferred `/api/client` response type
 * shallow; inferring it pushes Nitro's typed `$fetch` past TS2321.
 */
function tagFilter(
  db: DBExecutor,
  { tagId, tagName }: Pick<ClientQueryType, 'tagId' | 'tagName'>
): SQL | undefined {
  const matches = [
    tagId?.length ? inArray(clientTag.tagId, tagId) : undefined,
    // Names match regardless of ASCII letter case, like tag uniqueness.
    tagName?.length
      ? inArray(
          sql`lower(${tag.name})`,
          tagName.map((name) => sql`lower(${name})`)
        )
      : undefined,
  ].filter((match) => match !== undefined);

  if (matches.length === 0) {
    return undefined;
  }

  return inArray(
    client.id,
    db
      .select({ id: clientTag.clientId })
      .from(clientTag)
      .innerJoin(tag, eq(clientTag.tagId, tag.id))
      .where(or(...matches))
  );
}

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

function clientFilter(
  db: DBExecutor,
  query: ClientQueryType,
  onlinePublicKeys: string[],
  now: number
) {
  const filter = query.filter?.trim();
  const pattern = filter ? `%${filter.toLowerCase()}%` : undefined;
  const expiry = sql`julianday(${client.expiresAt})`;
  const today = sql`julianday(${new Date(now).toISOString()})`;
  const nextWeek = sql`julianday(${new Date(now + 7 * 86400000).toISOString()})`;
  const statusFilters = {
    all: undefined,
    enabled: eq(client.enabled, true),
    disabled: eq(client.enabled, false),
    online: and(
      eq(client.enabled, true),
      inArray(client.publicKey, onlinePublicKeys)
    ),
    offline: and(
      eq(client.enabled, true),
      notInArray(client.publicKey, onlinePublicKeys)
    ),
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
    expiryFilters[query.expiry ?? 'all'],
    tagFilter(db, query)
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

  count() {
    return this.db.$count(client);
  }

  getEnabledSiteGateways() {
    return this.db.query.client.findMany({
      columns: { ipv4Address: true, ipv6Address: true, serverAllowedIps: true },
      where: and(
        eq(client.enabled, true),
        sql`json_array_length(${client.serverAllowedIps}) > 0`
      ),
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
    onlinePublicKeys: string[] = [],
    now = Date.now()
  ) {
    const where = and(
      userId === undefined ? undefined : eq(client.userId, userId),
      clientFilter(this.db, query, onlinePublicKeys, now)
    );
    return this.db.transaction(async (tx) => {
      const total = await tx.$count(client, where);
      const page = Math.min(
        query.page,
        Math.max(1, Math.ceil(total / query.pageSize))
      );
      const result = await tx.query.client.findMany({
        where,
        with: { oneTimeLink: true, ...withTags },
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
        clients: result.map((row) => publicListRow(flattenTags(row))),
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
      with: withTags,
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
      ...flattenTags(result),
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
      columns: { id: true, userId: true, expiresAt: true },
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
