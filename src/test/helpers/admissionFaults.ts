import { execFile } from 'node:child_process';
import { lstat, readFile, rename, rmdir, stat, unlink } from 'node:fs/promises';
import { join } from 'node:path';
import { promisify } from 'node:util';

import { expect, onTestFinished } from 'vitest';

import {
  revokesInHook,
  type ModelDriver,
  type Scenario,
} from './lifecycleModel';
import { simulatedHost } from './simulatedHost';

import { WG_ENV } from '#server/utils/config';

// Change the same raw resource from outside the manager or inside a real
// hook. No injected command decides which generation should survive.
const uplink = (mtu: number) =>
  JSON.stringify({
    prefix: '198.51.100.77/32',
    port: 51901,
    peerPort: 51821,
    mtu,
  });
const disable = `node -e 'new (require("node:sqlite").DatabaseSync)(process.env.WG_TEST_HOST + "/wg-easy.db").exec("UPDATE clients_table SET enabled=0 WHERE id=1")'`;

export async function admissionFault({
  phase,
  seed,
  resource,
}: Scenario): Promise<ModelDriver> {
  if (resource === 'gateway' || resource === 'listener') {
    return occupyResource({ phase, resource, seed });
  }
  const post = phase === 'postDown';
  const restoreTool = post ? 'ip6tables-restore' : 'ip6tables-delete-chain';
  const blocks = {
    export: ['mv wg0.conf saved.conf && mkdir wg0.conf', 'wg0.conf'],
    driver: [
      'echo userspace > driver && echo tun > fault',
      'simulated failure: tun',
    ],
    socket: [
      'mkdir -p amneziawg && echo operator > operator && ln operator amneziawg/.wg-easy',
      '.wg-easy',
    ],
    firewall: [`echo ${restoreTool} > fault`, restoreTool],
    mtu: [`echo '${uplink(100)}' > uplink`, 'automatic MTU'],
    dns: [': > dns', 'no such host'],
  } as const;
  const [block, rejectMessage] = blocks[resource];
  const revokeInHook = revokesInHook({ phase, seed, resource });
  const command = ['cd "$WG_TEST_HOST"', block, revokeInHook ? disable : '']
    .filter(Boolean)
    .join(' && ');
  if (resource === 'mtu') {
    const saved = WG_ENV.DISABLE_IPV6;
    WG_ENV.DISABLE_IPV6 = true;
    onTestFinished(() => {
      WG_ENV.DISABLE_IPV6 = saved;
    });
  }
  const { driver, dir, control, observeDevice, observe } = await simulatedHost(
    phase === 'preDown' ? command : '',
    {
      postDown: post ? command : '',
      noDownHook: phase === 'early',
      rejectMessage,
      automaticMTU: resource === 'mtu',
      filtering: resource === 'firewall',
      ...(resource === 'dns'
        ? { dns: '198.51.100.77', serverEndpoint: 'peer.test:51821' }
        : resource === 'mtu'
          ? { serverEndpoint: '198.51.100.77:51821' }
          : {}),
    }
  );

  const target = join(dir, 'wg0.conf');
  const slot = join(dir, 'amneziawg/.wg-easy');
  async function repair() {
    switch (resource) {
      case 'driver':
        await control('driver', 'kernel');
        return control('fault');
      case 'export':
        await rmdir(target);
        return rename(join(dir, 'saved.conf'), target);
      case 'socket':
        expect(await readFile(slot, 'utf8')).toBe('operator\n');
        return unlink(slot);
      case 'firewall':
        return control('fault');
      case 'mtu':
        return control('uplink', uplink(1450));
      case 'dns':
        return control('dns', '198.51.100.78');
    }
  }

  let armAfterSave = phase === 'early';
  return {
    ...driver,
    resource,
    conflict: phase,
    revokeInHook,
    async step(action) {
      if (action === 'release') {
        await repair();
      }
      const state =
        action === 'release'
          ? { ...(await observe(true)), rejected: false }
          : await driver.act(action);
      if (action === 'save' && armAfterSave) {
        // Arm the fault after staging so save-time checks see a healthy host.
        await promisify(execFile)('bash', ['-ec', command]);
        armAfterSave = false;
      }
      if (resource === 'socket' && action === 'restart' && state.rejected) {
        expect(await readFile(slot, 'utf8')).toBe('operator\n');
        expect((await lstat(slot)).ino).toBe(
          (await lstat(join(dir, 'operator'))).ino
        );
      }
      const device = await observeDevice();
      if (resource === 'firewall') {
        for (const tool of ['iptables', 'ip6tables']) {
          const table = await readFile(join(dir, tool), 'utf8');
          if (device.generation) {
            expect(table).toContain('-A INPUT -i wg0 -j WG_CLIENTS_wg0');
            expect(table).toContain('-A FORWARD -i wg0 -j WG_CLIENTS_wg0');
          } else {
            expect(table).toBe('');
          }
        }
      }
      return {
        ...state,
        ...device,
      };
    },
  };
}

async function occupyResource({
  phase,
  resource,
  seed,
}: Scenario): Promise<ModelDriver> {
  const gateway = resource === 'gateway';
  // Sample the four protocol/driver combinations without multiplying the
  // number of cases. Short packaged histories keep the packaged defaults.
  const alternate = gateway && seed % 2 !== 0;
  const protocol = alternate && phase !== 'early' ? 'amneziawg' : 'wireguard';
  const userspace = alternate && phase !== 'postDown';
  const occupy = gateway
    ? 'echo 600 > "$WG_TEST_HOST/default-table"'
    : 'echo 51901 > "$WG_TEST_HOST/occupied"';
  const { driver, control, dir, observeDevice } = await simulatedHost(
    phase === 'preDown' ? occupy : '',
    {
      postDown: phase === 'postDown' ? occupy : '',
      rejectMessage: gateway ? 'conflicting route' : 'listen port',
      noDownHook: gateway && phase === 'early',
      gateway,
      protocol,
      backend: userspace ? 'userspace' : 'kernel',
    }
  );
  expect(driver.original.protocol).toBe(protocol);
  if (gateway) {
    await control('default-table', phase === 'early' ? '600' : '');
  } else if (phase === 'early') {
    await control('occupied', '51901');
  }
  const read = (file: string) => readFile(join(dir, file), 'utf8');
  return {
    ...driver,
    conflict: phase,
    resource,
    async step(action) {
      const observed = {
        ...(await driver.act(action)),
        ...(await observeDevice(action !== 'checkpoint')),
      };
      if (!gateway || !observed.generation) {
        return observed;
      }
      if (userspace) {
        expect((await stat(join(dir, protocol, 'wg0.sock'))).isSocket()).toBe(
          true
        );
      }
      const operator = (await read('default-table')).trim();
      return {
        ...observed,
        defaultTable:
          JSON.parse(await read('link.json')).Defaults?.['0.0.0.0/0'] ?? null,
        operatorTable: operator ? Number(operator) : null,
      };
    },
  };
}
