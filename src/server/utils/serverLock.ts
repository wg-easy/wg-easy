import { execFileSync, spawnSync } from 'node:child_process';
import { closeSync, constants, fstatSync, openSync } from 'node:fs';

type TunnelKind = 'wireguard' | 'amneziawg';

const volumeLock = '/etc/wireguard/.wg-easy-server.lock';
const openFlags = constants.O_NOFOLLOW | constants.O_NONBLOCK;
const kindLock = (name: string, kind: TunnelKind) =>
  `${volumeLock}.${name}.${kind}`;

function lockFile(path: string, wait: boolean) {
  // Linux NFS clients propagate exclusive flocks on writable regular files.
  // Keep the inode in place so every process locks the same file.
  const fd = openSync(
    path,
    constants.O_CREAT | constants.O_RDWR | openFlags,
    0o600
  );
  try {
    if (!fstatSync(fd).isFile()) {
      throw new Error('Expected a regular file for the wg-easy server lock.');
    }
    execFileSync('flock', wait ? ['3'] : ['-n', '3'], {
      stdio: ['ignore', 'ignore', 'inherit', fd],
      timeout: wait ? 60_000 : undefined,
    });
    return fd;
  } catch (error) {
    closeSync(fd);
    throw error;
  }
}

export function lockServerVolume(
  name: string,
  kind: TunnelKind,
  wait: boolean
) {
  // Nuxt starts the next dev worker while the old one runs its down hooks.
  const volume = lockFile(volumeLock, wait);
  try {
    // A QR reader may briefly hold a shared lock while checking an idle marker.
    const protocol = lockFile(kindLock(name, kind), true);
    return () => {
      closeSync(protocol);
      closeSync(volume);
    };
  } catch (error) {
    closeSync(volume);
    throw error;
  }
}

export function runningTunnelKind(name: string): TunnelKind | undefined {
  for (const kind of ['wireguard', 'amneziawg'] as const) {
    let fd;
    try {
      fd = openSync(kindLock(name, kind), constants.O_RDONLY | openFlags);
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === 'ENOENT') {
        continue;
      }
      throw error;
    }
    try {
      if (!fstatSync(fd).isFile()) {
        throw new Error(
          'Expected a regular file for the wg-easy protocol lock.'
        );
      }
      const probe = spawnSync('flock', ['-s', '-n', '3'], {
        stdio: ['ignore', 'ignore', 'pipe', fd],
      });
      if (probe.status === 1 && !probe.stderr.length) {
        return kind;
      }
      if (probe.status !== 0) {
        throw (
          probe.error ?? new Error('Could not check the wg-easy protocol lock.')
        );
      }
    } finally {
      closeSync(fd);
    }
  }
}
