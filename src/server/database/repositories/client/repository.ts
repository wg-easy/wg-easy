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
  asc,
  desc,
  getTableColumns,
  gt,
  lte,
  type SQL,
} from 'drizzle-orm';

import { decodeHooks, hookColumns, omitRawHooks } from '../hooks/columns';
import type { HookFields } from '../hooks/columns';
import { oneTimeLink } from '../oneTimeLink/schema';

import { client } from './schema';

import type { ClientQueryType } from '#shared/contracts/client';
import type { DBExecutor } from '#db/types';

const publicColumns = {
  ...omitRawHooks,
  privateKey: false,
  preSharedKey: false,
} as const;
const clientHooks = hookColumns(client);
const { privateKey, preSharedKey, ...listColumns } = getTableColumns(client);
const hasPrivateKey = sql<number>`${privateKey} IS NOT NULL`.as(
  'has_private_key'
);

function withTimestamps<
  T extends HookFields & { createdAt: string; updatedAt: string },
>(row: T) {
  const { createdAt, updatedAt, ...fields } = decodeHooks(row);
  return {
    ...fields,
    createdAt: new Date(createdAt),
    updatedAt: new Date(updatedAt),
  };
}

function publicListRow<
  T extends HookFields & {
    createdAt: string;
    updatedAt: string;
    hasPrivateKey: number;
  },
>({ hasPrivateKey, ...row }: T) {
  return { ...withTimestamps(row), hasPrivateKey: Boolean(hasPrivateKey) };
}

// Bind the entire list once to stay within SQLite's parameter limit.
function hasPeerKey(keys: string[]) {
  return sql`${client.publicKey} IN (SELECT value FROM json_each(${JSON.stringify(keys)}))`;
}

// SQLite rounds submillisecond fractions and limits timezone offsets to 14 hours.
// Saved ISO expiries retain their spelling, so truncate the local timestamp and
// apply its signed offset separately to match Date.parse.
function expiryMilliseconds() {
  const date = client.expiresAt;
  const hasOffset = sql`${date} GLOB '*[+-]??:??'`;
  const local = sql`case when ${hasOffset}
    then substr(${date}, 1, length(${date}) - 6) else ${date} end`;
  const offset = sql`case when ${hasOffset} then
    (case substr(${date}, -6, 1) when '+' then 1 else -1 end)
    * (substr(${date}, -5, 2) * 60 + substr(${date}, -2))
    else 0 end`;
  return sql`(round(unixepoch(substr(${local}, 1, 23), 'subsec') * 1000)
    - (${offset}) * 60000)`;
}

// v15.5 also accepted free-form dates. Parse spellings outside the two common
// database formats directly. Concurrent API writes use ISO formats handled above.
async function legacyExpiryInstants(db: DBExecutor, owner?: SQL) {
  const date = client.expiresAt;
  const rows = await db
    .selectDistinct({ spelling: sql<string>`json_quote(${date})` })
    .from(client)
    .where(
      and(
        owner,
        isNotNull(date),
        // Skip date-only and UTC timestamps emitted by the UI. Round-trip the
        // calendar fields so malformed lookalikes still reach Date.parse.
        sql`not (${date} glob '[0-9]*' and (
          ${date} is date(${date}, '+0 seconds')
          or ${date} is strftime('%Y-%m-%dT%H:%M:%fZ', ${date}, '+0 seconds')
        ))`
      )
    );
  const instants = new Map<string, number | null>();
  for (const { spelling } of rows) {
    const raw = JSON.parse(spelling) as string;
    const instant = Date.parse(raw);
    instants.set(raw, Number.isNaN(instant) ? null : instant);
  }
  return instants.size
    ? JSON.stringify(Object.fromEntries(instants))
    : undefined;
}

function clientOrder(query: ClientQueryType, expiry: SQL) {
  const order = query.sort === 'desc' ? desc : asc;
  switch (query.sortBy) {
    case 'createdAt':
      return [order(sql`julianday(${client.createdAt})`), order(client.id)];
    case 'expiresAt':
      return [asc(isNull(client.expiresAt)), order(expiry), order(client.id)];
    case 'ipv4Address': {
      // Quote stored text before splitting it. Older imports accepted malformed
      // addresses, which must remain visible for repair when this sort is used.
      const parts = sql`'[' || replace(json_quote(${client.ipv4Address}), '.', '","') || ']'`;
      const octets = [0, 1, 2, 3].map((index) =>
        order(sql`cast(json_extract(${parts}, ${`$[${index}]`}) as integer)`)
      );
      return [...octets, order(client.id)];
    }
    default:
      return [order(client.name), order(client.id)];
  }
}

function clientFilter(
  query: ClientQueryType,
  matchingPeerKeys: string[],
  now: number,
  expiry: SQL
) {
  const filter = query.filter?.trim();
  const pattern = filter ? `%${filter.toLowerCase()}%` : undefined;
  const matchingPeers = and(
    eq(client.enabled, true),
    hasPeerKey(matchingPeerKeys),
    sql`coalesce(${expiry} > ${now}, 1)`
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
    expired: lte(expiry, now),
    expiring: and(gt(expiry, now), lte(expiry, now + 7 * 86400000)),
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
      columns: omitRawHooks,
      extras: clientHooks,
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

  /**
   * Returns all clients without sensitive data
   */
  async getAllPublic() {
    const result = await this.db.query.client.findMany({
      with: { oneTimeLink: true },
      columns: publicColumns,
      extras: { ...clientHooks, hasPrivateKey },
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
    const comparesExpiry =
      query.status === 'online' ||
      query.status === 'offline' ||
      query.expiry === 'expiring' ||
      query.expiry === 'expired' ||
      query.sortBy === 'expiresAt';
    const legacy = comparesExpiry
      ? await legacyExpiryInstants(this.db, owner)
      : undefined;
    const expiry = legacy
      ? sql`case when legacy_expiries.key is null then ${expiryMilliseconds()} else legacy_expiries.value end`
      : expiryMilliseconds();
    const where = and(
      owner,
      clientFilter(query, matchingPeerKeys, now, expiry)
    );
    const { pageSize } = query;
    const candidates = this.db
      .select({
        id: client.id,
        position:
          sql<number>`row_number() over (order by ${sql.join(clientOrder(query, expiry), sql`, `)})`.as(
            'position'
          ),
        total: sql<number>`count(*) over ()`.as('total'),
      })
      .from(client);
    if (legacy) {
      // Materialize the distinct keys so SQLite can index the join.
      candidates.leftJoin(
        sql`(select key, value from json_each(${legacy}) group by key) as legacy_expiries`,
        sql`legacy_expiries.key = ${client.expiresAt}`
      );
    }
    const ranked = this.db.$with('ranked_clients').as(candidates.where(where));
    // Rank only IDs, then fetch the public fields and links for the clamped page.
    const rows = await this.db
      .with(ranked)
      .select({
        ...listColumns,
        ...clientHooks,
        hasPrivateKey,
        oneTimeLink,
        total: ranked.total,
      })
      .from(ranked)
      .innerJoin(client, eq(client.id, ranked.id))
      .leftJoin(oneTimeLink, eq(oneTimeLink.id, client.id))
      .where(
        sql`cast((${ranked.position} - 1) / ${pageSize} as integer)
        = min(${query.page - 1}, cast((${ranked.total} - 1) / ${pageSize} as integer))`
      )
      .orderBy(asc(ranked.position));
    const total = rows[0]?.total ?? 0;
    return {
      clients: rows.map(({ total: _total, ...row }) => publicListRow(row)),
      total,
      page: Math.min(query.page, Math.max(1, Math.ceil(total / pageSize))),
      pageSize,
    };
  }

  /**
   * Includes WireGuard secrets. JSON API responses should use {@link getPublic}.
   */
  async get(id: number) {
    const row = await this.db.query.client.findFirst({
      where: eq(client.id, id),
      columns: omitRawHooks,
      extras: clientHooks,
    });
    return row && decodeHooks(row);
  }

  // One SQLite snapshot includes the client's keys, address and profile
  // defaults. A read must not reserve the writer while publication is open.
  async getProfile(id: number) {
    const row = await this.db.query.client.findFirst({
      where: eq(client.id, id),
      columns: omitRawHooks,
      extras: clientHooks,
      with: { interface: { with: { userConfig: true } } },
    });
    return row && decodeHooks(row);
  }

  /**
   * Returns one client without sensitive data
   */
  async getPublic(id: number) {
    const result = await this.db.query.client.findFirst({
      where: eq(client.id, id),
      columns: publicColumns,
      extras: {
        ...clientHooks,
        hasPrivateKey,
        hasPreSharedKey: sql<number>`${preSharedKey} IS NOT NULL`.as(
          'has_pre_shared_key'
        ),
      },
    });
    if (!result) {
      return undefined;
    }

    return {
      ...decodeHooks(result),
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
