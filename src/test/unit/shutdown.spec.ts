import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { expect, onTestFinished, test, vi } from 'vitest';

import { profileAddresses } from '../helpers/lifecycleModel';
import { restartAndVerify, simulatedHost } from '../helpers/simulatedHost';
import { testKey } from '../helpers/wireguardKeys';

import * as lifecycle from '#server/features/vpn/lifecycle';
import { download } from '#server/features/vpn/provisioning';
import { roles } from '#shared/utils/permissions';

test('a blocked restart reports its committed edit, cancels the queued save and holds PreDown for inspection', async () => {
  const { dir, driver, store, observe } = await simulatedHost('exec sleep 30', {
    postDown: 'echo finished >> "$WG_TEST_HOST/post"',
  });
  await driver.step('save');
  const committed = expect(
    lifecycle.commit((tx) => tx.clients.update(1, { name: 'Saved' }), 'restart')
  ).rejects.toMatchObject({ status: 503, data: { committed: true } });
  await vi.waitFor(async () => {
    expect(await readFile(join(dir, 'runs'), 'utf8')).toBe('ran\n');
  });
  const queued = expect(
    lifecycle.commit((tx) => tx.clients.update(1, { name: 'Queued' }), 'peer')
  ).rejects.toThrow('shutting down');
  const started = Date.now();
  // The pending PostDown can now finish, but Close must report the
  // interrupted PreDown instead of acknowledging the inspection hold.
  await Promise.all([
    committed,
    queued,
    expect(lifecycle.stop()).rejects.toThrow('Tunnel manager exited (1)'),
  ]);
  expect(Date.now() - started).toBeLessThan(10_000);
  expect((await store.clients.get(1))?.name).toBe('Saved');
  await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
    code: 'ENOENT',
  });
  const journal = join(dir, '.wg-easy/go-hooks-wg0');
  const held = await readFile(journal, 'utf8');
  expect(JSON.parse(held)).toMatchObject({
    phase: 'held',
    failed: expect.stringContaining('PreDown'),
  });
  await expect(
    readFile(join(dir, '.wg-easy/failed-post-up'))
  ).rejects.toMatchObject({
    code: 'ENOENT',
  });
  const errors = vi.spyOn(console, 'error').mockImplementation(() => {});
  try {
    await lifecycle.start();
  } finally {
    errors.mockRestore();
  }
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartReason: expect.stringContaining('PreDown'),
    }
  );
  expect(await observe()).toMatchObject({
    ready: false,
    address: '10.8.0.42',
    profile: [`Address = 10.8.0.42/32, ${driver.ipv6}/128`],
    hookRuns: 1,
  });
  expect(await readFile(journal, 'utf8')).toBe(held);
  await restartAndVerify(driver);
  expect(await readFile(join(dir, 'post'), 'utf8')).toBe('finished\n');
}, 15_000);

test.each(['peer', 'revoke'] as const)(
  'shutdown while waiting for SQLite cancels a %s edit before the callback',
  async (mode) => {
    const { store, observe } = await simulatedHost();
    const transaction = store.transaction;
    let stopped: Promise<void> | undefined;
    store.transaction = (run) =>
      transaction((tx) => {
        store.transaction = transaction;
        if (mode === 'peer') {
          const get = tx.users.get.bind(tx.users);
          tx.users.get = async (id) => {
            const user = await get(id);
            stopped = lifecycle.stop();
            return user;
          };
        } else {
          stopped = lifecycle.stop();
        }
        return run(tx);
      });
    const change = vi.fn(async () => ({ result: true, peers: [] }));
    await expect(
      lifecycle.commitClientAccess({ id: 1, role: roles.ADMIN }, change, mode)
    ).rejects.toThrow('shutting down');
    await stopped;
    expect(change).not.toHaveBeenCalled();
    expect(await observe()).toMatchObject({ ready: false, hookRuns: 1 });
  }
);

test('shutdown interrupts a multi-client publication before the next write', async () => {
  const { dir, driver, store, observe, live } = await simulatedHost();
  const db = createClient({ url: 'file:' + join(dir, 'wg-easy.db') });
  onTestFinished(() => db.close());
  const ipv6 = 'fdcc:ad94:bacf:61a4::cafe:3';
  await store.clients.insert({
    ...(await store.clients.get(1))!,
    id: 2,
    publicKey: testKey(32),
    ipv4Address: '10.8.0.43',
    ipv6Address: ipv6,
  });
  await driver.step('save');
  const check = async (ready: boolean, first: string, second: string) => {
    const saved = await db.execute(
      'SELECT ipv4_address FROM clients_table ORDER BY id'
    );
    expect(saved.rows.map((r) => r.ipv4_address)).toEqual([first, second]);
    expect(await observe()).toMatchObject({
      ready,
      profile: [`Address = ${first}/32, ${driver.ipv6}/128`],
      publications: ready ? 1 : 0,
      hookRuns: 1,
    });
    const profile = await download({ id: 1, role: roles.ADMIN }, 2);
    expect(profileAddresses(profile.contents)).toEqual([
      `Address = ${second}/32, ${ipv6}/128`,
    ]);
  };
  // Interrupt the real transaction after SQLite accepts the first row.
  const transaction = store.transaction;
  const written: number[] = [];
  let stopped: Promise<void> | undefined;
  store.transaction = (run) =>
    transaction((tx) => {
      const update = tx.clients.update.bind(tx.clients);
      tx.clients.update = async (id, fields) => {
        const result = await update(id, fields);
        written.push(id);
        stopped ??= lifecycle.stop();
        return result;
      };
      return run(tx);
    });
  await expect(lifecycle.restart()).rejects.toThrow('shutting down');
  await stopped;
  store.transaction = transaction;
  await check(false, '10.8.0.42', '10.8.0.43');
  await lifecycle.start();
  await check(true, '10.91.0.2', '10.91.0.3');
  expect((await live()).peers.sort()).toEqual(
    [
      `${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`,
      `${testKey(32)} 10.91.0.3/32 ${ipv6}/128`,
    ].sort()
  );
  expect(written).toEqual([1]);
});

test('shutdown rolls expiry back before deleting other expired entries', async () => {
  const { dir, driver, store, observe, live } = await simulatedHost();
  const db = createClient({ url: 'file:' + join(dir, 'wg-easy.db') });
  onTestFinished(() => db.close());
  await store.clients.update(1, { expiresAt: '2000-01-01' });
  await store.oneTimeLinks.save(1, 'expired', '2000-01-01');
  await db.execute(`CREATE TRIGGER reject_cleanup BEFORE DELETE ON one_time_links_table
    BEGIN SELECT RAISE(ABORT,'continued expiry after shutdown'); END`);
  const transaction = store.transaction;
  let stopped: Promise<void> | undefined;
  store.transaction = (run) =>
    transaction((tx) => {
      const setEnabled = tx.clients.setEnabled.bind(tx.clients);
      tx.clients.setEnabled = async (...args) => {
        const result = await setEnabled(...args);
        stopped = lifecycle.stop();
        return result;
      };
      return run(tx);
    });
  await expect(lifecycle.maintain()).rejects.toThrow('shutting down');
  await stopped;
  store.transaction = transaction;
  const expiry = async () => {
    const result =
      await db.execute(`SELECT enabled, (SELECT count(*) FROM one_time_links_table) AS links
      FROM clients_table WHERE id=1`);
    return result.rows[0];
  };
  expect(await expiry()).toMatchObject({ enabled: 1, links: 1 });
  await db.execute('DROP TRIGGER reject_cleanup');
  await lifecycle.start();
  expect((await live()).peers).toEqual([]);
  await lifecycle.maintain();
  expect(await expiry()).toMatchObject({ enabled: 0, links: 0 });
  expect(await observe()).toMatchObject({
    address: '10.8.0.42',
    profile: [`Address = 10.8.0.42/32, ${driver.ipv6}/128`],
    ready: true,
    hookRuns: 1,
  });
});
