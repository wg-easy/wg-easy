import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import {
  breakGrantRead,
  disableInHook,
  expireInHook,
  expectPacketGuards,
  failGrantReadsAfterHook,
  inspectPostUp,
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

async function interruptedRebuild(
  phase: 'preDown' | 'postDown',
  change: string,
  postUp: string
) {
  const down = [
    'cp "$CONFIG_FILE" "$WG_TEST_HOST/shutdown"',
    change,
    'echo kernel > "$WG_TEST_HOST/driver"',
    'echo invalid > "$WG_TEST_HOST/executable"',
  ]
    .filter(Boolean)
    .join(' && ');
  const host = await simulatedHost(phase === 'preDown' ? down : '', {
    postDown: phase === 'postDown' ? down : '',
    filtering: true,
  });
  const { driver, control, observe, readDevice } = host;
  const staged = await driver.step('save');
  // The lookup failure prevents both suspending and deleting the link.
  await control('fault', 'lookup');
  await expect(
    lifecycle.commit((tx) => tx.hooks.update({ postUp }), 'live')
  ).rejects.toMatchObject({
    message: expect.stringContaining('lookup'),
    outcome: { generation: 'unknown', ready: false, next: 'rebuild' },
  });
  await control('fault');
  expect(await observe()).toMatchObject({ ready: false, hookRuns: 0 });
  expect(await readDevice()).toMatchObject({
    generation: driver.original,
    peers: staged.peers,
  });
  // Rebuild selects a userspace driver. The hook changes its executable
  // but leaves the original kernel driver available for recovery.
  await control('driver', 'userspace');
  return { ...host, staged };
}

test.each([
  { phase: 'preDown', operation: 'rebuild' },
  { phase: 'postDown', operation: 'rebuild' },
  { phase: 'preDown', operation: 'prepare' },
  { phase: 'postDown', operation: 'prepare' },
] as const)(
  'a rejected $operation after $phase resumes an interrupted stop with current grants',
  async ({ phase, operation }) => {
    const restored = phase === 'postDown';
    const { driver, store, observe, readDevice, dir, staged } =
      await interruptedRebuild(
        phase,
        restored ? expireInHook : disableInHook,
        inspectPostUp
      );
    const resume =
      operation === 'rebuild' ? lifecycle.maintain : lifecycle.restart;
    await expect(resume()).rejects.toMatchObject({
      message: expect.stringContaining('executable changed'),
      outcome: {
        operation,
        generation: restored ? 'restored' : 'retained',
        ready: restored,
        accessConfirmed: true,
      },
    });
    const shutdown = await readFile(join(dir, 'shutdown'), 'utf8');
    expect(shutdown).toContain(driver.key);
    expect(shutdown).toContain('ListenPort = 51820');
    const saved = await readFile(join(dir, 'wg0.conf'), 'utf8');
    expect(saved).toContain('ListenPort = 51901');
    expect(saved).not.toContain(driver.key);
    expect(await observe(true)).toMatchObject({
      ...unpublishedAfterDown(staged.profile, restored),
      enabled: restored,
    });
    const survivor = await readDevice();
    expect(survivor).toMatchObject({
      port: 51820,
      gateways: staged.gateways,
      peers: [],
    });
    if (restored) {
      expect(survivor.generation.linkGroup).not.toBe(driver.original.linkGroup);
      expect((await store.clients.get(1))?.expiresAt).toBeTruthy();
      expect(await readFile(join(dir, 'up'), 'utf8')).toBe('51820 0\n');
    } else {
      expect(survivor.generation).toEqual(driver.original);
    }
    await restartAndVerify(driver, []);
  }
);

test.each([
  { phase: 'preDown', down: breakGrantRead, up: '', empty: false },
  { phase: 'postDown', down: '', up: breakGrantRead, empty: false },
  { phase: 'postDown', down: disableInHook, up: breakGrantRead, empty: true },
] as const)(
  'keeps a rejected $phase rebuild unready when the grant read fails (empty peer list $empty)',
  async ({ phase, down, up, empty }) => {
    const restored = phase === 'postDown';
    const { dir, store, observe, readDevice, staged } =
      await interruptedRebuild(phase, down, up);
    const grants = failGrantReadsAfterHook(dir);
    await expect(lifecycle.maintain()).rejects.toMatchObject({
      message: expect.stringMatching(
        /executable changed[\s\S]*access is pending/
      ),
      outcome: {
        operation: 'rebuild',
        generation: restored ? 'restored' : 'retained',
        ready: false,
        accessConfirmed: false,
        syncPending: true,
      },
    });
    const held = await readDevice();
    expect(held).toMatchObject({
      port: 51820,
      gateways: staged.gateways,
      peers: empty ? [] : staged.peers,
    });
    if (!empty) {
      await expectPacketGuards(dir, true);
    }
    grants.mockRestore();
    expect(await observe(true)).toMatchObject({
      ...unpublishedAfterDown(staged.profile),
      enabled: !empty,
    });
    // The device must stay unready until maintenance verifies the removal.
    await store.clients.update(1, { enabled: false });
    expect(await observe(true)).toMatchObject({
      ...unpublishedAfterDown(staged.profile),
      enabled: false,
    });
    await lifecycle.maintain();
    const current = await readDevice();
    expect(current).toMatchObject({
      port: 51820,
      gateways: staged.gateways,
      peers: [],
    });
    if (restored) {
      expect(current.generation).toEqual(held.generation);
    }
    await expectPacketGuards(dir, false);
    expect(await observe(true)).toMatchObject({
      ...unpublishedAfterDown(staged.profile, true),
      enabled: false,
    });
  }
);
