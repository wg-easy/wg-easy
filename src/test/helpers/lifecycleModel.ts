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
  'lostRotation',
  'lostRevoke',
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
  if (length === 'short') {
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

export function revokesInHook({ phase, seed, resource }: Scenario) {
  return (
    phase !== 'early' &&
    seed % 2 !== 0 &&
    ['export', 'driver', 'socket', 'firewall'].includes(resource)
  );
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
      !valid(
        actions,
        resource,
        revokesInHook({ phase, seed, resource }),
        length
      )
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

  if (length === 'long' && (resource !== 'listener' || phase === 'early')) {
    const steps: Action[] = ['save'];
    const retry = seed % 2 ? 'interrupt' : 'restart';
    const gateway = resource === 'gateway';
    // Early faults are already present at save. For shared resources, wait
    // until repair before attempting further writes on a missing device.
    if (phase !== 'early' && !gateway) {
      steps.push('rotate');
      if (roll(3) === 0) {
        steps.push('maintain');
      }
      if (resource === 'dns') {
        // Warm answers are pinned. The hook blocks the next two attempts.
        steps.push('restart');
      }
    }
    if (gateway) {
      steps.push('failSync');
    }
    steps.push('restart');
    if (gateway) {
      // The table conflict survives a new pool, port or owner key. Expiry
      // would remove the last grant, so delay it until after correction.
      steps.push('maintain', 'rotate', 'restage');
    }
    steps.push('restart', 'release', retry);
    if (!gateway) {
      steps.push('restage');
    }
    const edits: Action[] = ['expire', 'enable'];
    edits.splice(roll(edits.length + 1), 0, 'rotate');
    edits.splice(roll(edits.length + 1), 0, 'maintain');
    steps.push(...edits);
    if (!gateway && resource !== 'mtu' && resource !== 'dns') {
      // Combine one partial live update with the pending second network.
      steps.push(seed % 2 ? 'lostAck' : 'beforeWrite', 'maintain');
    }
    steps.push('restart', 'maintain');
    return steps;
  }
  if (phase === 'early') {
    return [
      'save',
      'restart',
      'restart',
      'release',
      seed % 2 ? 'interrupt' : 'restart',
    ];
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
    // Saving again must preserve the default installed by activation.
    steps.push('release', coldRetry ? 'interrupt' : 'restart', 'save');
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
      'enable',
      'restage',
      seed % 2 ? 'lostRotation' : 'rotate',
      'lostRevoke',
      'maintain',
      'maintain',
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
  simulated?: boolean;
  original: Generation;
  key: string;
  ipv6: string;
  step(action: Action): Promise<{
    address: string;
    enabled?: boolean;
    savedKey?: string;
    profile: string[];
    publications: number;
    gateways: string[];
    defaultTable?: number | null;
    operatorTable?: number | null;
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
      WHEN NEW.id = ${clientId}
      BEGIN INSERT INTO publications VALUES (NEW.ipv4_address); END;`;
}

function compareGeneration(previous: Generation, current: Generation | null) {
  if (current === null) {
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

// Vitest and Playwright failures can contain profiles or command output.
// Identify the failed assertion by its test source location, never its text.
function assertionSite(error: unknown) {
  if (
    !(error instanceof Error) ||
    (error.name !== 'AssertionError' && !('matcherResult' in error))
  ) {
    return;
  }
  return (
    error.stack?.match(
      /^ +at .*[/\\]test[/\\]((?:helpers|unit|e2e)[/\\](?:(?:lifecycleModel(?:Replay)?|driverAdmission|pathAdmission|portAdmission)\.spec|simulatedHost|simulatedManager|admissionFaults|restartScenario|fixtures)\.ts:\d+:\d+)\)?$/m
    )?.[1] ?? null
  );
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
  // Named simulator scenarios have a known initial endpoint. Keep this
  // check independent of which later actions survive replay reduction.
  const checkEndpoint = driver.simulated && resource !== undefined;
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
  let gatewayActive = false;
  let mtu = 1440;
  for (const [index, action] of actions.entries()) {
    // A worker can exit after withdrawing the peer but before returning
    // proof. The first maintenance pass must deliver that proof alone.
    const lostRemoval = action === 'lostRevoke';
    const restart: boolean =
      action === 'restart' ||
      action === 'interrupt' ||
      (action === 'maintain' &&
        (actions[index - 1] === 'checkpoint' || (absent && released)));
    if (action === 'save' || action === 'restage') {
      saved = networks[action];
    }
    const admitted = released || conflict !== 'early';
    const pinned = resource === 'dns' && conflict !== 'early' && !ran;
    const blocked: boolean = restart && !released && !pinned;
    const restored = blocked && !ran && conflict === 'postDown' && !shared;
    if (action === 'rotate' || action === 'lostRotation') {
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
    const failed = [
      'failSync',
      'beforeWrite',
      'lostAck',
      'lostRotation',
    ].includes(action);
    // A rejection leaves one live sync on a retained or restored link.
    // An ordinary withdrawal preserves any outstanding work.
    const unavailable: boolean = blocked && shared && conflict === 'postDown';
    if (failed || (blocked && !unavailable)) {
      syncPending = true;
    } else if (
      !lostRemoval &&
      actions[index - 1] !== 'lostRevoke' &&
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
    if (lostRemoval) {
      enabled = false;
      retryPending = true;
    } else if (actions[index - 1] === 'lostRevoke') {
      absent = true;
    } else if (restart) {
      retryPending = blocked;
    }
    if (restart && admitted) {
      if (!ran && driver.revokeInHook) {
        enabled = false;
      }
      ran = true;
      absent = unavailable;
      if (!blocked) {
        if (resource === 'dns' && released) {
          endpoint = '198.51.100.78:51821';
        }
        if (active !== saved) {
          publications++;
        }
        active = saved;
        gatewayActive = resource === 'gateway' && enabled;
      }
    }
    const { address, port, gateway } = active;
    // An expiry withdraws access only. The next live edit or activation
    // recalculates the path with the current grants. With no endpoint the
    // fallback is 1420. Only 51901 selects the narrower IPv4 uplink.
    if (
      (restart && !blocked) ||
      ['save', 'restage', 'rotate', 'enable'].includes(action)
    ) {
      mtu = !enabled ? 1420 : active === networks.save ? 1390 : 1440;
    }
    const allowed = [address + '/32'];
    if (!ipv4Only) {
      allowed.push(driver.ipv6 + '/128');
    }
    const profile = ['Address = ' + allowed.join(', ')];
    if (gatewayActive) {
      allowed.push('0.0.0.0/0');
    }
    if (site) {
      allowed.push(site);
    }
    // Both suspension on an interrupted checkpoint and a rotation stopped
    // after removing the old key leave a saved grant with no live peer.
    const hasPeer =
      !absent &&
      enabled &&
      action !== 'checkpoint' &&
      action !== 'lostRotation';
    const expected = {
      generation: absent
        ? 'absent'
        : restored || (restart && !blocked)
          ? 'new'
          : 'same',
      address,
      ...(driver.simulated ? { enabled, savedKey: key } : {}),
      profile,
      publications,
      gateways: absent
        ? []
        : ipv4Only
          ? [gateway]
          : [gateway, 'fdcc:ad94:bacf:61a4::cafe:1/112'],
      ...(ipv4Only ? { mtu } : {}),
      ...(resource === 'gateway'
        ? {
            defaultTable: gatewayActive ? 600 : null,
            operatorTable:
              !released && (ran || conflict === 'early') ? 600 : null,
          }
        : {}),
      ...(checkEndpoint ? { endpoint: hasPeer ? endpoint : undefined } : {}),
      peers: hasPeer ? [[key, ...allowed.sort()].join(' ')] : [],
      port: absent ? null : port,
      ready:
        !absent &&
        !lostRemoval &&
        action !== 'checkpoint' &&
        (!ran ||
          active !== networks.original ||
          driver.conflict === 'postDown'),
      restartRequired:
        active !== saved ||
        (resource === 'gateway' && gatewayActive !== enabled) ||
        retryPending ||
        action === 'checkpoint',
      // Proving removal settles only the lost revoke. The prior live
      // failure is resolved when the next pass publishes a replacement.
      syncPending: lostRemoval || syncPending,
      hookRuns: Number(ran && !earlyWithoutHook) + checkpointRuns,
      rejected: blocked || failed || lostRemoval || action === 'checkpoint',
    };
    let observation;
    try {
      observation = await driver.step(action);
    } catch (error) {
      const site = assertionSite(error);
      if (site !== undefined) {
        return {
          guarantee: 'assert ' + (site ?? action),
          expected: 'passed',
          actual: 'failed',
          // Without a location a shorter run cannot prove it hit the same check.
          unlabelled: site === null,
          actions: actions.slice(0, index + 1),
        };
      }
      // Failed reads cannot establish absence. Adapter errors may include a
      // profile, command or raw device dump.
      return {
        guarantee: 'observe ' + action,
        expected: expected.generation,
        actual: 'unknown',
        unlabelled: true,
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
          expected: expected[guarantee],
          actual: actual[guarantee],
          actions: actions.slice(0, index + 1),
        };
      }
    }
    if (current) {
      previous = current;
    }
  }
}

function valid(
  actions: readonly Action[],
  resource?: Scenario['resource'],
  revokeInHook = false,
  length: 'short' | 'long' = 'long'
) {
  const release = actions.indexOf('release');
  const hookWithdrawal = revokeInHook ? actions.indexOf('restart') : -1;
  const blocked = actions.slice(1, release < 0 ? actions.length : release);
  // Keep a write paired with its retry and a checkpoint with the generation
  // that armed it. A failure prefix may end before the next step.
  const required: Partial<Record<Action, Action>> = {
    armCheckpoint: 'restart',
    beforeWrite: 'maintain',
    lostAck: 'maintain',
    lostRotation: 'lostRevoke',
    lostRevoke: 'maintain',
  };
  let enabled = true;
  for (const [i, action] of actions.entries()) {
    if (
      length === 'short' &&
      !['save', 'restart', 'release', 'interrupt'].includes(action) &&
      !(resource === 'listener' && ['disable', 'enable'].includes(action))
    ) {
      return false;
    }
    if (
      resource !== 'listener' &&
      ['armCheckpoint', 'checkpoint'].includes(action)
    ) {
      return false;
    }
    if (
      (action === 'lostRevoke' || action === 'lostRotation') &&
      (!enabled || resource !== 'listener')
    ) {
      return false;
    }
    if (actions[i - 2] === 'lostRevoke' && action !== 'maintain') {
      return false;
    }
    if (
      ['disable', 'expire', 'lostRevoke'].includes(action) ||
      i === hookWithdrawal
    ) {
      enabled = false;
    }
    if (action === 'enable') {
      enabled = true;
    }
    if (
      ['beforeWrite', 'lostAck'].includes(action) &&
      (!enabled ||
        resource === 'gateway' ||
        resource === 'dns' ||
        resource === 'mtu')
    ) {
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
    blocked.every(
      (action) =>
        action === 'restart' ||
        action === 'rotate' ||
        action === 'maintain' ||
        (resource === 'gateway' && ['restage', 'failSync'].includes(action)) ||
        (resource === 'listener' &&
          ['disable', 'enable', 'failSync'].includes(action))
    ) &&
    (release < 0 ||
      (blocked.includes('restart') &&
        actions.lastIndexOf('release') === release &&
        (release === actions.length - 1 ||
          ['restart', 'interrupt'].includes(actions[release + 1]!))))
  );
}

// Keep raw keys, profiles and untrusted text out of replay output.
function diagnostic(value: unknown) {
  if (
    value == null ||
    typeof value === 'boolean' ||
    typeof value === 'number' ||
    (typeof value === 'string' &&
      /^(?:same|new|mismatch|absent|unknown|passed|failed|10\.\d+\.\d+\.\d+)$/.test(
        value
      ))
  ) {
    return String(value);
  }
  return Array.isArray(value)
    ? `${value.length} ${value.length === 1 ? 'entry' : 'entries'}`
    : 'redacted';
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
  if (first.unlabelled) {
    budget = 0;
  }
  let failure = first;
  // Keep the triggering action. Removing a suffix only reruns a prefix
  // that already passed. Each other candidate gets a fresh fixture.
  for (
    let size = Math.floor(failure.actions.length / 2);
    size;
    size = Math.floor(size / 2)
  ) {
    for (let i = 1; i + size < failure.actions.length && budget > 0; i++) {
      const candidate: Action[] = failure.actions.toSpliced(i, size);
      if (!valid(candidate, driver.resource, driver.revokeInHook)) {
        continue;
      }
      budget--;
      // A broken deployment may prevent another setup. Keep the last
      // confirmed reproducer in that case.
      const shorter = await setup()
        .then((fresh) => replay(candidate, fresh))
        .catch(() => undefined);
      if (
        shorter &&
        shorter.guarantee === first.guarantee &&
        shorter.actions.at(-1) === first.actions.at(-1) &&
        isDeepStrictEqual(shorter.expected, first.expected) &&
        isDeepStrictEqual(shorter.actual, first.actual)
      ) {
        failure = shorter;
        i = 0;
      }
    }
  }
  const { guarantee, expected, actual } = failure;
  const resource = driver.resource ? ` resource=${driver.resource}` : '';
  throw new Error(
    `seed=${seed} guarantee=${guarantee} phase=${driver.conflict}${resource} expected=${diagnostic(expected)} actual=${diagnostic(actual)} replay=${failure.actions.join(',')}`
  );
}
