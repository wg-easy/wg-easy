import {
  lstat,
  mkdir,
  readFile,
  rename,
  rmdir,
  writeFile,
} from 'node:fs/promises';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { expect, onTestFinished, vi } from 'vitest';

import { ignoreMissing, simulatedManager } from './simulatedManager';
import { vpnDatabaseFixture, watchAssignments } from './database';
import { profileAddresses, type Action, type Driver } from './lifecycleModel';
import { testKey } from './wireguardKeys';
import { requestEvent } from './request';

import health from '#server/api/health.get';
import * as clients from '#server/features/vpn/clients';
import * as lifecycle from '#server/features/vpn/lifecycle';
import { download } from '#server/features/vpn/provisioning';
import { interfaceUpdateSchemas } from '#shared/contracts/interface';
import { roles } from '#shared/utils/permissions';

const config = vi.hoisted(() => ({
  WG_INTERFACE: 'wg0',
  WG_KIND: 'wireguard' as Driver['original']['protocol'],
  PORT: '51821',
  DISABLE_IPV6: false,
}));
vi.mock('#server/utils/config', () => ({ WG_ENV: config }));

// Change SQLite in the hook process while the controller waits.
export const disableInHook = `node -e 'new (require("node:sqlite").DatabaseSync)(process.env.WG_TEST_HOST + "/wg-easy.db").exec("UPDATE clients_table SET enabled = 0 WHERE id=1")'`;
export const expireInHook = `node -e 'new (require("node:sqlite").DatabaseSync)(process.env.WG_TEST_HOST + "/wg-easy.db").prepare("UPDATE clients_table SET expires_at = ? WHERE id=1").run(new Date().toISOString())'`;
export const inspectPostUp = `node -e 'const link = require(process.env.WG_TEST_HOST + "/link.json"); console.log({{port}}, link.Device.Peers?.length ?? 0)' >> "$WG_TEST_HOST/up"`;
export const breakGrantRead = `node -e 'new (require("node:sqlite").DatabaseSync)(process.env.WG_TEST_HOST + "/wg-easy.db").prepare("UPDATE clients_table SET server_allowed_ips=? WHERE id=1").run("[")'`;

export async function expectPacketGuards(dir: string, blocked: boolean) {
  for (const table of ['iptables', 'ip6tables']) {
    const rules = await readFile(join(dir, table), 'utf8');
    for (const selector of [
      'INPUT -i',
      'FORWARD -i',
      'FORWARD -o',
      'OUTPUT -o',
    ]) {
      expect(
        rules.includes(
          `-A ${selector} wg0 -m comment --comment "wg-easy rebuild wg0" -j DROP`
        )
      ).toBe(blocked);
    }
  }
}

// These expectations apply to the fixture's single staged subnet change.
// A restored network can still be ready while publication is pending.
export function unpublishedAfterDown(profile: string[], ready = false) {
  return {
    address: '10.8.0.42',
    profile,
    publications: 0,
    ready,
    hookRuns: 1,
    restartRequired: true,
  };
}

export async function restartAndVerify(
  driver: Driver,
  peers = [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`]
) {
  const next = await driver.step('restart');
  const { namespace, protocol, linkGroup } = driver.original;
  expect(next.generation.linkGroup).not.toBe(linkGroup);
  expect(next).toMatchObject({
    generation: { namespace, protocol },
    address: '10.91.0.2',
    profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
    gateways: ['10.91.0.1/24', 'fdcc:ad94:bacf:61a4::cafe:1/112'],
    port: 51901,
    peers,
    publications: 1,
    ready: true,
    hookRuns: 1,
    restartRequired: false,
    syncPending: false,
    rejected: false,
  });
  return next;
}

let running = false;
export async function simulatedHost(
  preDown = '',
  {
    postDown = '',
    backend = 'kernel',
    protocol = 'wireguard' as Driver['original']['protocol'],
    rejectMessage = 'listen port',
    filtering = false,
    learned = '',
    automaticMTU = false,
    gateway = false,
    noDownHook = false,
    serverEndpoint = '',
    dns = '',
  } = {}
) {
  // Shrinking a mismatch can create another fixture within this test.
  if (running) {
    await lifecycle.stop();
    running = false;
  }
  onTestFinished(() => {
    running = false;
    config.WG_KIND = 'wireguard';
  });
  config.WG_KIND = protocol;
  const {
    dir,
    control,
    live,
    readDevice,
    observeDevice,
    crashBeforeReply,
    interruptStats,
  } = await simulatedManager(backend);
  const url = 'file:' + join(dir, 'wg-easy.db');
  const { store } = await vpnDatabaseFixture(url);
  const observer = createClient({ url });
  onTestFinished(() => observer.close());
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  const peer = (await store.clients.get(1))!;
  const assignments = await watchAssignments(observer);
  // A malformed grant prevents the normal client and profile reads.
  const expectBrokenGrant = async (enabled: boolean) => {
    const saved = await observer.execute(
      'SELECT server_allowed_ips FROM clients_table WHERE id=1'
    );
    expect(saved.rows[0]?.server_allowed_ips).toBe('[');
    expect(await assignments()).toEqual([
      {
        id: 1,
        ipv4: '10.8.0.42',
        ipv6: peer.ipv6Address,
        enabled: Number(enabled),
        writes: 0,
      },
    ]);
  };
  if (serverEndpoint) {
    await store.clients.update(1, { serverEndpoint });
  }
  if (dns) {
    await control('dns', dns);
  }
  if (filtering) {
    await store.interfaces.update({ firewallEnabled: true });
  }
  if (automaticMTU) {
    await store.interfaces.update({ mtu: null });
  }
  if (gateway) {
    await store.interfaces.update({ routingTable: '600' });
  }
  if (protocol === 'amneziawg') {
    await store.interfaces.update({ h1: '5', h2: '6', h3: '7', h4: '8' });
  }
  const network = await store.interfaces.get();
  const settings = interfaceUpdateSchemas[protocol].parse(network);
  const count = (command: string) =>
    ['echo ran >> "$WG_TEST_HOST/runs"', command].filter(Boolean).join(' && ');
  const onlyPostDown = !preDown && !!postDown;
  await store.hooks.update({
    preUp: '',
    postUp: '',
    preDown: onlyPostDown || noDownHook ? '' : count(preDown),
    postDown: onlyPostDown ? count(postDown) : postDown,
  });
  await control('runs');
  if (learned) {
    await mkdir(join(dir, '.wg-easy'), { mode: 0o700 });
    await writeFile(
      join(dir, '.wg-easy/go-learned-wg0'),
      JSON.stringify({
        namespace: 'simulated',
        peers: { [peer.publicKey]: learned },
      }),
      { mode: 0o600 }
    );
  }
  try {
    await lifecycle.start();
    expect(await lifecycle.tunnelReady()).toBe(true);
  } catch (error) {
    // A replay can replace the active database before fixture teardown.
    await lifecycle.stop().catch(() => {});
    throw error;
  }
  running = true;
  const { generation: original } = await live();
  await lifecycle.commit(
    (tx) => tx.hooks.update({ preDown: '', postDown: '' }),
    'live'
  );
  const admin = { id: 1, role: roles.ADMIN };
  const observe = async (includeGrant = false) => {
    const status = lifecycle.interfaceStatus(await store.interfaces.get());
    const saved = await observer.execute(
      'SELECT ipv4_address, ipv6_address, enabled, public_key, (SELECT count(*) FROM publications WHERE client_id=1) AS publications FROM clients_table WHERE id=1'
    );
    expect(saved.rows[0]?.ipv6_address, 'SQLite IPv6 address').toBe(
      peer.ipv6Address
    );
    const response = await health(requestEvent('http://localhost/api/health'));
    expect([204, 503]).toContain(response.status);
    return {
      address: String(saved.rows[0]?.ipv4_address),
      ...(includeGrant
        ? {
            enabled: saved.rows[0]?.enabled === 1,
            savedKey: String(saved.rows[0]?.public_key),
          }
        : {}),
      publications: Number(saved.rows[0]?.publications),
      profile: profileAddresses((await download(admin, 1)).contents),
      ready: response.status === 204,
      restartRequired: status.restartRequired,
      syncPending: status.syncPending || !!status.syncReason,
      hookRuns: (await readFile(join(dir, 'runs'), 'utf8'))
        .split('\n')
        .filter(Boolean).length,
    };
  };
  let rotations = 0;
  const rotate = () => ({ publicKey: testKey(52 + rotations++) });
  const failedWrites = {
    beforeWrite: [
      'before:peers',
      () => ({ serverEndpoint: '198.51.100.1:51820' }),
    ],
    lostAck: ['after:peers', () => ({ serverAllowedIps: ['192.0.2.10/32'] })],
    lostRotation: ['after:peers', rotate],
    failSync: ['read-routes', () => ({ name: 'Updated' })],
  } as const;
  const driver = {
    simulated: true,
    conflict: 'early' as const,
    original,
    key: peer.publicKey,
    ipv6: peer.ipv6Address,
    async act(action: Action) {
      let rejected = false;
      switch (action) {
        case 'save':
        case 'restage':
          await lifecycle.commitInterface({
            ...settings,
            port: action === 'save' ? 51901 : 51902,
          });
          await lifecycle.stageCidrs({
            ipv4Cidr: action === 'save' ? '10.91.0.0/24' : '10.92.0.0/24',
            ipv6Cidr: network.ipv6Cidr,
          });
          if (gateway) {
            await lifecycle.commitClient(admin, (tx) =>
              tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
            );
          }
          break;
        case 'expire':
          await store.clients.update(1, { expiresAt: '2000-01-01' });
          await lifecycle.maintain();
          expect((await store.clients.get(1))?.enabled).toBe(false);
          break;
        case 'rotate':
          await lifecycle.commitClient(admin, (tx) =>
            tx.clients.update(1, rotate())
          );
          break;
        case 'lostRevoke':
          await crashBeforeReply('"accessProof"', () =>
            expect(clients.apply(admin, 1, 'disable')).rejects.toMatchObject({
              status: 503,
              data: { committed: true },
            })
          );
          rejected = true;
          break;
        case 'armCheckpoint':
          await lifecycle.commit(
            (tx) =>
              tx.hooks.update({
                preDown: count(
                  'if test -s "$WG_TEST_HOST/block-checkpoint"; then record="$WG_TEST_HOST/.wg-easy/go-hooks-$INTERFACE" && mv "$record" "$record.previous" && mkdir "$record"; fi'
                ),
              }),
            'live'
          );
          break;
        case 'checkpoint': {
          await lifecycle.commit(
            (tx) => tx.hooks.update({ preDown: '' }),
            'live'
          );
          const restore = async () => {
            await control('block-checkpoint');
            const file = join(dir, '.wg-easy/go-hooks-wg0');
            const backup = file + '.previous';
            if (await lstat(backup).catch(ignoreMissing)) {
              await rmdir(file);
              await rename(backup, file);
            }
          };
          await control('block-checkpoint', 'yes');
          try {
            await expect(lifecycle.restart()).rejects.toThrow(
              /directory|exists/
            );
            rejected = true;
          } finally {
            await restore().catch((error: unknown) => {
              // Preserve any earlier failure of the restart assertion.
              if (rejected) {
                throw error;
              }
            });
          }
          break;
        }
        case 'enable':
        case 'disable':
          if (action === 'enable') {
            await store.clients.update(1, { expiresAt: null });
          }
          await clients.apply(admin, 1, action);
          break;
        case 'maintain':
          await lifecycle.maintain();
          break;
        case 'interrupt': {
          await interruptStats();
          await lifecycle.maintain();
          break;
        }
        case 'beforeWrite':
        case 'lostAck':
        case 'lostRotation':
        case 'failSync': {
          const [fault, update] = failedWrites[action];
          await control('fault', fault);
          try {
            await expect(
              lifecycle.commitClient(admin, (tx) =>
                tx.clients.update(1, update())
              )
            ).rejects.toThrow(fault);
            rejected = true;
          } finally {
            await control('fault');
          }
          break;
        }
        case 'release':
          await control(gateway ? 'default-table' : 'occupied');
          break;
        case 'restart':
          await lifecycle.restart().catch((error: Error) => {
            if (!error.message.includes(rejectMessage)) {
              throw error;
            }
            rejected = true;
          });
          break;
        default:
          throw new Error('Unsupported action ' + action);
      }
      return { ...(await observe(true)), rejected };
    },
    async step(action: Action) {
      return {
        ...(await driver.act(action)),
        ...(await readDevice(action !== 'checkpoint')),
      };
    },
  };
  return {
    driver,
    control,
    live,
    observe,
    readDevice,
    observeDevice,
    dir,
    store,
    crashBeforeReply,
    interruptStats,
    assignments,
    expectBrokenGrant,
  };
}
