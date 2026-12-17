import { and, asc, desc, eq, or, sql } from 'drizzle-orm';

import { client } from '../client/schema';

import { user } from './schema';

import type { DBExecutor } from '#db/types';
import type { OAuthProvider } from '#shared/contracts/identity';
import type { AdminUserQueryType } from '#shared/contracts/user';
import { roles } from '#shared/utils/permissions';

// Escape LIKE wildcards so searching for `%` or `_` matches literally.
// SQLite's lower() only folds ASCII, so fold the filter the same way and
// leave other characters unchanged.
function likePattern(filter: string) {
  const folded = filter.replace(/[A-Z]/g, (c) => c.toLowerCase());
  return `%${folded.replace(/[\\%_]/g, '\\$&')}%`;
}

export class UserRepository {
  constructor(private readonly db: DBExecutor) {}

  async get(id: number) {
    return this.db.query.user.findFirst({ where: eq(user.id, id) });
  }

  async getByUsername(username: string) {
    return this.db.query.user.findFirst({ where: eq(user.username, username) });
  }

  async getByEmail(email: string) {
    return this.db.query.user.findFirst({ where: eq(user.email, email) });
  }

  async getByOAuth(provider: OAuthProvider, oauthId: string) {
    return this.db.query.user.findFirst({
      where: and(eq(user.oauthProvider, provider), eq(user.oauthId, oauthId)),
    });
  }

  async count() {
    return this.db.$count(user);
  }

  async countEnabledAdmins() {
    return this.db.$count(
      user,
      and(eq(user.role, roles.ADMIN), eq(user.enabled, true))
    );
  }

  /**
   * Lists users for administrators. Secrets (`password`, `totpKey`,
   * `oauthId`) are never selected.
   */
  async getPage(query: AdminUserQueryType) {
    const filter = query.filter?.trim();
    const where = filter
      ? or(
          sql`lower(${user.username}) LIKE ${likePattern(filter)} ESCAPE '\\'`,
          sql`lower(${user.name}) LIKE ${likePattern(filter)} ESCAPE '\\'`,
          sql`lower(${user.email}) LIKE ${likePattern(filter)} ESCAPE '\\'`
        )
      : undefined;
    const order = query.sort === 'desc' ? desc : asc;
    const orderColumn = {
      name: sql`lower(${user.name})`,
      username: sql`lower(${user.username})`,
      role: user.role,
      createdAt: user.createdAt,
    }[query.sortBy ?? 'username'];

    const total = await this.db.$count(user, where);
    const page = Math.min(
      query.page,
      Math.max(1, Math.ceil(total / query.pageSize))
    );
    const rows = await this.db
      .select({
        id: user.id,
        role: user.role,
        username: user.username,
        name: user.name,
        email: user.email,
        enabled: user.enabled,
        totpVerified: user.totpVerified,
        oauthProvider: user.oauthProvider,
        hasPassword: sql<number>`${user.password} IS NOT NULL`,
        // Drizzle drops table qualifiers inside single-table selects, which
        // would turn this correlation into `user_id = id`. Qualify by hand.
        clientCount: sql<number>`(SELECT COUNT(*) FROM clients_table WHERE clients_table.user_id = users_table.id)`,
        createdAt: user.createdAt,
        updatedAt: user.updatedAt,
      })
      .from(user)
      .where(where)
      .orderBy(order(orderColumn), order(user.id))
      .limit(query.pageSize)
      .offset((page - 1) * query.pageSize);

    return {
      users: rows.map((row) => ({
        ...row,
        hasPassword: Boolean(row.hasPassword),
        clientCount: Number(row.clientCount),
      })),
      total,
      page,
      pageSize: query.pageSize,
    };
  }

  async countClients(id: number) {
    return this.db.$count(client, eq(client.userId, id));
  }

  /** Moves every client owned by `fromId` to `toId`. */
  async reassignClients(fromId: number, toId: number) {
    return this.db
      .update(client)
      .set({ userId: toId })
      .where(eq(client.userId, fromId));
  }

  async insert(data: typeof user.$inferInsert) {
    return this.db.insert(user).values(data).returning();
  }

  async update(id: number, data: Partial<typeof user.$inferInsert>) {
    return this.db.update(user).set(data).where(eq(user.id, id));
  }

  /** Invalidates every existing session of the user. */
  async revokeSessions(id: number) {
    return this.db
      .update(user)
      .set({ sessionVersion: sql`${user.sessionVersion} + 1` })
      .where(eq(user.id, id));
  }

  async delete(id: number) {
    return this.db.delete(user).where(eq(user.id, id));
  }
}
