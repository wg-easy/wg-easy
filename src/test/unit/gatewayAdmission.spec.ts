import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import {
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';
import { testKey, testKeyPair } from '../helpers/wireguardKeys';

import * as lifecycle from '#server/features/vpn/lifecycle';

const hostRoute = JSON.stringify({ prefix: '10.91.0.77/32', mtu: 1500 });
test.each([
  {
    conflict: 'listener',
    reason: 'listen port',
    occupied: '51901',
    uplink: hostRoute,
  },
  {
    conflict: 'numeric default',
    reason: 'table 600',
    defaultTable: '600',
    uplink: hostRoute,
  },
  { conflict: 'pool', reason: 'address pool 10.91.0.0/24' },
  {
    conflict: 'automatic gateway',
    reason: 'No firewall mark',
    routingTable: 'auto',
    uplink: hostRoute,
  },
])(
  'a $conflict conflict refreshes access and defers the live save',
  async ({ reason, occupied, defaultTable, uplink, routingTable = '600' }) => {
    const { driver, dir, control, store } = await simulatedHost('', {
      protocol: 'amneziawg',
      gateway: true,
      filtering: true,
      serverEndpoint: '198.51.100.1:51820',
      // A down hook may release a numeric default. Without one it is checked immediately.
      noDownHook: !!defaultTable,
      rejectMessage: reason,
    });
    const read = (file: string) => readFile(join(dir, file), 'utf8');
    const transport = async () => {
      const { Device } = JSON.parse(await read('link.json'));
      return {
        key: Buffer.from(Device.PublicKey).toString('base64'),
        s1: Device.S1,
      };
    };
    await store.clients.insert({
      ...(await store.clients.get(1))!,
      id: 2,
      name: 'B',
      publicKey: testKey(79),
      ipv4Address: '10.8.0.3',
      ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:3',
    });
    const staged = await driver.step('save');
    expect(staged.peers).toHaveLength(2);
    const original = await transport();
    const server = testKeyPair(93);
    const endpoint = '10.91.0.77:51821';
    await store.interfaces.update({
      ...server,
      routingTable,
      mtu: 1360,
      s1: 32,
    });
    await store.clients.update(2, { enabled: false });
    await store.clients.update(1, {
      serverEndpoint: endpoint,
      serverAllowedIps: ['0.0.0.0/0', '192.0.2.0/24'],
    });
    if (occupied) {
      await control('occupied', occupied);
    }
    if (defaultTable) {
      await control('default-table', defaultTable);
    }
    if (uplink) {
      await control('uplink', uplink);
    }
    const serving = {
      ...staged,
      peers: [`${driver.key} 10.8.0.42/32 192.0.2.0/24 ${driver.ipv6}/128`],
    };
    for (let attempt = 0; attempt < 2; attempt++) {
      expect(await driver.step('restart')).toEqual({
        ...serving,
        rejected: true,
        syncPending: true,
      });
      expect(await transport()).toEqual(original);
      const rules = await read('iptables');
      expect(rules).toContain('-s 192.0.2.0/24 -d 10.8.0.0/24');
      expect(rules).not.toContain('10.8.0.3/32');
    }
    await control('attempts');
    for (let pass = 0; pass < 2; pass++) {
      expect(await driver.step('maintain')).toEqual({
        ...serving,
        mtu: 1360,
        endpoint,
      });
      expect(await transport()).toEqual({ key: server.publicKey, s1: 32 });
      expect(
        lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
      ).toContain(reason);
    }
    expect((await read('attempts')).match(/^peers .+$/gm)).toEqual([
      'peers wg0',
    ]);
  }
);

async function stagedGateway() {
  const { driver, dir, control, store, observe } = await simulatedHost('', {
    gateway: true,
  });
  const original = await driver.step('save');
  const read = (file: string) => readFile(join(dir, file), 'utf8');
  const reject = async (reason: string) => {
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringContaining(reason),
      outcome: { generation: 'absent', ready: false },
    });
    expect(await observe()).toMatchObject(
      unpublishedAfterDown(original.profile)
    );
    await expect(read('link.json')).rejects.toMatchObject({ code: 'ENOENT' });
  };
  const retry = async () => {
    const started = await restartAndVerify(driver, [
      `${driver.key} 0.0.0.0/0 10.91.0.2/32 ${driver.ipv6}/128`,
    ]);
    expect(started.generation.index).not.toBe(driver.original.index);
    expect(JSON.parse(await read('link.json')).Defaults).toEqual({
      '0.0.0.0/0': 600,
    });
  };
  return { control, read, reject, retry, store };
}

test('PostUp replacing the default preserves the operator route and prevents publication', async () => {
  const { control, read, reject, retry, store } = await stagedGateway();
  await store.hooks.update({
    postUp:
      'if test -s "$WG_TEST_HOST/take"; then echo 600 > "$WG_TEST_HOST/default-table"; fi',
  });
  await control('take', 'yes');
  for (let attempt = 0; attempt < 2; attempt++) {
    await reject('conflicting route');
    expect(await read('default-table')).toBe('600\n');
  }
  await control('take');
  await control('default-table');
  await retry();
});

test.each(['before', 'after'])(
  'cleans up an interrupted gateway %s installing the default and publishes only on retry',
  async (when) => {
    const { control, read, reject, retry } = await stagedGateway();
    const fault = when + ':default-route';
    await control('fault', fault);
    await reject(fault);
    const effects = await read('effects');
    expect(effects).toContain('bind raise 51901');
    expect(effects.includes('default-route 0.0.0.0/0 600')).toBe(
      when === 'after'
    );
    await control('fault');
    await retry();
  }
);
