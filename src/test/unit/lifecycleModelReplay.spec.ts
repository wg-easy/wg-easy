import { expect, test, vi } from 'vitest';

import { admissionFault } from '../helpers/admissionFaults';
import {
  checkSequence,
  sequence,
  type Action,
  type ModelDriver,
  type Scenario,
} from '../helpers/lifecycleModel';

// Each reduction starts a fresh driver. Corrupt only its observations and
// keep the diagnostic tied to the same violation as the original history.
function checkReplay(
  scenario: Scenario,
  actions: readonly Action[],
  corrupt: (
    observation: Awaited<ReturnType<ModelDriver['step']>>,
    context: { action: Action; key: string; rotated: boolean }
  ) => void,
  budget?: number
) {
  return checkSequence(
    scenario.seed,
    actions,
    async () => {
      const driver = await admissionFault(scenario);
      let rotated = false;
      return {
        ...driver,
        async step(action) {
          const observation = await driver.step(action);
          rotated ||= action === 'rotate';
          corrupt(observation, { action, key: driver.key, rotated });
          return observation;
        },
      };
    },
    budget
  );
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
    const scenario = {
      phase: 'preDown',
      resource: 'listener',
      seed: 42,
    } as const;
    await checkSequence(scenario.seed, actions, () => admissionFault(scenario));
    const run = checkReplay(scenario, actions, (observation, { action }) => {
      if (action === 'disable' && !observation.ready) {
        observation.address = '10.91.0.2';
        observation.ready = true;
      }
    });
    await expect(run).rejects.toThrow(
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

test('reports an unreadable device separately from absence without leaking the error', async () => {
  const actions = ['save', 'maintain', 'restart', 'release'] as const;
  const scenario = { phase: 'postDown', resource: 'export', seed: 12 } as const;
  await checkSequence(scenario.seed, actions, () => admissionFault(scenario));
  let injections = 0;
  const run = checkReplay(scenario, actions, (observation, { action }) => {
    if (action === 'restart' && observation.generation === null) {
      injections++;
      throw new Error('PrivateKey = do-not-log');
    }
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
    const run = checkReplay(
      { phase: 'postDown', resource: 'listener', seed: 13 },
      ['save', 'disable', 'restart'],
      (observation, { action }) => {
        if (action !== 'restart') {
          return;
        }
        if (guarantee === 'generation') {
          observation.generation!.protocol = 'amneziawg';
        } else if (guarantee === 'profile') {
          observation.profile = ['Address = 10.91.0.2/32'];
        } else {
          observation.publications = 1;
        }
      }
    );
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
    const run = checkReplay(
      { phase: 'preDown', resource: 'gateway', seed: 13 },
      ['save', 'restart', 'restart', 'release', 'interrupt'],
      (observation, { action }) => {
        if (action === 'interrupt') {
          observation.gateways = ['10.8.0.1/24'];
        }
      }
    );
    await expect(run).rejects.toThrow(
      /seed=13 guarantee=gateways phase=preDown resource=gateway .*replay=save,restart,release,interrupt$/
    );
  }
);

test(
  'reduces a stale gateway grant to rotation and restaging around the conflict',
  { timeout: 30_000 },
  async () => {
    const run = checkReplay(
      { phase: 'postDown', resource: 'gateway', seed: 12 },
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
      (observed, { key }) => {
        if (observed.port === 51902) {
          observed.peers = observed.peers.map((peer) =>
            peer.replace(/^\S+/, key)
          );
        }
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
    const run = checkReplay(
      { phase: 'postDown', resource: 'gateway', seed: 12 },
      ['save', 'restart', 'release', 'restart', 'expire', 'rotate'],
      (observed, { action, key }) => {
        if (action === 'expire' && guarantee === 'defaultTable') {
          observed.defaultTable = null;
        }
        if (action === 'rotate' && guarantee === 'savedKey') {
          observed.savedKey = key;
        }
      },
      0
    );
    await expect(run).rejects.toThrow('guarantee=' + guarantee);
    await expect(run).rejects.toThrow(failure);
  }
);

test(
  'detects a missed sync after a gateway rejection even without a prior live failure',
  { timeout: 30_000 },
  async () => {
    const run = checkReplay(
      { phase: 'preDown', resource: 'gateway', seed: 12 },
      ['save', 'rotate', 'failSync', 'restart', 'maintain'],
      (observed, { action }) => {
        if (action === 'restart') {
          observed.syncPending = false;
        }
      }
    );
    await expect(run).rejects.toThrow(
      /guarantee=syncPending .*expected=true actual=false replay=save,restart$/
    );
  }
);

test('a reduced listener replay still checks the initial endpoint', async () => {
  const run = (actions: readonly Action[]) =>
    checkReplay(
      { phase: 'preDown', resource: 'listener', seed: 12 },
      actions,
      (observed) => {
        observed.endpoint = '198.51.100.1:51820';
      }
    );
  const error = /guarantee=endpoint .*replay=save$/;
  await expect(
    run(['save', 'restart', 'release', 'restart', 'beforeWrite', 'maintain'])
  ).rejects.toThrow(error);
  await expect(run(['save'])).rejects.toThrow(error);
});

test.each([
  { resource: 'dns', guarantee: 'endpoint' },
  { resource: 'mtu', guarantee: 'mtu' },
  { resource: 'export', guarantee: 'enabled' },
] as const)(
  'detects a stale $guarantee value after the $resource fault in PostDown',
  { timeout: 30_000 },
  async ({ resource, guarantee }) => {
    const run = checkReplay(
      { phase: 'postDown', resource, seed: 13 },
      ['save', 'restart'],
      (observed, { action }) => {
        if (action !== 'restart') {
          return;
        }
        if (guarantee === 'endpoint') {
          observed.endpoint = '198.51.100.78:51821';
        } else if (guarantee === 'mtu') {
          observed.mtu = 1390;
        } else {
          observed.enabled = true;
        }
      }
    );
    await expect(run).rejects.toThrow(
      new RegExp(
        `guarantee=${guarantee} phase=postDown resource=${resource} .*replay=save,restart$`
      )
    );
  }
);

test(
  'reducing a failure preserves the direction of the readiness mismatch',
  { timeout: 30_000 },
  async () => {
    const run = checkReplay(
      { phase: 'preDown', resource: 'listener', seed: 12 },
      ['save', 'rotate', 'maintain', 'restart', 'release', 'restart'],
      (result, { action, rotated }) => {
        if (action === 'restart' && (!rotated || !result.rejected)) {
          result.ready = !result.ready;
        }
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
    const run = checkReplay(
      { phase: 'preDown', resource: 'gateway', seed: 13 },
      ['save', 'rotate', 'maintain', 'restart'],
      (_, { action, rotated }) => {
        if (action !== 'restart') {
          return;
        }
        if (rotated) {
          expect(false, 'socket PrivateKey = do-not-log').toBe(true);
        } else {
          expect(false, 'link').toBe(true);
        }
      }
    );
    await expect(run).rejects.toThrow(
      /seed=13 guarantee=assert .*actual=failed replay=save,rotate,restart$/
    );
    await expect(run).rejects.not.toThrow('do-not-log');
  }
);
