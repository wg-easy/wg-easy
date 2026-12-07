import { tracingChannel } from 'node:diagnostics_channel';
import { closeSync, openSync, rmSync, writeFileSync } from 'node:fs';
import { Server as HttpServer } from 'node:http';
import { Server as HttpsServer } from 'node:https';

// Docker starts its health probe in a separate process. Publish the TCP port
// Nitro actually bound when Linux assigns it, after taking the volume lease.
export function publishHealthPort() {
  if (
    process.platform !== 'linux' ||
    process.env.NITRO_UNIX_SOCKET ||
    Number(process.env.NITRO_PORT || process.env.PORT || 51821) !== 0
  ) {
    return;
  }
  const { asyncEnd } = tracingChannel('net.server.listen');
  function listening(message: unknown) {
    const { server } = message as { server: unknown };
    if (!(server instanceof HttpServer || server instanceof HttpsServer)) {
      return;
    }
    const address = server.address();
    if (!address || typeof address === 'string') {
      return;
    }
    asyncEnd.unsubscribe(listening);
    try {
      // The leased configuration volume is writable even with a read-only root.
      const file = '/etc/wireguard/.wg-easy-health-port';
      rmSync(file, { force: true });
      const fd = openSync(file, 'wx', 0o600);
      // The health probe verifies this open file description. Closing the
      // listener or killing the process invalidates even a leftover record.
      server.once('close', () => closeSync(fd));
      writeFileSync(
        fd,
        JSON.stringify({ pid: process.pid, fd, port: address.port })
      );
    } catch (error) {
      console.warn('Could not publish Docker healthcheck port', error);
    }
  }
  asyncEnd.subscribe(listening);
}
