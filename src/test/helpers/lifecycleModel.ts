import { isDeepStrictEqual } from 'node:util';

const repeatable = [
  'save',
  'restage',
  'restart',
  'disable',
  'enable',
  'maintain',
  'expire',
  'rotate',
  'interrupt',
  'failSync',
] as const;
const allActions = [
  ...repeatable,
  'release',
  'beforeWrite',
  'lostAck',
  'armCheckpoint',
  'checkpoint',
] as const;
export type Action = (typeof allActions)[number];

const phases = ['preDown', 'postDown'] as const;
const packaged = ['listener', 'gateway'] as const;
const simulated = [
  'driver',
  'export',
  'socket',
  'firewall',
  'mtu',
  'dns',
] as const;
export type Scenario = {
  seed: number;
  phase: 'early' | (typeof phases)[number];
  resource: (typeof packaged)[number] | (typeof simulated)[number];
};

// Both adapters exercise listener and gateway changes. Additional resource
// faults and longer random tails run on the simulator.
export function scenarios(length: 'short' | 'long') {
  const seedFilter = process.env.WG_LIFECYCLE_SEED;
  const phaseFilter = process.env.WG_LIFECYCLE_PHASE;
  // Previously recorded action lists all used the listener.
  const resourceFilter =
    process.env.WG_LIFECYCLE_RESOURCE ??
    (process.env.WG_LIFECYCLE_REPLAY ? 'listener' : undefined);
  const cases: Scenario[] = [];
  const resources = length === 'long' ? [...packaged, ...simulated] : packaged;
  for (const resource of resources) {
    const timings =
      length === 'long' ? (['early', ...phases] as const) : phases;
    for (const phase of timings) {
      const seeds = seedFilter
        ? [Number(seedFilter)]
        : length === 'long' && resource === 'listener' && phase !== 'early'
          ? [12, 13, 42, 107, 4815, 12012]
          : [12, 13];
      for (const seed of seeds) {
        cases.push({ resource, phase, seed });
      }
    }
  }
  if (length === 'short' && (!seedFilter || phaseFilter === 'early')) {
    cases.push({
      resource: 'listener',
      phase: 'early',
      seed: Number(seedFilter ?? 12),
    });
  }
  const selected = cases.filter(
    ({ resource, phase }) =>
      (!phaseFilter || phase === phaseFilter) &&
      (!resourceFilter || resource === resourceFilter)
  );
  if (!selected.length) {
    throw new Error('Invalid WG_LIFECYCLE_PHASE or WG_LIFECYCLE_RESOURCE');
  }
  return selected;
}

export function sequence(
  { seed, phase, resource }: Scenario,
  length: 'short' | 'long'
): readonly Action[] {
  if (!Number.isSafeInteger(seed)) {
    throw new Error('Invalid WG_LIFECYCLE_SEED');
  }
  const replay = process.env.WG_LIFECYCLE_REPLAY;
  if (replay) {
    const actions = replay.split(',') as Action[];
    if (
      actions.some((action) => !allActions.includes(action)) ||
      !valid(actions, resource)
    ) {
      throw new Error('Invalid WG_LIFECYCLE_REPLAY');
    }
    return actions;
  }
  if (
    phase === 'early' ||
    (resource !== 'listener' && resource !== 'gateway')
  ) {
    // Warm DNS answers are pinned before teardown. Losing DNS in a
    // down hook blocks the *following* attempt, not this generation.
    const pinned = resource === 'dns' && phase !== 'early';
    const retry = seed % 2 ? 'interrupt' : 'restart';
    return [
      'save',
      ...(pinned ? (['restart'] as const) : []),
      'restart',
      'restart',
      'release',
      retry,
    ];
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
  const revokeAt = 1 + roll(steps.length);
  const coldRetry = roll(2);
  // Disabling the sole peer also withdraws the proposed default. Keep
  // that grant in both gateway cases so the conflict persists on retry.
  if (resource === 'gateway') {
    steps.push('release', coldRetry ? 'interrupt' : 'restart');
    return steps;
  }
  steps.splice(revokeAt, 0, 'disable');
  steps.push('release');
  if (coldRetry) {
    steps.push('interrupt', 'restart');
  } else {
    steps.push('restart', 'interrupt');
  }
  steps.push('enable');
  if (length === 'long') {
    const rejection = steps.indexOf('restart');
    steps.splice(rejection, 1, 'failSync', 'restart', 'maintain');
    steps.push(
      'rotate',
      'beforeWrite',
      'maintain',
      'lostAck',
      'maintain',
      'expire',
      'enable'
    );
    const checkpoint = roll(24);
    for (let i = 0; i < 24; i++) {
      if (i === checkpoint) {
        steps.push(
          'armCheckpoint',
          'restart',
          'checkpoint',
          seed % 2 ? 'restart' : 'maintain'
        );
      }
      steps.push(repeatable[roll(repeatable.length)]!);
    }
    steps.push('restart');
  }
  return steps;
}

type Generation = {
  namespace: string;
  index: number;
  linkGroup: number;
  protocol: 'wireguard' | 'amneziawg';
};

export const earlyConflict = [
  'save',
  'restart',
  'restart',
  'release',
  'restart',
] as const;

export type Driver = {
  conflict: Scenario['phase'];
  resource?: Scenario['resource'];
  original: Generation;
  key: string;
  ipv6: string;
  step(action: Action): Promise<{
    address: string;
    enabled?: boolean;
    profile: string[];
    publications: number;
    gateways: string[];
    peers: string[];
    endpoint?: string;
    port: number;
    mtu?: number;
    generation: Generation;
    ready: boolean;
    restartRequired: boolean;
    syncPending: boolean;
    hookRuns: number;
    rejected: boolean;
  }>;
};

// Absence must be observed separately from failure to inspect the device.
// Keep the narrower Driver type for tests that require a live interface.
type Observation = Awaited<ReturnType<Driver['step']>>;
type Absent = Omit<Observation, 'generation' | 'port'> & {
  generation: null;
  port: null;
};
export type ModelDriver = Omit<Driver, 'step'> & {
  step(action: Action): Promise<Observation | Absent>;
  revokeInHook?: boolean;
};

// Keep private keys out of replay diagnostics.
export function profileAddresses(contents: string) {
  return contents.split('\n').filter((line) => line.startsWith('Address'));
}

// Count committed writes even if the same assignment is published twice.
// Each replay begins after setting up the manual address.
export function watchPublications(clientId: number) {
  if (!Number.isSafeInteger(clientId)) {
    throw new Error('Invalid client ID');
  }
  return `CREATE TABLE IF NOT EXISTS publications (address TEXT);
    DELETE FROM publications;
    CREATE TRIGGER IF NOT EXISTS record_publication
      AFTER UPDATE OF ipv4_address ON clients_table
      WHEN NEW.id = ${clientId} AND NEW.ipv4_address <> '10.8.0.42'
      BEGIN INSERT INTO publications VALUES (NEW.ipv4_address); END;`;
}

function compareGeneration(previous: Generation, current: Generation | null) {
  if (!current) {
    return 'absent';
  }
  if (isDeepStrictEqual(current, previous)) {
    return 'same';
  }
  return current.namespace === previous.namespace &&
    current.protocol === previous.protocol &&
    current.linkGroup !== previous.linkGroup
    ? 'new'
    : 'mismatch';
}

// Only activation may publish the manual address's replacement. A resource
// shared with the old network can prevent restoration after link deletion.
async function replay(actions: readonly Action[], driver: ModelDriver) {
  let previous = driver.original;
  const { resource, conflict } = driver;
  const ipv4Only = resource === 'mtu';
  const shared =
    resource === 'export' ||
    resource === 'socket' ||
    resource === 'driver' ||
    resource === 'firewall';
  const earlyWithoutHook =
    conflict === 'early' && resource && resource !== 'listener';
  let absent = false;
  let retryPending = false;
  let enabled = true;
  let key = driver.key;
  let rotations = 0;
  // Other scenarios may supply their own configured or learned endpoint.
  const checkEndpoint =
    actions.includes('beforeWrite') || resource === 'dns' || ipv4Only;
  let endpoint =
    resource === 'dns' || ipv4Only ? '198.51.100.77:51821' : undefined;
  let site = '';
  let syncPending = false;
  let checkpointRuns = 0;
  let ran = false;
  let released = false;
  let publications = 0;
  const networks = {
    original: { address: '10.8.0.42', port: 51820, gateway: '10.8.0.1/24' },
    save: { address: '10.91.0.2', port: 51901, gateway: '10.91.0.1/24' },
    restage: { address: '10.92.0.2', port: 51902, gateway: '10.92.0.1/24' },
  };
  let saved = networks.original;
  let active = networks.original;
  for (const [index, action] of actions.entries()) {
    const restart =
      action === 'restart' ||
      action === 'interrupt' ||
      (action === 'maintain' && actions[index - 1] === 'checkpoint');
    if (action === 'save' || action === 'restage') {
      saved = networks[action];
    }
    const admitted = released || conflict !== 'early';
    const pinned = resource === 'dns' && conflict !== 'early' && !ran;
    const blocked = restart && !released && !pinned;
    const restored = blocked && !ran && conflict === 'postDown' && !shared;
    if (action === 'rotate') {
      key = Buffer.alloc(32, 52 + rotations++).toString('base64');
    }
    if (action === 'maintain' && actions[index - 1] === 'beforeWrite') {
      endpoint = '198.51.100.1:51820';
    }
    if (action === 'lostAck') {
      site = '192.0.2.10/32';
    }
    if (action === 'checkpoint') {
      checkpointRuns++;
    }
    const failed = ['failSync', 'beforeWrite', 'lostAck'].includes(action);
    if (failed) {
      syncPending = true;
    } else if (
      action !== 'release' &&
      !blocked &&
      action !== 'disable' &&
      !(action === 'expire' && enabled)
    ) {
      syncPending = false;
    }
    if (action === 'enable' || action === 'disable' || action === 'expire') {
      enabled = action === 'enable';
    }
    if (action === 'release') {
      released = true;
    }
    if (restart) {
      retryPending = blocked;
    }
    if (restart && admitted) {
      if (!ran && driver.revokeInHook) {
        enabled = false;
      }
      ran = true;
      absent = blocked && shared && conflict === 'postDown';
      if (!blocked) {
        if (resource === 'dns' && released) {
          endpoint = '198.51.100.78:51821';
        }
        if (active !== saved) {
          publications++;
        }
        active = saved;
      }
    }
    const { address, port, gateway } = active;
    const allowed = [address + '/32'];
    if (!ipv4Only) {
      allowed.push(driver.ipv6 + '/128');
    }
    const profile = ['Address = ' + allowed.join(', ')];
    if (driver.resource === 'gateway' && active !== networks.original) {
      allowed.push('0.0.0.0/0');
    }
    if (site) {
      allowed.push(site);
    }
    // The interrupted checkpoint case uses an unfiltered kernel link.
    // Suspension must retire peers even while their grants remain enabled.
    const hasPeer = !absent && enabled && action !== 'checkpoint';
    const expected = {
      address,
      ...(driver.revokeInHook ? { enabled } : {}),
      profile,
      publications,
      gateways: absent
        ? []
        : ipv4Only
          ? [gateway]
          : [gateway, 'fdcc:ad94:bacf:61a4::cafe:1/112'],
      ...(ipv4Only ? { mtu: active === networks.original ? 1440 : 1390 } : {}),
      ...(checkEndpoint ? { endpoint: hasPeer ? endpoint : undefined } : {}),
      peers: hasPeer ? [[key, ...allowed.sort()].join(' ')] : [],
      port: absent ? null : port,
      generation: absent
        ? 'absent'
        : restored || (restart && !blocked)
          ? 'new'
          : 'same',
      ready:
        !absent &&
        action !== 'checkpoint' &&
        (!ran ||
          active !== networks.original ||
          driver.conflict === 'postDown'),
      restartRequired:
        active !== saved || retryPending || action === 'checkpoint',
      syncPending,
      hookRuns: Number(ran && !earlyWithoutHook) + checkpointRuns,
      rejected: blocked || failed || action === 'checkpoint',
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
    const generation = compareGeneration(previous, current);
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
    if (current) {
      previous = current;
    }
  }
}

function valid(actions: readonly Action[], resource?: Scenario['resource']) {
  if (
    resource &&
    resource !== 'listener' &&
    actions.some(
      (action) => !['save', 'restart', 'release', 'interrupt'].includes(action)
    )
  ) {
    return false;
  }
  const release = actions.indexOf('release');
  const blocked = actions.slice(1, release < 0 ? actions.length : release);
  // Keep a write paired with its retry and a checkpoint with the generation
  // that armed it. A failure prefix may end before the next step.
  const required: Partial<Record<Action, Action>> = {
    armCheckpoint: 'restart',
    beforeWrite: 'maintain',
    lostAck: 'maintain',
  };
  let enabled = true;
  for (const [i, action] of actions.entries()) {
    if (action === 'disable' || action === 'expire') {
      enabled = false;
    }
    if (action === 'enable') {
      enabled = true;
    }
    if (['beforeWrite', 'lostAck'].includes(action) && !enabled) {
      return false;
    }
    const next = required[action];
    if (next && i + 1 < actions.length && actions[i + 1] !== next) {
      return false;
    }
    if (
      action === 'checkpoint' &&
      (actions[i - 2] !== 'armCheckpoint' ||
        (i + 1 < actions.length &&
          !['restart', 'maintain'].includes(actions[i + 1]!)))
    ) {
      return false;
    }
    if (actions[i - 2] === 'armCheckpoint' && action !== 'checkpoint') {
      return false;
    }
  }
  return (
    actions[0] === 'save' &&
    actions.indexOf('beforeWrite') === actions.lastIndexOf('beforeWrite') &&
    actions.indexOf('lostAck') === actions.lastIndexOf('lostAck') &&
    blocked.every((action) =>
      ['restart', 'disable', 'enable', 'maintain', 'failSync'].includes(action)
    ) &&
    (release < 0 ||
      (blocked.includes('restart') &&
        actions.lastIndexOf('release') === release))
  );
}

export async function checkSequence(
  seed: number,
  actions: readonly Action[],
  setup: () => Promise<ModelDriver>,
  budget = 64
) {
  const driver = await setup();
  const first = await replay(actions, driver);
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
      if (!valid(candidate, driver.resource)) {
        continue;
      }
      budget--;
      // A broken deployment may prevent another setup. Keep the last
      // confirmed reproducer in that case.
      const shorter = await setup()
        .then((fresh) => replay(candidate, fresh))
        .catch(() => undefined);
      if (shorter && shorter.guarantee === failure.guarantee) {
        failure = shorter;
        i = 0;
      }
    }
  }
  const { guarantee, expected, actual } = failure;
  const resource = driver.resource ? ` resource=${driver.resource}` : '';
  throw new Error(
    `seed=${seed} guarantee=${guarantee} phase=${driver.conflict}${resource} expected=${JSON.stringify(expected)} actual=${JSON.stringify(actual)} replay=${failure.actions.join(',')}`
  );
}
