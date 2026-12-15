import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { expect, onTestFinished, test, vi } from 'vitest';

import {
  checkSequence,
  hookPhase,
  sequence,
  seeds,
  type Driver,
} from '../helpers/lifecycleModel';
import { outcome } from '../helpers/tunnelManager';
import { vpnFixture } from '../helpers/vpn';

import * as lifecycle from '#server/features/vpn/lifecycle';
import * as clients from '#server/features/vpn/clients';
import { interfaceUpdateSchemas } from '#shared/contracts/interface';
import { roles } from '#shared/utils/permissions';

const admin = { id: 1, role: roles.ADMIN };

async function adapter(phase: 'preDown' | 'postDown'): Promise<Driver> {
  const dir = await mkdtemp(join(tmpdir(), 'wg-model-'));
  onTestFinished(() => rm(dir, { recursive: true, force: true }));
  const url = 'file:' + join(dir, 'wg-easy.db');
  const { store, manager } = await vpnFixture(url);
  const observer = createClient({ url });
  onTestFinished(() => observer.close());
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  const peer = (await store.clients.get(1))!;
  const network = await store.interfaces.get();
  const settings = interfaceUpdateSchemas.wireguard.parse(network);
  await store.hooks.update({ preDown: '', postDown: '', [phase]: 'take-port' });
  let exited = Promise.withResolvers<Error | undefined>();
  manager.exited = exited.promise;
  vi.spyOn(console, 'error').mockImplementation(() => {});
  let armed = false;
  let index = 0;
  let port = 0;
  let ready = false;
  let syncPending = false;
  let occupied = false;
  let hookRuns = 0;
  let peers: string[] = [];
  const identity = () => ({ namespace: 'test', index, linkGroup: index });
  const start = manager.startTunnel.getMockImplementation()!;
  const apply = manager.applyTunnel.getMockImplementation()!;
  type Settings = Parameters<typeof apply>[0];
  let prepared: Settings | undefined;
  const update = (settings: Settings) => {
    peers = settings.clients.map(
      ({ publicKey, ipv4Address, ipv6Address }) =>
        `${publicKey} ${ipv4Address}/32 ${ipv6Address}/128`
    );
  };
  manager.ready.mockImplementation(async () => ready);
  manager.startTunnel.mockImplementation(async (settings) => {
    // A ticket sends only the prepared snapshot to the device.
    const installing = settings.ticket ? prepared! : settings;
    prepared = undefined;
    index++;
    armed = installing.hooks[phase] === 'take-port';
    ready = true;
    syncPending = false;
    port = installing.device.listenPort;
    update(installing);
    return { ...(await start(settings)), index };
  });
  manager.applyTunnel.mockImplementation(async (settings) => {
    update(settings);
    syncPending = false;
    return apply(settings);
  });
  manager.checkStart.mockImplementation(async (settings) => {
    prepared = settings;
    return 'cold';
  });
  const blocked = new Error('port occupied');
  manager.prepareReplacement.mockImplementation(
    async (settings, _, replacement) => {
      const restored = armed && phase === 'postDown';
      if (armed) {
        hookRuns++;
        armed = false;
        occupied = true;
        if (restored) {
          index++;
        } else {
          ready = false;
        }
      }
      if (occupied) {
        throw Object.assign(blocked, {
          outcome: outcome({
            generation: restored ? 'restored' : 'retained',
            ready,
            syncPending,
            next: syncPending ? 'sync' : 'routes',
          }),
        });
      }
      prepared = { ...settings, clients: replacement ?? settings.clients };
      return 'warm';
    }
  );

  await lifecycle.start();
  await lifecycle.commit((tx) => tx.hooks.update({ [phase]: '' }), 'live');
  return {
    original: identity(),
    key: peer.publicKey,
    ipv6: peer.ipv6Address,
    async step(action) {
      let rejected = false;
      switch (action) {
        case 'save':
        case 'restage': {
          const { ipv6Cidr } = network;
          const port = action === 'save' ? 51901 : 51902;
          const ipv4Cidr = action === 'save' ? '10.91.0.0/24' : '10.92.0.0/24';
          await lifecycle.commitInterface({ ...settings, port });
          await lifecycle.stageCidrs({ ipv4Cidr, ipv6Cidr });
          break;
        }
        case 'failSync': {
          syncPending = true;
          const fault = Object.assign(new Error('live update failed'), {
            outcome: outcome({
              operation: 'apply',
              ready,
              syncPending,
              restartRequired: (await store.interfaces.get()).port !== port,
              next: 'sync',
            }),
          });
          manager.applyTunnel.mockRejectedValueOnce(fault);
          await lifecycle
            .commitClient(admin, (tx) =>
              tx.clients.update(1, { name: 'Updated' })
            )
            .catch((error) => {
              if (error !== fault) {
                throw error;
              }
              rejected = true;
            });
          break;
        }
        case 'interrupt':
          exited.resolve(new Error('manager exited'));
          await exited.promise;
          exited = Promise.withResolvers<Error | undefined>();
          manager.exited = exited.promise;
          await lifecycle.maintain();
          break;
        case 'restart':
          await lifecycle.restart().catch((error) => {
            if (error !== blocked) {
              throw error;
            }
            rejected = true;
          });
          break;
        case 'enable':
        case 'disable':
          await clients.apply(admin, 1, action);
          break;
        case 'release':
          occupied = false;
          break;
        case 'maintain':
          await lifecycle.maintain();
          break;
      }
      const status = lifecycle.interfaceStatus(await store.interfaces.get());
      const saved = await observer.execute(
        'SELECT ipv4_address FROM clients_table WHERE id=1'
      );
      return {
        address: String(saved.rows[0]?.ipv4_address),
        peers,
        port,
        generation: identity(),
        ready: await lifecycle.tunnelReady(),
        restartRequired: status.restartRequired,
        syncPending: !!status.syncReason,
        hookRuns,
        rejected,
      };
    },
  };
}

test('reports the first inconsistent observation with a minimal replay', async () => {
  const actions = [
    'save',
    'maintain',
    'restart',
    'restart',
    'disable',
    'release',
    'restart',
  ] as const;
  const run = (corrupt: boolean) =>
    checkSequence(42, actions, async () => {
      const driver: Driver = await adapter('preDown');
      return {
        ...driver,
        async step(action) {
          const observation = await driver.step(action);
          if (corrupt && action === 'disable' && !observation.ready) {
            observation.address = '10.91.0.2';
            observation.ready = true;
          }
          return observation;
        },
      };
    });
  await run(false);
  await expect(run(true)).rejects.toThrow(
    /seed=42.*address.*expected=.*10\.8\.0\.42.*actual=.*10\.91\.0\.2.*replay=save,restart,disable$/
  );
});

// Allow for fresh SQLite fixtures while shrinking a failing seed.
test.each(seeds)(
  'lifecycle sequence seed=%i',
  { timeout: 30_000 },
  async (seed) => {
    await checkSequence(seed, sequence(seed, 'long'), () =>
      adapter(hookPhase(seed))
    );
  }
);
