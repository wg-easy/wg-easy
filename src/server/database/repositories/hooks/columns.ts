import { sql } from 'drizzle-orm';
import type { AnySQLiteColumn } from 'drizzle-orm/sqlite-core';

export const omitRawHooks = {
  preUp: false,
  postUp: false,
  preDown: false,
  postDown: false,
} as const;

// libSQL truncates TEXT results at NUL. Preserve the full saved command so
// validation can reject it and an administrator can edit it.
export function hookColumns(
  table: Record<keyof typeof omitRawHooks, AnySQLiteColumn>
) {
  function command(column: AnySQLiteColumn) {
    return sql<string>`json_quote(${column})`.as(`encoded_${column.name}`);
  }
  return {
    preUp: command(table.preUp),
    postUp: command(table.postUp),
    preDown: command(table.preDown),
    postDown: command(table.postDown),
  };
}

export type HookFields = Record<keyof typeof omitRawHooks, string>;

export function decodeHooks<T extends HookFields>(row: T): T {
  return {
    ...row,
    preUp: JSON.parse(row.preUp) as string,
    postUp: JSON.parse(row.postUp) as string,
    preDown: JSON.parse(row.preDown) as string,
    postDown: JSON.parse(row.postDown) as string,
  };
}
