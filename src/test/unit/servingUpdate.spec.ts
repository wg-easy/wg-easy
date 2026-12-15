import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import { simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

const endpoint = '198.51.100.1:51820';
const site = '192.0.2.9/32';
const capture = 'cp "$CONFIG_FILE" "$WG_TEST_HOST/served.conf"';

async function partialUpdate() {
  const host = await simulatedHost('', { postDown: capture });
  const { driver, control, store, observe, live, dir } = host;
  const before = await driver.step('save');
  await control('fault', 'after:peers');
  await expect(
    lifecycle.commit(
      (tx) =>
        tx.clients.update(1, {
          serverAllowedIps: [site],
          serverEndpoint: endpoint,
        }),
      'peer'
    )
  ).rejects.toMatchObject({
    message: expect.stringContaining('after:peers'),
    outcome: {
      operation: 'apply',
      generation: 'retained',
      ready: true,
      syncPending: true,
      restartRequired: true,
    },
  });
  await control('fault');
  const grants = [`${driver.key} 10.8.0.42/32 ${site} ${driver.ipv6}/128`];
  async function checkServing(syncPending: boolean, restartRequired = true) {
    expect(await live()).toEqual({
      generation: driver.original,
      port: 51820,
      peers: grants,
    });
    const link = JSON.parse(await readFile(join(dir, 'link.json'), 'utf8'));
    expect(link.Addresses).toEqual([
      '10.8.0.1/24',
      'fdcc:ad94:bacf:61a4::cafe:1/112',
    ]);
    expect(await observe()).toMatchObject({
      address: '10.8.0.42',
      publications: 0,
      profile: before.profile,
      ready: true,
      hookRuns: 0,
      syncPending,
      restartRequired,
    });
  }
  await checkServing(true);
  const read = (file: string) => readFile(join(dir, file), 'utf8');
  return {
    ...host,
    checkServing,
    read,
    status: async () => lifecycle.interfaceStatus(await store.interfaces.get()),
  };
}

test('PostDown sees the verified live edit and its armed cleanup settings after a lost peer acknowledgement', async () => {
  const { driver, read, store } = await partialUpdate();
  const network = await store.interfaces.get();
  await lifecycle.stop();
  const served = (await read('served.conf')).split('\n');
  expect(served.includes('PrivateKey = ' + network.privateKey)).toBe(true);
  for (const line of [
    'ListenPort = 51820',
    'Table = auto',
    'PostDown = echo ran >> "$WG_TEST_HOST/runs" && ' + capture,
    'PublicKey = ' + driver.key,
    'Endpoint = ' + endpoint,
    `AllowedIPs = 10.8.0.42/32, ${driver.ipv6}/128, ${site}`,
  ]) {
    expect(served.includes(line), line).toBe(true);
  }
  const saved = await read('wg0.conf');
  expect(saved.includes('ListenPort = 51901\n')).toBe(true);
  expect(saved.includes(capture)).toBe(false);
});

test('keeps the previous shutdown snapshot when the serving routes cannot be verified', async () => {
  const { control, read } = await partialUpdate();
  const nextEndpoint = '198.51.100.2:51820';
  await control('fault', 'read-routes');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { serverEndpoint: nextEndpoint }),
      'peer'
    )
  ).rejects.toThrow('read-routes');
  await control('fault');
  await lifecycle.stop();
  expect((await read('served.conf')).includes('Endpoint = ' + endpoint)).toBe(
    true
  );
  expect((await read('wg0.conf')).includes('Endpoint = ' + nextEndpoint)).toBe(
    true
  );
});

test('retries a failed live save after a rejected restart without activating the staged allocation', async () => {
  const { control, status, checkServing, driver } = await partialUpdate();
  await control('occupied', '51901');
  expect((await driver.step('restart')).rejected).toBe(true);
  await checkServing(true);
  const rejected = await status();
  expect(rejected.syncReason).toContain('after:peers');
  expect(rejected.restartReason).toContain('listen port');
  await lifecycle.maintain();
  await checkServing(false);
  expect((await status()).restartReason).toBe(rejected.restartReason);
  await driver.step('release');
  const next = await driver.step('restart');
  expect(next.generation.linkGroup).not.toBe(driver.original.linkGroup);
  expect(next).toMatchObject({
    port: 51901,
    address: '10.91.0.2',
    publications: 1,
    peers: [`${driver.key} 10.91.0.2/32 ${site} ${driver.ipv6}/128`],
    profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
    ready: true,
    restartRequired: false,
    syncPending: false,
    hookRuns: 1,
  });
});

test('withdrawing a rejected proposal clears only its notice even when the live retry fails', async () => {
  const { control, status, checkServing, driver, store } =
    await partialUpdate();
  await control('occupied', '51901');
  expect((await driver.step('restart')).rejected).toBe(true);
  expect((await status()).restartReason).toContain('listen port');
  await control('fault', 'read-routes');
  const save = (port: number, ipv4Cidr: string) =>
    lifecycle.commit((tx) => tx.interfaces.update({ port, ipv4Cidr }), 'live');
  const serving = lifecycle.runningSettings(await store.interfaces.get());
  await expect(save(51820, serving.ipv4Cidr)).rejects.toThrow('read-routes');
  await checkServing(true, false);
  expect((await status()).restartReason).toBeUndefined();
  // Re-staging the same fields is a new proposal, with no restart rejection yet.
  await expect(save(51901, '10.91.0.0/24')).rejects.toThrow('read-routes');
  expect((await status()).restartReason).toBeUndefined();
  await checkServing(true);
  await control('fault');
  await lifecycle.maintain();
  await checkServing(false);
});

test('editing the staged subnet in SQLite forgets that proposal’s restart reason without running a live retry', async () => {
  const { control, status, checkServing, driver, store } =
    await partialUpdate();
  await control('occupied', '51901');
  expect((await driver.step('restart')).rejected).toBe(true);
  const { ipv4Cidr, ipv6Cidr } = await store.interfaces.get();
  await lifecycle.stageCidrs({ ipv4Cidr: '10.92.0.0/24', ipv6Cidr });
  await lifecycle.stageCidrs({ ipv4Cidr, ipv6Cidr });
  expect((await status()).restartReason).toBeUndefined();
  await checkServing(true);
});

test('a staged gateway leaves site grants live and its withdrawal preserves a failed site retry', async () => {
  const { control, live, observe, driver, store } = await simulatedHost();
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  const save = (routingTable: string, serverAllowedIps: string[]) =>
    lifecycle.commit(async (tx) => {
      await tx.interfaces.update({ routingTable });
      await tx.clients.update(1, { serverAllowedIps });
    }, 'live');
  const original = await observe();
  await save('123', [site, '0.0.0.0/0', '::/0']);
  await lifecycle.maintain();
  const serving = {
    generation: driver.original,
    port: 51820,
    peers: [`${driver.key} 10.8.0.42/32 ${site} ${driver.ipv6}/128`],
  };
  expect(await live()).toEqual(serving);
  expect(await observe()).toEqual({ ...original, restartRequired: true });
  expect((await status()).restartReason).toContain('default routes');
  await control('fault', 'read-routes');
  await expect(save('auto', [site])).rejects.toThrow('read-routes');
  expect(await status()).toMatchObject({
    restartRequired: false,
    restartReason: undefined,
    syncReason: expect.stringContaining('read-routes'),
  });
  await control('fault');
  await lifecycle.maintain();
  expect(await live()).toEqual(serving);
  expect(await observe()).toEqual(original);
});
