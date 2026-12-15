import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { test, expect } from 'vitest';

import { checkSequence, earlyConflict } from '../helpers/lifecycleModel';
import { simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

test('rejects a busy port twice before PreDown and publishes once on retry', async () => {
  await checkSequence(12, earlyConflict, async () => {
    const { driver, control } = await simulatedHost();
    await control('occupied', '51901');
    return driver;
  });
});

test('rechecks a changed port after deletion even with no PostDown and a pending PreUp', async () => {
  // Seed 13 expects a restored network with a fresh identity, followed by
  // a second rejection on that same generation and a corrected retry.
  await checkSequence(13, earlyConflict, async () => {
    const { driver, control } = await simulatedHost();
    await lifecycle.commit(
      (tx) =>
        tx.hooks.update({
          preUp:
            'if test {{port}} = 51901; then : > "$WG_TEST_HOST/occupied"; fi',
        }),
      'live'
    );
    await control('occupy-after-delete', '51901');
    return { ...driver, conflict: undefined };
  });
});

test.each([
  { fault: 'probe', generation: 'retained', ready: true, next: 'routes' },
  {
    fault: 'lookup-after-probe',
    generation: 'unknown',
    ready: false,
    next: 'recover',
  },
  { fault: 'lookup', generation: 'unknown', ready: false, next: 'recover' },
])(
  'a failed $fault observation cannot authorize teardown or prove absence',
  async ({ fault, generation, ready, next }) => {
    const { driver, control, live, observe } = await simulatedHost();
    const original = await driver.step('save');
    await control('fault', fault);
    try {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        outcome: {
          generation,
          ready,
          accessConfirmed: ready,
          restartRequired: true,
          next,
        },
      });
      expect(await observe()).toMatchObject({
        ready,
        profile: original.profile,
        address: original.address,
        publications: 0,
        hookRuns: 0,
        restartRequired: true,
      });
      expect(await live()).toMatchObject({
        generation: driver.original,
        port: 51820,
        peers: original.peers,
      });
    } finally {
      await control('fault');
    }
    await lifecycle.maintain();
    expect(await live()).toMatchObject({
      generation: driver.original,
      port: 51820,
      peers: original.peers,
    });
    expect(await observe()).toMatchObject({
      ready: true,
      profile: original.profile,
      address: original.address,
      publications: 0,
      hookRuns: 0,
      restartRequired: true,
    });
    expect(await driver.step('restart')).toMatchObject({
      address: '10.91.0.2',
      port: 51901,
      publications: 1,
      ready: true,
      hookRuns: 1,
      restartRequired: false,
    });
  }
);

async function stagedBind(backend: 'userspace' | 'kernel') {
  const { driver, control, dir, observe } = await simulatedHost();
  const original = await driver.step('save');
  await control('driver', backend);

  async function expectUnpublished() {
    await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
      code: 'ENOENT',
    });
    expect(await observe()).toMatchObject({
      ready: false,
      profile: original.profile,
      address: '10.8.0.42',
      publications: 0,
      hookRuns: 1,
      restartRequired: true,
    });
  }

  async function retry() {
    const replacement = await driver.step('restart');
    expect(replacement.generation.linkGroup).not.toBe(
      driver.original.linkGroup
    );
    expect(replacement).toMatchObject({
      generation: {
        namespace: driver.original.namespace,
        protocol: driver.original.protocol,
      },
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
      port: 51901,
      publications: 1,
      ready: true,
      hookRuns: 1,
      restartRequired: false,
      rejected: false,
    });
  }

  return { control, dir, expectUnpublished, retry };
}

for (const backend of ['userspace', 'kernel'] as const) {
  test(`holds a failed ${backend} bind after PreUp takes the port`, async () => {
    const { control, dir, expectUnpublished, retry } =
      await stagedBind(backend);
    await lifecycle.commit(
      (tx) =>
        tx.hooks.update({
          preUp:
            'echo ran >> "$WG_TEST_HOST/pre-up"; if test -s "$WG_TEST_HOST/take"; then echo {{port}} > "$WG_TEST_HOST/occupied"; fi',
        }),
      'live'
    );
    await control('take', 'yes');
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringContaining('bind UDP listen port 51901'),
      outcome: {
        generation: 'absent',
        ready: false,
        inspectionHold: true,
        next: 'hold',
      },
    });
    await expectUnpublished();
    expect(await readFile(join(dir, 'occupied'), 'utf8')).toBe('51901\n');
    await control('take');
    await control('occupied');
    await lifecycle.maintain();
    await expectUnpublished();
    const runs = () => readFile(join(dir, 'pre-up'), 'utf8');
    expect(await runs()).toBe('ran\n');
    await retry();
    expect(await runs()).toBe('ran\nran\n');
  });

  test(`checks the ${backend} listener before PostUp`, async () => {
    const { control, dir, expectUnpublished, retry } =
      await stagedBind(backend);
    await lifecycle.commit(
      (tx) =>
        tx.hooks.update({ postUp: 'echo ran >> "$WG_TEST_HOST/post-up"' }),
      'live'
    );
    await control('post-up');
    await control('bound-port', '51902');
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringContaining('expected UDP listen port 51901'),
      outcome: { generation: 'absent', ready: false },
    });
    await expectUnpublished();
    expect(await readFile(join(dir, 'post-up'), 'utf8')).toBe('');
    await control('bound-port');
    await retry();
    expect(await readFile(join(dir, 'post-up'), 'utf8')).toBe('ran\n');
  });

  test.each(['before', 'after'])(
    `a fault %s the ${backend} bind leaves the proposal unpublished`,
    async (when) => {
      const { control, dir, expectUnpublished, retry } =
        await stagedBind(backend);
      await control('fault', when + ':bind');
      await expect(lifecycle.restart()).rejects.toMatchObject({
        outcome: {
          generation: 'absent',
          ready: false,
          restartRequired: true,
          next: 'recover',
        },
      });
      await expectUnpublished();
      const bind = backend === 'userspace' ? 'configure' : 'raise';
      expect(
        (await readFile(join(dir, 'effects'), 'utf8')).trim().split('\n')
      ).toEqual([
        'bind raise 51820',
        ...(when === 'after' ? [`bind ${bind} 51901`] : []),
      ]);
      await control('fault');
      await retry();
    }
  );
}

test('a process restart after an early rejection gives the replacement a fresh identity', async () => {
  const { driver, control, live, observe } = await simulatedHost();
  await driver.step('save');
  await control('occupied', '51901');
  expect(await driver.step('restart')).toMatchObject({
    generation: driver.original,
    port: 51820,
    address: '10.8.0.42',
    ready: true,
    rejected: true,
    hookRuns: 0,
  });
  await lifecycle.stop();
  await control('occupied');
  await lifecycle.start();
  const current = await live();
  expect(current.generation.linkGroup).not.toBe(driver.original.linkGroup);
  expect(current.port).toBe(51901);
  expect(await observe()).toMatchObject({
    address: '10.91.0.2',
    ready: true,
    publications: 1,
    hookRuns: 1,
    restartRequired: false,
  });
});

test.each(['keep', 'disable', 'expire'])(
  'retains the original link and enforces current grants after PreDown (%s)',
  async (change) => {
    const update =
      change === 'expire'
        ? 'db.prepare("UPDATE clients_table SET expires_at = ? WHERE id = 1").run(new Date().toISOString())'
        : 'db.exec("UPDATE clients_table SET enabled = 0 WHERE id = 1")';
    const hook = ['echo 51901 > "$WG_TEST_HOST/occupied"'];
    if (change !== 'keep') {
      hook.push(
        `node -e 'const db = new (require("node:sqlite").DatabaseSync)(process.env.WG_TEST_HOST + "/wg-easy.db"); ${update}'`
      );
    }
    const { driver, observe, live, store } = await simulatedHost(
      hook.join(' && ')
    );
    await driver.step('save');
    const grants = (address: string) =>
      change === 'keep'
        ? [`${driver.key} ${address}/32 ${driver.ipv6}/128`]
        : [];
    for (let attempt = 0; attempt < 2; attempt++) {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        message: expect.stringContaining('listen port'),
        outcome: {
          operation: 'prepare',
          generation: 'retained',
          ready: false,
          accessConfirmed: true,
          restartRequired: true,
          next: 'routes',
        },
      });
      expect(await live()).toEqual({
        generation: driver.original,
        port: 51820,
        peers: grants('10.8.0.42'),
      });
      expect(await observe()).toMatchObject({
        ready: false,
        address: '10.8.0.42',
        profile: [`Address = 10.8.0.42/32, ${driver.ipv6}/128`],
        publications: 0,
        hookRuns: 1,
        restartRequired: true,
      });
      const { restartReason } = lifecycle.interfaceStatus(
        await store.interfaces.get()
      );
      expect(restartReason).toContain('listen port');
      expect(restartReason).toContain('PreDown');
    }
    await driver.step('release');
    const next = await driver.step('restart');
    expect(next).toMatchObject({
      generation: {
        namespace: driver.original.namespace,
        protocol: driver.original.protocol,
      },
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      port: 51901,
      peers: grants('10.91.0.2'),
      publications: 1,
      ready: true,
      hookRuns: 1,
      restartRequired: false,
    });
    expect(next.generation.linkGroup).not.toBe(driver.original.linkGroup);
  }
);

test('withholds readiness if PreDown changes the generation marker', async () => {
  const { driver, control, dir, observe, live } = await simulatedHost(
    `echo 51901 > "$WG_TEST_HOST/occupied" &&
    node -e 'const fs = require("node:fs"), path = process.env.WG_TEST_HOST + "/link.json";
      const link = JSON.parse(fs.readFileSync(path));
      link.Group += 100;
      fs.writeFileSync(path, JSON.stringify(link))'`
  );
  const original = await driver.step('save');
  try {
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: {
        generation: 'unknown',
        ready: false,
        accessConfirmed: false,
        restartRequired: true,
        next: 'recover',
      },
    });
    expect(await live()).toEqual({
      generation: {
        ...driver.original,
        linkGroup: driver.original.linkGroup + 100,
      },
      port: 51820,
      peers: original.peers,
    });
    expect(await observe()).toMatchObject({
      ready: false,
      address: '10.8.0.42',
      profile: original.profile,
      publications: 0,
      hookRuns: 1,
      restartRequired: true,
    });
  } finally {
    const link = JSON.parse(await readFile(join(dir, 'link.json'), 'utf8'));
    link.Group = driver.original.linkGroup;
    await control('link.json', JSON.stringify(link));
    await control('occupied');
  }
  expect(await driver.step('restart')).toMatchObject({
    address: '10.91.0.2',
    port: 51901,
    publications: 1,
    ready: true,
    hookRuns: 1,
    restartRequired: false,
  });
});
