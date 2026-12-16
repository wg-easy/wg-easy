import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import { admissionFault } from '../helpers/admissionFaults';
import {
  checkSequence,
  scenarios,
  sequence,
  type Driver,
  type Scenario,
} from '../helpers/lifecycleModel';
import { simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

async function adapter(
  phase: Scenario['phase'],
  resource: Scenario['resource'] = 'listener'
): Promise<Driver> {
  const gateway = resource === 'gateway';
  const occupy = gateway
    ? 'echo 600 > "$WG_TEST_HOST/default-table"'
    : 'echo 51901 > "$WG_TEST_HOST/occupied"';
  const { driver, control } = await simulatedHost(
    phase === 'preDown' ? occupy : '',
    {
      postDown: phase === 'postDown' ? occupy : '',
      rejectMessage: gateway ? 'conflicting route' : 'listen port',
      noDownHook: gateway && phase === 'early',
      gateway,
    }
  );
  if (phase === 'early') {
    if (gateway) {
      await control('default-table', '600');
    } else {
      await control('occupied', '51901');
    }
  }
  return { ...driver, conflict: phase, resource };
}

test(
  'reports the first inconsistent observation with a minimal replay',
  { timeout: 30_000 },
  async () => {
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
  }
);

test.each(['generation', 'profile', 'publications'])(
  'detects an incorrect %s after restoration',
  { timeout: 30_000 },
  async (guarantee) => {
    const run = checkSequence(13, ['save', 'disable', 'restart'], async () => {
      const driver = await adapter('postDown');
      return {
        ...driver,
        async step(action) {
          const observation = await driver.step(action);
          if (action === 'restart') {
            if (guarantee === 'generation') {
              observation.generation.protocol = 'amneziawg';
            } else if (guarantee === 'profile') {
              observation.profile = ['Address = 10.91.0.2/32'];
            } else {
              observation.publications = 1;
            }
          }
          return observation;
        },
      };
    });
    await expect(run).rejects.toThrow(
      new RegExp(
        `seed=13 guarantee=${guarantee} phase=postDown resource=listener expected=.*actual=.*replay=save,restart$`
      )
    );
  }
);

test(
  'keeps the gateway conflict and cold retry when reducing a failing replay',
  { timeout: 30_000 },
  async () => {
    const actions = [
      'save',
      'restart',
      'restart',
      'release',
      'interrupt',
    ] as const;
    const run = checkSequence(13, actions, async () => {
      const driver = await adapter('preDown', 'gateway');
      return {
        ...driver,
        async step(action) {
          const observation = await driver.step(action);
          if (action === 'interrupt') {
            observation.gateways = ['10.8.0.1/24'];
          }
          return observation;
        },
      };
    });
    await expect(run).rejects.toThrow(
      /seed=13 guarantee=gateways phase=preDown resource=gateway .*replay=save,restart,release,interrupt$/
    );
  }
);

test('distinguishes a rejected endpoint write from the successful retry', async () => {
  const { driver } = await simulatedHost();
  await driver.step('save');
  await driver.step('restart');
  expect((await driver.step('beforeWrite')).endpoint).toBeUndefined();
  expect((await driver.step('maintain')).endpoint).toBe('198.51.100.1:51820');
});

test.each([
  { resource: 'dns', guarantee: 'endpoint' },
  { resource: 'mtu', guarantee: 'mtu' },
  { resource: 'export', guarantee: 'enabled' },
] as const)(
  'detects a stale $guarantee value after the $resource fault in PostDown',
  { timeout: 30_000 },
  async ({ resource, guarantee }) => {
    const seed = 13;
    const run = checkSequence(seed, ['save', 'restart'], async () => {
      const driver = await admissionFault({
        seed,
        phase: 'postDown',
        resource,
      });
      return {
        ...driver,
        async step(action) {
          const observed = await driver.step(action);
          if (action === 'restart') {
            if (guarantee === 'endpoint') {
              observed.endpoint = '198.51.100.78:51821';
            } else if (guarantee === 'mtu') {
              observed.mtu = 1390;
            } else {
              observed.enabled = true;
            }
          }
          return observed;
        },
      };
    });
    await expect(run).rejects.toThrow(
      new RegExp(
        `guarantee=${guarantee} phase=postDown resource=${resource} .*replay=save,restart$`
      )
    );
  }
);

// Allow for fresh SQLite fixtures while shrinking a failing seed.
test.each(scenarios('long'))(
  'lifecycle sequence seed=$seed $resource $phase',
  { timeout: 180_000 },
  async (scenario) => {
    await checkSequence(scenario.seed, sequence(scenario, 'long'), () =>
      scenario.resource === 'gateway' || scenario.resource === 'listener'
        ? adapter(scenario.phase, scenario.resource)
        : admissionFault(scenario)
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
