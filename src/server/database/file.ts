import { chmod, open } from 'node:fs/promises';

export const DATABASE_PATH = '/etc/wireguard/wg-easy.db';

// SQLite sidecars left behind by an earlier run (e.g. a hot journal after a
// crash) keep whatever mode they were created with.
const SIDECAR_SUFFIXES = ['-journal', '-wal', '-shm'];

// The database holds private keys, so keep it owner-only like wg0.conf.
// New sidecars get the database file's mode from SQLite.
export async function restrictDatabaseFile(path: string): Promise<void> {
  const file = await open(path, 'a', 0o600);
  try {
    await file.chmod(0o600);
  } finally {
    await file.close();
  }

  for (const suffix of SIDECAR_SUFFIXES) {
    try {
      await chmod(path + suffix, 0o600);
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== 'ENOENT') {
        throw error;
      }
    }
  }
}
