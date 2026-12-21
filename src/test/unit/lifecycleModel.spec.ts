import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import { admissionFault } from '../helpers/admissionFaults';
import { checkSequence, scenarios, sequence } from '../helpers/lifecycleModel';
import { simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

test('does not rearm the early export fault after repair', async () => {
  await checkSequence(
    12,
    ['save', 'restart', 'release', 'restart', 'save', 'restart'],
    () => admissionFault({ resource: 'export', phase: 'early', seed: 12 })
  );
});

test('distinguishes a rejected endpoint write from the successful retry', async () => {
  const { driver } = await simulatedHost();
  await driver.step('save');
  await driver.step('restart');
  expect((await driver.step('beforeWrite')).endpoint).toBeUndefined();
  expect((await driver.step('maintain')).endpoint).toBe('198.51.100.1:51820');
});

// Allow for fresh SQLite fixtures while shrinking a failing seed.
test.each(scenarios('long'))(
  'lifecycle sequence seed=$seed $resource $phase',
  { timeout: 180_000 },
  async (scenario) => {
    await checkSequence(scenario.seed, sequence(scenario, 'long'), () =>
      admissionFault(scenario)
    );
  }
);

test('holds uncertain PreDown after a crash between effect and checkpoint', async () => {
  const { driver, observe, dir } = await simulatedHost();
  await driver.step('armCheckpoint');
  const armed = await driver.step('restart');
  await driver.step('save');
  const failed = await driver.step('checkpoint');
  expect(failed).toMatchObject({
    generation: armed.generation,
    address: '10.8.0.42',
    profile: armed.profile,
    publications: 0,
    ready: false,
    hookRuns: 2,
    rejected: true,
  });
  await expect(driver.step('interrupt')).rejects.toMatchObject({
    outcome: { inspectionHold: true, generation: 'absent' },
  });
  await lifecycle.maintain();
  await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
    code: 'ENOENT',
  });
  expect(await observe()).toMatchObject({
    address: '10.8.0.42',
    profile: armed.profile,
    publications: 0,
    ready: false,
    restartRequired: true,
    hookRuns: 2,
  });
  const corrected = await driver.step('restart');
  expect(corrected.generation.linkGroup).not.toBe(armed.generation.linkGroup);
  expect(corrected).toMatchObject({
    address: '10.91.0.2',
    ready: true,
    publications: 1,
    hookRuns: 2,
    peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
  });
});

test('a failed live grant write stops access and rebuilds the previous network on maintenance', async () => {
  const { driver, store, control, dir, observe, live } = await simulatedHost();
  const staged = await driver.step('save');
  await control('fault', 'before:peers');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { serverAllowedIps: ['192.0.2.9/32'] }),
      'peer'
    )
  ).rejects.toMatchObject({
    outcome: { generation: 'absent', ready: false, next: 'rebuild' },
  });
  await control('fault');
  await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
    code: 'ENOENT',
  });
  expect(await observe()).toMatchObject({
    address: '10.8.0.42',
    profile: staged.profile,
    publications: 0,
    ready: false,
    hookRuns: 1,
    syncPending: true,
  });
  await lifecycle.commit(
    (tx) => tx.clients.update(1, { enabled: false }),
    'peer'
  );
  expect((await store.clients.get(1))?.enabled).toBe(false);
  await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
    code: 'ENOENT',
  });
  await lifecycle.maintain();
  const rebuilt = await live();
  expect(rebuilt.generation.linkGroup).not.toBe(driver.original.linkGroup);
  expect(rebuilt).toMatchObject({ port: 51820, peers: [] });
  expect(await observe()).toMatchObject({
    address: '10.8.0.42',
    profile: staged.profile,
    publications: 0,
    ready: true,
    hookRuns: 1,
    restartRequired: true,
  });
  expect(await driver.step('restart')).toMatchObject({
    address: '10.91.0.2',
    port: 51901,
    publications: 1,
    ready: true,
    hookRuns: 1,
    peers: [],
  });
});
