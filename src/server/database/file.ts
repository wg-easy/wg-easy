import { chmod, open, stat } from 'node:fs/promises';

export const DATABASE_PATH = '/etc/wireguard/wg-easy.db';

// SQLite only resets the mode of an empty sidecar, so a nonempty -wal left by
// an unclean shutdown keeps whatever mode it was created with.
const SIDECAR_SUFFIXES = ['-journal', '-wal', '-shm'];

// Any group or other permission bit.
const NOT_PRIVATE = 0o077;

// The database holds private keys, so keep it owner-only like wg0.conf.
// Files that are already private are left alone, so a process that can write
// the database but does not own it still starts.
export async function restrictDatabaseFile(path: string): Promise<void> {
  const file = await open(path, 'a', 0o600);
  try {
    const { mode } = await file.stat();
    if (mode & NOT_PRIVATE) {
      await file.chmod(0o600);
    }
  } finally {
    await file.close();
  }

  for (const suffix of SIDECAR_SUFFIXES) {
    try {
      const { mode } = await stat(path + suffix);
      if (mode & NOT_PRIVATE) {
        await chmod(path + suffix, 0o600);
      }
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== 'ENOENT') {
        throw error;
      }
    }
  }
}
