import { readFile, stat } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test, vi } from 'vitest';

import { admissionFault } from '../helpers/admissionFaults';
import {
  checkSequence,
  scenarios,
  sequence,
  type ModelDriver,
  type Scenario,
} from '../helpers/lifecycleModel';
import { simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

async function adapter(
  phase: Scenario['phase'],
  resource: Scenario['resource'] = 'listener',
  seed = 12
): Promise<ModelDriver> {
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
  const model = { ...driver, conflict: phase, resource };
  if (gateway) {
    await control('default-table', phase === 'early' ? '600' : '');
  } else if (phase === 'early') {
    await control('occupied', '51901');
  }
  const read = (file: string) => readFile(join(dir, file), 'utf8');
  return {
    ...model,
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
        const driver = await adapter('preDown');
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

test.each(['beforeWrite', 'lostAck'] as const)(
  'requires an enabled peer for %s after a hook withdrawal',
  (fault) => {
    const scenario = {
      phase: 'preDown',
      resource: 'export',
      seed: 13,
    } as const;
    const prefix = 'save,restart,release,restart,';
    const tail = fault + ',maintain';
    try {
      vi.stubEnv('WG_LIFECYCLE_REPLAY', prefix + tail);
      expect(() => sequence(scenario, 'long')).toThrow(
        'Invalid WG_LIFECYCLE_REPLAY'
      );
      expect(sequence({ ...scenario, seed: 12 }, 'long')).toContain(fault);
      vi.stubEnv('WG_LIFECYCLE_REPLAY', prefix + 'enable,' + tail);
      expect(sequence(scenario, 'long')).toContain(fault);
    } finally {
      vi.unstubAllEnvs();
    }
  }
);

test('does not rearm the early export fault after repair', async () => {
  await checkSequence(
    12,
    ['save', 'restart', 'release', 'restart', 'save', 'restart'],
    () => admissionFault({ resource: 'export', phase: 'early', seed: 12 })
  );
});

test('reports an unreadable device separately from absence without leaking the error', async () => {
  const actions = ['save', 'maintain', 'restart', 'release'] as const;
  const setup = () =>
    admissionFault({
      resource: 'export',
      phase: 'postDown',
      seed: 12,
    });
  await checkSequence(12, actions, setup);
  let injections = 0;
  const run = checkSequence(12, actions, async () => {
    const driver = await setup();
    return {
      ...driver,
      async step(action) {
        const observation = await driver.step(action);
        if (action === 'restart' && observation.generation === null) {
          injections++;
          throw new Error('PrivateKey = do-not-log');
        }
        return observation;
      },
    };
  });
  await expect(run).rejects.toThrow(
    /seed=12 guarantee=observe restart phase=postDown resource=export .*actual=unknown replay=save,maintain,restart$/
  );
  expect(injections).toBe(1);
  await expect(run).rejects.not.toThrow('do-not-log');
});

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
              observation.generation!.protocol = 'amneziawg';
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
      const driver = await adapter('preDown', 'gateway', 13);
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

test(
  'reduces a stale gateway grant to rotation and restaging around the conflict',
  { timeout: 30_000 },
  async () => {
    const run = checkSequence(
      12,
      [
        'save',
        'rotate',
        'restart',
        'maintain',
        'restage',
        'restart',
        'release',
        'restart',
        'maintain',
      ],
      async () => {
        const driver = await adapter('postDown', 'gateway');
        return {
          ...driver,
          async step(action) {
            const observed = await driver.step(action);
            if (observed.port === 51902) {
              observed.peers = observed.peers.map((peer) =>
                peer.replace(/^\S+/, driver.key)
              );
            }
            return observed;
          },
        };
      }
    );
    await expect(run).rejects.toThrow(
      /seed=12 guarantee=peers phase=postDown resource=gateway .*replay=save,rotate,restage,restart,release,restart$/
    );
  }
);

test.each([
  {
    guarantee: 'defaultTable',
    failure:
      /expected=600 actual=null replay=save,restart,release,restart,expire$/,
  },
  {
    guarantee: 'savedKey',
    failure:
      /expected=redacted actual=redacted replay=save,restart,release,restart,expire,rotate$/,
  },
] as const)(
  'checks $guarantee while the expired gateway has no live peer',
  { timeout: 30_000 },
  async ({ guarantee, failure }) => {
    const run = checkSequence(
      12,
      ['save', 'restart', 'release', 'restart', 'expire', 'rotate'],
      async () => {
        const driver = await adapter('postDown', 'gateway');
        return {
          ...driver,
          async step(action) {
            const observed = await driver.step(action);
            if (action === 'expire' && guarantee === 'defaultTable') {
              observed.defaultTable = null;
            }
            if (action === 'rotate' && guarantee === 'savedKey') {
              observed.savedKey = driver.key;
            }
            return observed;
          },
        };
      },
      0
    );
    await expect(run).rejects.toThrow('guarantee=' + guarantee);
    await expect(run).rejects.toThrow(failure);
  }
);

test(
  'preserves independent live work through the rejected gateway restart',
  { timeout: 30_000 },
  async () => {
    const run = checkSequence(
      12,
      ['save', 'rotate', 'failSync', 'restart', 'maintain'],
      async () => {
        const driver = await adapter('preDown', 'gateway');
        return {
          ...driver,
          async step(action) {
            const observed = await driver.step(action);
            return action === 'restart'
              ? { ...observed, syncPending: false }
              : observed;
          },
        };
      }
    );
    await expect(run).rejects.toThrow(
      /guarantee=syncPending .*expected=true actual=false replay=save,failSync,restart$/
    );
  }
);

test('a reduced listener replay still checks the initial endpoint', async () => {
  const run = (actions: Parameters<typeof checkSequence>[1]) =>
    checkSequence(12, actions, async () => {
      const driver = await adapter('preDown');
      return {
        ...driver,
        async step(action) {
          return {
            ...(await driver.step(action)),
            endpoint: '198.51.100.1:51820',
          };
        },
      };
    });
  const error = /guarantee=endpoint .*replay=save$/;
  await expect(
    run(['save', 'restart', 'release', 'restart', 'beforeWrite', 'maintain'])
  ).rejects.toThrow(error);
  await expect(run(['save'])).rejects.toThrow(error);
});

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
        ? adapter(scenario.phase, scenario.resource, scenario.seed)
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

test(
  'reducing a failure preserves the direction of the readiness mismatch',
  { timeout: 30_000 },
  async () => {
    const run = checkSequence(
      12,
      ['save', 'rotate', 'maintain', 'restart', 'release', 'restart'],
      async () => {
        const driver = await adapter('preDown');
        let rotated = false;
        return {
          ...driver,
          async step(action) {
            const result = await driver.step(action);
            if (action === 'rotate') {
              rotated = true;
            }
            if (action === 'restart' && (!rotated || !result.rejected)) {
              result.ready = !result.ready;
            }
            return result;
          },
        };
      }
    );
    await expect(run).rejects.toThrow(
      /guarantee=ready .*expected=true actual=false replay=save,rotate,restart,release,restart$/
    );
  }
);

test(
  'reducing a socket assertion cannot substitute a shorter link assertion',
  { timeout: 30_000 },
  async () => {
    const run = checkSequence(
      13,
      ['save', 'rotate', 'maintain', 'restart'],
      async () => {
        const driver = await adapter('preDown', 'gateway', 13);
        let rotated = false;
        return {
          ...driver,
          async step(action) {
            const observation = await driver.step(action);
            if (action === 'rotate') {
              rotated = true;
            }
            if (action === 'restart') {
              if (rotated) {
                expect(false, 'socket PrivateKey = do-not-log').toBe(true);
              } else {
                expect(false, 'link').toBe(true);
              }
            }
            return observation;
          },
        };
      }
    );
    await expect(run).rejects.toThrow(
      /seed=13 guarantee=assert .*actual=failed replay=save,rotate,restart$/
    );
    await expect(run).rejects.not.toThrow('do-not-log');
  }
);
