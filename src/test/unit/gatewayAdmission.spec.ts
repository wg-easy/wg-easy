import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import {
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

async function stagedGateway() {
  const { driver, dir, control, store, observe } = await simulatedHost('', {
    gateway: true,
  });
  const original = await driver.step('save');
  const read = (file: string) => readFile(join(dir, file), 'utf8');
  const reject = async (reason: string) => {
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringContaining(reason),
      outcome: { generation: 'absent', ready: false },
    });
    expect(await observe()).toMatchObject(
      unpublishedAfterDown(original.profile)
    );
    await expect(read('link.json')).rejects.toMatchObject({ code: 'ENOENT' });
  };
  const retry = async () => {
    const started = await restartAndVerify(driver, [
      `${driver.key} 0.0.0.0/0 10.91.0.2/32 ${driver.ipv6}/128`,
    ]);
    expect(started.generation.index).not.toBe(driver.original.index);
    expect(JSON.parse(await read('link.json')).Defaults).toEqual({
      '0.0.0.0/0': 600,
    });
  };
  return { control, read, reject, retry, store };
}

test('PostUp replacing the default preserves the operator route and prevents publication', async () => {
  const { control, read, reject, retry, store } = await stagedGateway();
  await store.hooks.update({
    postUp:
      'if test -s "$WG_TEST_HOST/take"; then echo 600 > "$WG_TEST_HOST/default-table"; fi',
  });
  await control('take', 'yes');
  for (let attempt = 0; attempt < 2; attempt++) {
    await reject('conflicting route');
    expect(await read('default-table')).toBe('600\n');
  }
  await control('take');
  await control('default-table');
  await retry();
});

test.each(['before', 'after'])(
  'cleans up an interrupted gateway %s installing the default and publishes only on retry',
  async (when) => {
    const { control, read, reject, retry } = await stagedGateway();
    const fault = when + ':default-route';
    await control('fault', fault);
    await reject(fault);
    const effects = await read('effects');
    expect(effects).toContain('bind raise 51901');
    expect(effects.includes('default-route 0.0.0.0/0 600')).toBe(
      when === 'after'
    );
    await control('fault');
    await retry();
  }
);
