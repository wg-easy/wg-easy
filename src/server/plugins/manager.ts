import { execFileSync } from 'node:child_process';
import { closeSync, openSync } from 'node:fs';

import { defineNitroPlugin } from 'nitropack/runtime';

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
  const volume = openSync('/etc/wireguard', 'r');
  try {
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
  const startup = startServer().catch((error) => {
    closeSync(volume);
    throw error;
  });
  // Nitro can shut down a worker while its startup hooks are still running.
  nitroApp.hooks.hook('close', async () => {
    const stopServer = await startup;
    try {
      await stopServer();
    } finally {
      closeSync(volume);
    }
  });
  return startup;
});

async function startServer() {
  const database = await connect({
    interfaceName: WG_ENV.WG_INTERFACE,
    disableIpv6: WG_ENV.DISABLE_IPV6,
  });
  setDatabase(database.store);
  try {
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
    await vpn.start();
  } catch (error) {
    await vpn.stop().catch(() => {});
    database.close();
    throw error;
  }
  const stopMaintenance = startMaintenance(vpn.maintain);
  return async () => {
    console.log('Shutting down');
    await stopMaintenance();
    try {
      await vpn.stop();
    } finally {
      database.close();
    }
  };
}
