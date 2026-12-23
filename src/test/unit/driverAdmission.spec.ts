import {
  link,
  readdir,
  readFile,
  rename,
  stat,
  unlink,
} from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import { checkSequence, earlyConflict } from '../helpers/lifecycleModel';
import {
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

test('rejects a selected userspace driver with no TUN before PreDown', async () => {
  await checkSequence(12, earlyConflict, async () => {
    const { driver, control, dir } = await simulatedHost('', {
      backend: 'userspace',
      rejectMessage: 'simulated failure: tun',
    });
    await control('fault', 'tun');
    return {
      ...driver,
      async step(action) {
        if (action === 'release') {
          // A kernel replacement needs neither a daemon nor TUN.
          await control('driver', 'kernel');
          await unlink(join(dir, 'executable'));
        }
        const result = await driver.step(action);
        if (!result.rejected && action === 'restart') {
          expect(await readFile(join(dir, 'effects'), 'utf8')).toContain(
            'bind raise 51901'
          );
        }
        return result;
      },
    };
  });
});

const swap =
  'cd "$WG_TEST_HOST" && mv executable original && echo invalid > executable';
const repair = 'cd "$WG_TEST_HOST" && mv original executable';

test('rejects a swapped userspace executable after PreDown and permits a corrected retry', async () => {
  await checkSequence(12, earlyConflict, async () => {
    const { driver, dir } = await simulatedHost(swap, {
      backend: 'userspace',
      rejectMessage: 'executable',
    });
    return {
      ...driver,
      conflict: 'preDown',
      async step(action) {
        if (action === 'release') {
          await rename(join(dir, 'original'), join(dir, 'executable'));
        }
        return driver.step(action);
      },
    };
  });
});

test('allows PostDown to restore the executable checked before PreDown', async () => {
  const { driver } = await simulatedHost(swap, {
    backend: 'userspace',
    postDown: repair,
  });
  await driver.step('save');
  await restartAndVerify(driver);
});

test('keeps a foreign public socket after PostDown and waits for release', async () => {
  const { driver, dir, observe } = await simulatedHost('', {
    backend: 'userspace',
    postDown:
      'cd "$WG_TEST_HOST" && mkdir -p wireguard && echo operator > operator && ln operator wireguard/wg0.sock',
  });
  const original = await driver.step('save');
  const socket = join(dir, 'wireguard/wg0.sock');
  for (let attempt = 0; attempt < 2; attempt++) {
    await expect(lifecycle.restart()).rejects.toThrow('wg0.sock');
    expect((await stat(socket)).ino).toBe(
      (await stat(join(dir, 'operator'))).ino
    );
    await expect(stat(join(dir, 'link.json'))).rejects.toMatchObject({
      code: 'ENOENT',
    });
    expect(await observe()).toMatchObject(
      unpublishedAfterDown(original.profile)
    );
  }
  await unlink(socket);
  await restartAndVerify(driver);
  expect((await stat(socket)).isSocket()).toBe(true);
  expect(await readFile(join(dir, 'operator'), 'utf8')).toBe('operator\n');
});

test('restores userspace after a kernel replacement is blocked, then switches on retry', async () => {
  await checkSequence(13, earlyConflict, async () => {
    const { driver, control, dir } = await simulatedHost('', {
      backend: 'userspace',
      postDown: 'echo 51901 > "$WG_TEST_HOST/occupied"',
    });
    await control('driver', 'kernel');
    return {
      ...driver,
      conflict: 'postDown',
      async step(action) {
        const result = await driver.step(action);
        const socket = join(dir, 'wireguard/wg0.sock');
        if (result.port === 51820) {
          expect((await stat(socket)).isSocket()).toBe(true);
        } else {
          await expect(stat(socket)).rejects.toMatchObject({ code: 'ENOENT' });
        }
        return result;
      },
    };
  });
});

test('keeps private control and rejects a public alias replaced by PreDown', async () => {
  await checkSequence(12, earlyConflict, async () => {
    const { driver, dir } = await simulatedHost(
      'cd "$WG_TEST_HOST" && mv wireguard/wg0.sock owned && echo operator > wireguard/wg0.sock',
      { backend: 'userspace', rejectMessage: 'wg0.sock' }
    );
    const socket = join(dir, 'wireguard/wg0.sock');
    const original = await stat(socket);
    return {
      ...driver,
      conflict: 'preDown',
      async step(action) {
        if (action === 'release') {
          await unlink(socket);
        }
        const result = await driver.step(action);
        if (result.rejected) {
          expect((await stat(join(dir, 'owned'))).ino).toBe(original.ino);
          expect(await readFile(socket, 'utf8')).toBe('operator\n');
        }
        return result;
      },
    };
  });
});

test('withholds readiness and access confirmation when the private control is replaced', async () => {
  const { driver, dir, control, live, observe } = await simulatedHost('', {
    backend: 'userspace',
  });
  const original = await driver.step('save');
  const root = join(dir, 'wireguard');
  const [name] = (await readdir(root)).filter((name) => name.endsWith('.uapi'));
  const socket = join(root, name!);
  await rename(socket, join(dir, 'owned'));
  await control('operator', 'unrelated');
  await link(join(dir, 'operator'), socket);
  try {
    for (let i = 0; i < 2; i++) {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        outcome: {
          generation: 'unknown',
          ready: false,
          accessConfirmed: false,
        },
      });
      expect(await readFile(socket, 'utf8')).toBe('unrelated');
      // With an unverified control, the unfiltered generation is suspended.
      expect(await live(false)).toEqual({
        generation: driver.original,
        port: 51820,
        peers: original.peers,
      });
      expect(await observe()).toMatchObject({
        profile: original.profile,
        address: '10.8.0.42',
        publications: 0,
        ready: false,
        hookRuns: 0,
        restartRequired: true,
      });
    }
  } finally {
    await rename(join(dir, 'owned'), socket);
  }
  await restartAndVerify(driver);
  expect(await readFile(join(dir, 'operator'), 'utf8')).toBe('unrelated');
});

test('live maintenance leaves a failed driver restart visible until startup succeeds', async () => {
  const { control, live, store } = await simulatedHost('', {
    noDownHook: true,
  });
  const serving = await live();
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  await control('driver', 'userspace');
  await control('fault', 'tun');
  await expect(lifecycle.restart()).rejects.toThrow('simulated failure: tun');
  const { restartReason } = await status();
  expect(restartReason).toContain('simulated failure: tun');
  expect((await status()).syncPending).toBe(true);
  await control('fault');
  await lifecycle.maintain();
  expect(await live()).toEqual(serving);
  expect(await status()).toMatchObject({
    restartRequired: true,
    restartReason,
    pendingFields: [],
    syncPending: false,
  });
  const save = (port: number) =>
    lifecycle.commit((tx) => tx.interfaces.update({ port }), 'live');
  await save(51901);
  await control('occupied', '51901');
  await expect(lifecycle.restart()).rejects.toThrow('listen port');
  expect((await status()).restartReason).toContain('listen port');
  await save(51820);
  expect(await status()).toMatchObject({
    restartRequired: true,
    restartReason,
    pendingFields: [],
    syncPending: false,
  });
  await save(51901);
  expect(await status()).toMatchObject({
    restartReason,
    pendingFields: ['port'],
    syncPending: false,
  });
  await save(51820);
  expect(await live()).toEqual(serving);
  expect(await lifecycle.tunnelReady()).toBe(true);
  await lifecycle.restart();
  expect((await live()).generation).not.toEqual(serving.generation);
  expect(await status()).toMatchObject({
    restartRequired: false,
    restartReason: undefined,
  });
});
