import { createClient, type Client } from '@libsql/client';
import { drizzle } from 'drizzle-orm/libsql';

import * as schema from './schema';
import { ClientRepository } from './repositories/client/repository';
import { InterfaceRepository } from './repositories/interface/repository';
import { HooksRepository } from './repositories/hooks/repository';
import { UserConfigRepository } from './repositories/userConfig/repository';
import { OneTimeLinkRepository } from './repositories/oneTimeLink/repository';
import { PeerWithdrawalRepository } from './repositories/peerWithdrawal/repository';
import { UserRepository } from './repositories/user/repository';
import { GeneralRepository } from './repositories/general/repository';
import type { DBExecutor, DBType } from './types';

function repositories(db: DBExecutor, interfaceName: string) {
  return {
    clients: new ClientRepository(db),
    interfaces: new InterfaceRepository(db, interfaceName),
    hooks: new HooksRepository(db, interfaceName),
    userConfigs: new UserConfigRepository(db, interfaceName),
    oneTimeLinks: new OneTimeLinkRepository(db),
    peerWithdrawals: new PeerWithdrawalRepository(db),
    users: new UserRepository(db),
    general: new GeneralRepository(db),
  };
}

export type Repositories = ReturnType<typeof repositories>;

/** One executor is shared by every repository participating in an operation. */
export function createStore(
  db: DBType,
  interfaceName: string,
  file?: { url: string; client: Client }
) {
  return {
    ...repositories(db, interfaceName),
    transaction<T>(operation: (repositories: Repositories) => Promise<T>) {
      return db.transaction((tx) => operation(repositories(tx, interfaceName)));
    },
    async linkTransaction<T>(
      operation: (repositories: Repositories) => Promise<T>
    ) {
      if (!file || file.client.closed) {
        return this.transaction(operation);
      }
      // A failed BEGIN IMMEDIATE can leave a statement active in libSQL's
      // pool. Isolate each redemption attempt so a busy writer cannot poison
      // a later save or keep another process from committing.
      const client = createClient({ url: file.url });
      try {
        const writer = drizzle({ client, schema });
        return await writer.transaction((tx) =>
          operation(repositories(tx, interfaceName))
        );
      } finally {
        client.close();
      }
    },
  };
}

export type DatabaseStore = ReturnType<typeof createStore>;
