import { execFile } from 'node:child_process';
import { lstat, readFile, rename, rmdir, unlink } from 'node:fs/promises';
import { join } from 'node:path';
import { promisify } from 'node:util';

import { expect, onTestFinished } from 'vitest';

import type { ModelDriver, Scenario } from './lifecycleModel';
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
  if (resource === 'gateway' || resource === 'listener') {
    throw new Error('Use the packaged resource adapter');
  }
  const [block, rejectMessage] = blocks[resource];
  const revokeInHook =
    phase !== 'early' &&
    seed % 2 !== 0 &&
    resource !== 'mtu' &&
    resource !== 'dns';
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
  const { driver, dir, control, readDevice, observe } = await simulatedHost(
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
      const present = await lstat(join(dir, 'link.json')).catch(
        (error: NodeJS.ErrnoException) => {
          if (error.code !== 'ENOENT') {
            throw error;
          }
        }
      );
      const device = present
        ? await readDevice()
        : { generation: null, port: null, peers: [], gateways: [] };
      if (resource === 'firewall') {
        for (const tool of ['iptables', 'ip6tables']) {
          const table = await readFile(join(dir, tool), 'utf8');
          if (present) {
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
