import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { test, expect } from 'vitest';

import { checkSequence, earlyConflict } from '../helpers/lifecycleModel';
import {
  disableInHook,
  expireInHook,
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';
import { ignoreMissing } from '../helpers/simulatedManager';

import * as lifecycle from '#server/features/vpn/lifecycle';

test('rejects a busy port twice before PreDown and publishes once on retry', async () => {
  await checkSequence(12, earlyConflict, async () => {
    const { driver, control } = await simulatedHost();
    await control('occupied', '51901');
    return driver;
  });
});

test('coalesces repeated busy-port rejections into one live sync on the original network', async () => {
  const { driver, control, store, dir } = await simulatedHost();
  const staged = await driver.step('save');
  await control('occupied', '51901');
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  await store.clients.update(1, { serverEndpoint: '198.51.100.1:51820' });
  for (let attempt = 0; attempt < 2; attempt++) {
    expect(await driver.step('restart')).toEqual({
      ...staged,
      rejected: true,
      syncPending: true,
    });
  }
  const { restartReason } = await status();
  expect(restartReason).toContain('listen port');
  await control('fault', 'before:peers');
  await expect(lifecycle.maintain()).rejects.toThrow('before:peers');
  expect(await status()).toMatchObject({
    restartReason,
    syncPending: true,
    syncReason: expect.stringContaining('before:peers'),
  });
  await control('fault');
  await control('attempts');
  // The retry reads the current settings, including edits made after rejection.
  const endpoint = '198.51.100.2:51820';
  await store.clients.update(1, { serverEndpoint: endpoint });
  for (let pass = 0; pass < 2; pass++) {
    expect(await driver.step('maintain')).toEqual({ ...staged, endpoint });
    expect(await status()).toMatchObject({
      restartReason,
      syncReason: undefined,
    });
  }
  expect(
    (await readFile(join(dir, 'attempts'), 'utf8')).match(/^peers .+$/gm)
  ).toEqual(['peers wg0']);
});

test('rechecks a changed port after deletion even with no PostDown and a pending PreUp', async () => {
  // The conflict after deletion requires a fresh identity, followed by
  // a second rejection on that same generation and a corrected retry.
  await checkSequence(13, earlyConflict, async () => {
    const { driver, control, dir } = await simulatedHost();
    await control('pre-up');
    await lifecycle.commit(
      (tx) =>
        tx.hooks.update({
          preUp:
            'if test {{port}} = 51901; then echo ran >> "$WG_TEST_HOST/pre-up"; : > "$WG_TEST_HOST/occupied"; fi',
        }),
      'live'
    );
    await control('occupy-after-delete', '51901');
    return {
      ...driver,
      conflict: 'postDown',
      async step(action) {
        const observed = await driver.step(action);
        expect(await readFile(join(dir, 'pre-up'), 'utf8')).toBe(
          observed.port === 51901 ? 'ran\n' : ''
        );
        return observed;
      },
    };
  });
});

test.each([
  { fault: 'probe', generation: 'retained', ready: true, next: 'sync' },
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
    await restartAndVerify(driver);
  }
);

test('a live save after an uncertain observation updates the recovered generation', async () => {
  const { driver, control, readDevice } = await simulatedHost();
  await control('fault', 'lookup');
  try {
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: { generation: 'unknown', next: 'recover' },
    });
  } finally {
    await control('fault');
  }
  await lifecycle.commit((tx) => tx.interfaces.update({ mtu: 1337 }), 'live');
  expect(await readDevice()).toMatchObject({
    generation: driver.original,
    mtu: 1337,
  });
});

async function stagedBind(backend: 'userspace' | 'kernel') {
  const { driver, control, dir, observe } = await simulatedHost();
  const original = await driver.step('save');
  await control('driver', backend);

  async function expectUnpublished() {
    await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
      code: 'ENOENT',
    });
    expect(await observe()).toMatchObject(
      unpublishedAfterDown(original.profile)
    );
  }

  return { control, dir, expectUnpublished, driver };
}

for (const backend of ['userspace', 'kernel'] as const) {
  test(`holds a failed ${backend} bind after PreUp takes the port`, async () => {
    const { control, dir, expectUnpublished, driver } =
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
    await restartAndVerify(driver);
    expect(await runs()).toBe('ran\nran\n');
  });

  test(`checks the ${backend} listener before PostUp`, async () => {
    const { control, dir, expectUnpublished, driver } =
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
    await restartAndVerify(driver);
    expect(await readFile(join(dir, 'post-up'), 'utf8')).toBe('ran\n');
  });

  test.each(['PreUp', 'manual'])(
    `reclaims the ${backend} port taken in PostDown with a %s release`,
    async (handoff) => {
      const { driver, dir, control, store, observe } = await simulatedHost('', {
        backend,
        automaticMTU: true,
        postDown: 'echo {{port}} > "$WG_TEST_HOST/occupied"',
      });
      const read = (file: string) => readFile(join(dir, file), 'utf8');
      const original = await observe();
      await store.hooks.update({
        preUp: handoff === 'PreUp' ? ': > "$WG_TEST_HOST/occupied"' : '{{mtu}}',
      });
      await lifecycle.stageCidrs({
        ipv4Cidr: '10.91.0.0/24',
        ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
      });
      if (handoff === 'manual') {
        for (let attempt = 0; attempt < 2; attempt++) {
          await expect(lifecycle.restart()).rejects.toMatchObject({
            message: expect.stringContaining('listen port'),
            outcome: { generation: 'absent', ready: false },
          });
          expect(await observe()).toMatchObject(
            unpublishedAfterDown(original.profile)
          );
          await expect(read('link.json')).rejects.toMatchObject({
            code: 'ENOENT',
          });
          expect(await read('occupied')).toBe('51820\n');
        }
        await control('occupied');
      }
      const next = await driver.step('restart');
      expect(next.generation.index).not.toBe(driver.original.index);
      expect(next.generation.linkGroup).not.toBe(driver.original.linkGroup);
      expect(next).toMatchObject({
        port: 51820,
        gateways: ['10.91.0.1/24', 'fdcc:ad94:bacf:61a4::cafe:1/112'],
        peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
        address: '10.91.0.2',
        profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
        publications: 1,
        ready: true,
        restartRequired: false,
        hookRuns: 1,
      });
      expect(await read('occupied')).toBe('');
      const bind = backend === 'userspace' ? 'configure' : 'raise';
      expect((await read('effects')).match(/^bind .+$/gm)).toEqual([
        `bind ${bind} 51820`,
        `bind ${bind} 51820`,
      ]);
    }
  );

  test.each(['before', 'after'])(
    `a fault %s the ${backend} bind leaves the proposal unpublished`,
    async (when) => {
      const { control, dir, expectUnpublished, driver } =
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
        (await readFile(join(dir, 'attempts'), 'utf8')).match(/^bind .+$/gm)
      ).toEqual(['bind raise 51820', `bind ${bind} 51901`]);
      expect(
        (await readFile(join(dir, 'effects'), 'utf8')).match(/^bind .+$/gm)
      ).toEqual([
        'bind raise 51820',
        ...(when === 'after' ? [`bind ${bind} 51901`] : []),
      ]);
      await control('fault');
      await restartAndVerify(driver);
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
    const hook = ['echo 51901 > "$WG_TEST_HOST/occupied"'];
    if (change !== 'keep') {
      hook.push(change === 'expire' ? expireInHook : disableInHook);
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
          syncPending: true,
          next: 'sync',
        },
      });
      expect(await live()).toEqual({
        generation: driver.original,
        port: 51820,
        peers: grants('10.8.0.42'),
      });
      expect(await observe()).toMatchObject({
        ready: false,
        syncPending: true,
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
    if (change === 'expire') {
      // The expiry sweep handles removal first, preserving the live retry.
      await lifecycle.maintain();
      expect(await observe(true)).toMatchObject({
        enabled: false,
        syncPending: true,
      });
    }
    await lifecycle.maintain();
    expect(await observe()).toMatchObject({
      syncPending: false,
      restartRequired: true,
      ready: false,
      hookRuns: 1,
    });
    await driver.step('release');
    await restartAndVerify(driver, grants('10.91.0.2'));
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
    expect(await observe()).toMatchObject(
      unpublishedAfterDown(original.profile)
    );
  } finally {
    try {
      const saved = await readFile(join(dir, 'link.json'), 'utf8').catch(
        ignoreMissing
      );
      if (saved !== undefined) {
        const link = JSON.parse(saved);
        link.Group = driver.original.linkGroup;
        await control('link.json', JSON.stringify(link));
      }
    } finally {
      await control('occupied');
    }
  }
  await restartAndVerify(driver);
});
