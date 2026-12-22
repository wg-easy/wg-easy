import { createClient } from '@libsql/client';
import { drizzle } from 'drizzle-orm/libsql';

import { DATABASE_PATH, restrictDatabaseFile } from '#server/database/file';
import * as schema from '#server/database/schema';

//const client = createClient({ url: 'file:../data/wg-easy.db' });
await restrictDatabaseFile(DATABASE_PATH);
const client = createClient({ url: `file:${DATABASE_PATH}` });
export const db = drizzle({ client, schema });

export { schema };
