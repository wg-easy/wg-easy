import { execFileSync } from 'node:child_process';
import { closeSync, constants, fstatSync, openSync } from 'node:fs';

import { defineNitroPlugin } from 'nitropack/runtime';
import { getGracefulShutdownConfig } from 'nitropack/runtime/internal/shutdown';

import { connect } from '#db/sqlite';
import { setDatabase } from '#db';
import * as vpn from '#server/features/vpn/lifecycle';
import { initialize } from '#server/features/setup';
import { startMaintenance } from '#server/jobs/maintenance';
import { RELEASE, OLD_ENV, WG_ENV, WG_INITIAL_ENV } from '#server/utils/config';
import { publishHealthPort } from '#server/utils/healthPort';

export default defineNitroPlugin((nitroApp) => {
  console.log(`
┏━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┓
┃   wg-easy - https://github.com/wg-easy/wg-easy   ┃
┣━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┫
┃ wg-easy:  ${RELEASE.padEnd(38)} ┃
┃ Node:     ${process.version.padEnd(38)} ┃
┃ Platform: ${process.platform.padEnd(38)} ┃
┃ Arch:     ${process.arch.padEnd(38)} ┃
┗━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┛
`);
  if (OLD_ENV.PASSWORD || OLD_ENV.PASSWORD_HASH) {
    throw new Error(
      'You are using an invalid Configuration for wg-easy. Please follow https://wg-easy.github.io/wg-easy/latest/advanced/migrate/from-14-to-15/ to migrate.'
    );
  }
  // Hold the volume through manager restarts and offline repairs. A second
  // server must not migrate SQLite or consume the serving tunnel's expiries.
  // Linux NFS clients propagate exclusive flocks on writable regular files.
  // Leave the file in place so every server locks the same inode.
  const volume = openSync(
    '/etc/wireguard/.wg-easy-server.lock',
    constants.O_CREAT |
      constants.O_RDWR |
      constants.O_NOFOLLOW |
      constants.O_NONBLOCK,
    0o600
  );
  try {
    if (!fstatSync(volume).isFile()) {
      throw new Error('Expected a regular file for the wg-easy server lock.');
    }
    // Nuxt starts the next dev worker while the old worker runs its down hooks.
    // Give that handover time to release the shared open file description.
    execFileSync('flock', import.meta.dev ? ['3'] : ['-n', '3'], {
      stdio: ['ignore', 'ignore', 'inherit', volume],
      timeout: import.meta.dev ? 60_000 : undefined,
    });
  } catch (cause) {
    closeSync(volume);
    throw new Error(
      'Could not lock /etc/wireguard. Only one wg-easy server can use a configuration volume at a time.',
      { cause }
    );
  }
  if (!import.meta.dev) {
    publishHealthPort();
  }
  const connection = connect({
    interfaceName: WG_ENV.WG_INTERFACE,
    disableIpv6: WG_ENV.DISABLE_IPV6,
  });
  const httpDrained = Promise.withResolvers<undefined>();
  let shutdown: Promise<void> | undefined;
  let stopMaintenance: ReturnType<typeof startMaintenance> | undefined;
  const startup = connection.then(async (database) => {
    setDatabase(database.store);
    if (shutdown) {
      return;
    }
    if (WG_INITIAL_ENV.ENABLED) {
      await initialize({
        username: WG_INITIAL_ENV.USERNAME,
        password: WG_INITIAL_ENV.PASSWORD,
        host: WG_INITIAL_ENV.HOST,
        port: WG_INITIAL_ENV.PORT,
        ipv4Cidr: WG_INITIAL_ENV.IPV4_CIDR,
        ipv6Cidr: WG_INITIAL_ENV.IPV6_CIDR,
        dns: WG_INITIAL_ENV.DNS,
        allowedIps: WG_INITIAL_ENV.ALLOWED_IPS,
      });
    }
    if (!shutdown) {
      await vpn.start();
    }
    if (!shutdown) {
      stopMaintenance = startMaintenance(vpn.maintain);
    }
  });
  async function closeServer() {
    const database = await connection;
    console.log('Shutting down');
    const draining = Promise.allSettled([startup, stopMaintenance?.()]);
    try {
      await vpn.stop(httpDrained.promise);
    } finally {
      await draining;
      database.close();
    }
  }
  function stopServer() {
    return (shutdown ??= closeServer().finally(() => closeSync(volume)));
  }
  // Nitro calls close after draining HTTP. An in-flight restart can only
  // finish once closing the manager's input has interrupted its active hook.
  const config = getGracefulShutdownConfig();
  const signals =
    !import.meta.dev && !config.disabled ? config.signals.filter(Boolean) : [];
  function onSignal() {
    void stopServer().catch(() => {}); // The close hook observes this result.
  }
  for (const signal of signals) {
    process.on(signal, onSignal);
  }
  function finishShutdown() {
    for (const signal of signals) {
      process.off(signal, onSignal);
    }
    httpDrained.resolve(undefined);
    return stopServer();
  }
  nitroApp.hooks.hook('close', finishShutdown);
  return startup.catch(async (error) => {
    await (shutdown ?? finishShutdown()).catch(() => {});
    throw error;
  });
});
