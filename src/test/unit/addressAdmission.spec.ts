import { lstat, readFile, rmdir, symlink } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import {
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

test.each(['warm', 'cold'])(
  'preserves the manual allocation when the export target changes between %s admission and rename',
  async (start) => {
    const host = await simulatedHost(
      'cd "$WG_TEST_HOST" && mv wg0.conf saved.conf'
    );
    const { driver, dir, control, observe } = host;
    await lifecycle.commit(
      (tx) => tx.hooks.update({ preUp: 'echo ran >> "$WG_TEST_HOST/pre-up"' }),
      'live'
    );
    const original = await driver.step('save');
    if (start === 'cold') {
      await lifecycle.stop();
    }
    const target = join(dir, 'wg0.conf');
    await control('block-export-on-create', '1');
    for (const operation of ['activate', 'prepare']) {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        message: expect.stringContaining('wg0.conf'),
        outcome: { operation, generation: 'absent', ready: false },
      });
      expect((await lstat(target)).isDirectory()).toBe(true);
      for (const file of ['link.json', 'pre-up']) {
        await expect(lstat(join(dir, file))).rejects.toMatchObject({
          code: 'ENOENT',
        });
      }
      expect(await observe()).toMatchObject(
        unpublishedAfterDown(original.profile)
      );
    }
    await control('block-export-on-create');
    await rmdir(target);
    await symlink(dir, target);
    await restartAndVerify(host.driver);
    expect((await lstat(target)).isFile()).toBe(true);
    expect(await readFile(join(dir, 'pre-up'), 'utf8')).toBe('ran\n');
  }
);

const disable = 'echo 1 > "$WG_TEST_HOST/default.disable_ipv6"';
const enable = 'echo 0 > "$WG_TEST_HOST/%i.disable_ipv6"';

test('allows PostDown to repair both the export and the IPv6 default changed by PreDown', async () => {
  const host = await simulatedHost(
    disable +
      ' && cd "$WG_TEST_HOST" && mv wg0.conf saved.conf && mkdir wg0.conf',
    {
      postDown:
        'cd "$WG_TEST_HOST" && rmdir wg0.conf && echo 0 > default.disable_ipv6 && echo ran >> post-down',
    }
  );
  await host.driver.step('save');
  await restartAndVerify(host.driver);
  expect(await readFile(join(host.dir, 'post-down'), 'utf8')).toBe('ran\n');
});

const logPostDown = 'echo ran >> "$WG_TEST_HOST/post-down"';

test.each([
  { phase: 'PreDown', preDown: disable, postDown: '' },
  {
    phase: 'PreDown with a later PostDown',
    preDown: disable,
    postDown: logPostDown,
  },
  { phase: 'PostDown', preDown: '', postDown: disable + ' && ' + logPostDown },
])(
  'rechecks IPv6 disabled by $phase and allows only an early enough repair',
  async ({ preDown, postDown }) => {
    const retained = !postDown;
    const host = await simulatedHost(preDown, { postDown });
    const { driver, dir, live, observe, store } = host;
    await store.hooks.update({
      postUp: 'echo ran >> "$WG_TEST_HOST/post-up" && ' + enable,
    });
    const original = await driver.step('save');
    for (let attempt = 0; attempt < 2; attempt++) {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        message: expect.stringContaining('default.disable_ipv6'),
        outcome: { generation: retained ? 'retained' : 'absent', ready: false },
      });
      if (retained) {
        expect(await live()).toEqual({
          generation: driver.original,
          peers: original.peers,
          port: 51820,
        });
      } else {
        await expect(lstat(join(dir, 'link.json'))).rejects.toMatchObject({
          code: 'ENOENT',
        });
        expect(await readFile(join(dir, 'post-down'), 'utf8')).toBe('ran\n');
      }
      await expect(lstat(join(dir, 'post-up'))).rejects.toMatchObject({
        code: 'ENOENT',
      });
      expect(await observe()).toMatchObject(
        unpublishedAfterDown(original.profile)
      );
    }
    await store.hooks.update({ preUp: enable });
    await restartAndVerify(host.driver);
    expect(await readFile(join(dir, 'post-up'), 'utf8')).toBe('ran\n');
    expect(await readFile(join(dir, 'default.disable_ipv6'), 'utf8')).toBe(
      '1\n'
    );
  }
);
