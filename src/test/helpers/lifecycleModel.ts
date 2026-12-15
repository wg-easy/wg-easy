import { isDeepStrictEqual } from 'node:util';

const allActions = [
  'save',
  'restage',
  'restart',
  'disable',
  'enable',
  'release',
  'maintain',
  'interrupt',
  'failSync',
] as const;
type Action = (typeof allActions)[number];

export const seeds = process.env.WG_LIFECYCLE_SEED
  ? [Number(process.env.WG_LIFECYCLE_SEED)]
  : [12, 13, 42, 107, 4815, 12012];

export function sequence(seed: number, length: 'short' | 'long'): Action[] {
  if (!Number.isSafeInteger(seed)) {
    throw new Error('Invalid WG_LIFECYCLE_SEED');
  }
  const replay = process.env.WG_LIFECYCLE_REPLAY;
  if (replay) {
    const actions = replay.split(',') as Action[];
    if (
      actions.some((action) => !allActions.includes(action)) ||
      !valid(actions)
    ) {
      throw new Error('Invalid WG_LIFECYCLE_REPLAY');
    }
    return actions;
  }

  let state = seed;
  function roll(count: number) {
    state = (Math.imul(state, 1664525) + 1013904223) >>> 0;
    return Math.floor((state / 2 ** 32) * count);
  }

  // Force at least two rejections. Vary when the key is revoked and
  // whether the first corrected attempt is warm or follows a process exit.
  const steps: Action[] = ['save', 'restart', 'restart'];
  if (roll(2)) {
    steps.push('restart');
  }
  steps.splice(1 + roll(steps.length), 0, 'disable');
  steps.push('release');
  if (roll(2)) {
    steps.push('interrupt', 'restart');
  } else {
    steps.push('restart', 'interrupt');
  }
  steps.push('enable');
  if (length === 'long') {
    steps.splice(2, 0, 'maintain');
    const choices = allActions.filter((action) => action !== 'release');
    for (let i = 0; i < 24; i++) {
      steps.push(choices[roll(choices.length)]!);
    }
    steps.push('restart');
  }
  return steps;
}

type Generation = { namespace: string; index: number; linkGroup: number };

export type Driver = {
  original: Generation;
  key: string;
  ipv6: string;
  step(action: Action): Promise<{
    address: string;
    peers: string[];
    port: number;
    generation: Generation;
    ready: boolean;
    restartRequired: boolean;
    syncPending: boolean;
    hookRuns: number;
    rejected: boolean;
  }>;
};

export function hookPhase(seed: number) {
  return seed % 2 === 0 ? 'preDown' : 'postDown';
}

// A single manual address and one armed hook. Only activation may publish
// the new assignment. Restoration gives the old network a new identity.
async function replay(
  seed: number,
  actions: readonly Action[],
  driver: Driver
) {
  let previous = driver.original;
  let enabled = true;
  let ran = false;
  let released = false;
  const networks = {
    original: { address: '10.8.0.42', port: 51820 },
    save: { address: '10.91.0.2', port: 51901 },
    restage: { address: '10.92.0.2', port: 51902 },
  };
  let saved = networks.original;
  let active = networks.original;
  for (const [index, action] of actions.entries()) {
    const restart = action === 'restart' || action === 'interrupt';
    if (action === 'save' || action === 'restage') {
      saved = networks[action];
    }
    const restored = restart && !ran && hookPhase(seed) === 'postDown';
    if (action === 'enable' || action === 'disable') {
      enabled = action === 'enable';
    }
    if (action === 'release') {
      released = true;
    }
    if (restart) {
      ran = true;
      if (released) {
        active = saved;
      }
    }
    const { address, port } = active;
    const expected = {
      address,
      peers: enabled
        ? [driver.key + ' ' + address + '/32 ' + driver.ipv6 + '/128']
        : [],
      port,
      generation: restored || (restart && released) ? 'new' : 'same',
      ready:
        !ran || active !== networks.original || hookPhase(seed) === 'postDown',
      restartRequired: active !== saved,
      syncPending: action === 'failSync',
      hookRuns: Number(ran),
      rejected: (restart && !released) || action === 'failSync',
    };
    let observation;
    try {
      observation = await driver.step(action);
    } catch (error) {
      return {
        guarantee: 'observe ' + action,
        expected,
        actual: String(error),
        actions: actions.slice(0, index + 1),
      };
    }
    const current = observation.generation;
    const generation = isDeepStrictEqual(current, previous)
      ? 'same'
      : current.namespace === previous.namespace &&
          current.linkGroup !== previous.linkGroup
        ? 'new'
        : 'mismatch';
    const actual = { ...observation, generation };
    const guarantees = Object.keys(expected) as (keyof typeof expected)[];
    for (const guarantee of guarantees) {
      if (!isDeepStrictEqual(expected[guarantee], actual[guarantee])) {
        return {
          guarantee,
          expected,
          actual: { ...actual, previous, current },
          actions: actions.slice(0, index + 1),
        };
      }
    }
    previous = current;
  }
}

function valid(actions: readonly Action[]) {
  const release = actions.indexOf('release');
  const blocked = actions.slice(1, release < 0 ? actions.length : release);
  return (
    actions[0] === 'save' &&
    blocked.every((action) =>
      ['restart', 'disable', 'enable', 'maintain'].includes(action)
    ) &&
    (release < 0 ||
      (blocked.includes('restart') &&
        actions.lastIndexOf('release') === release))
  );
}

export async function checkSequence(
  seed: number,
  actions: readonly Action[],
  setup: () => Promise<Driver>,
  budget = 64
) {
  const run = async (steps: readonly Action[]) =>
    replay(seed, steps, await setup());
  const first = await run(actions);
  if (!first) {
    return;
  }
  let failure = first;
  // Drop the unexecuted suffix, then try removing chunks. Every candidate
  // starts with a fresh fixture and must reproduce the same first violation.
  for (
    let size = Math.floor(failure.actions.length / 2);
    size;
    size = Math.floor(size / 2)
  ) {
    for (let i = 1; i + size <= failure.actions.length && budget > 0; i++) {
      const candidate: Action[] = failure.actions.toSpliced(i, size);
      if (!valid(candidate)) {
        continue;
      }
      budget--;
      // A broken deployment may prevent another setup. Keep the last
      // confirmed reproducer in that case.
      const shorter = await run(candidate).catch(() => undefined);
      if (shorter && shorter.guarantee === failure.guarantee) {
        failure = shorter;
        i = 0;
      }
    }
  }
  const { guarantee, expected, actual } = failure;
  throw new Error(
    `seed=${seed} guarantee=${guarantee} expected=${JSON.stringify(expected)} actual=${JSON.stringify(actual)} replay=${failure.actions.join(',')}`
  );
}
