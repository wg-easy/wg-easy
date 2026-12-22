import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import {
  expectPacketGuards,
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';
import { roles } from '#shared/utils/permissions';

test.each(['before', 'after'])(
  'cleans up both filter families when a helper fails %s creating the IPv6 chain',
  async (when) => {
    const fault = when + ':ip6tables-new-chain';
    const { driver, observe, dir, control } = await simulatedHost(
      `echo ${fault} > "$WG_TEST_HOST/fault"`,
      { filtering: true }
    );
    const original = await driver.step('save');
    const filter = (tool: string) => readFile(join(dir, tool), 'utf8');
    for (const tool of ['iptables', 'ip6tables']) {
      expect(await filter(tool)).toMatch(/-A WG_OWNER_\w+ -j WG_CLIENTS_wg0/);
    }

    for (let attempt = 1; attempt <= 2; attempt++) {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        message: expect.stringContaining(fault),
        outcome: { operation: 'activate', generation: 'absent', ready: false },
      });
      await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
        code: 'ENOENT',
      });
      for (const tool of ['iptables', 'ip6tables']) {
        expect(await filter(tool)).toBe('');
      }
      const effects = await readFile(join(dir, 'effects'), 'utf8');
      expect(effects.match(/^iptables-new-chain /gm)).toHaveLength(1 + attempt);
      expect(effects.match(/^ip6tables-new-chain /gm)).toHaveLength(
        when === 'after' ? 1 + attempt : 1
      );
      expect(await observe()).toMatchObject(
        unpublishedAfterDown(original.profile)
      );
    }
    await control('fault');
    await restartAndVerify(driver);
    for (const tool of ['iptables', 'ip6tables']) {
      const installed = await filter(tool);
      expect(installed).toMatch(/-A WG_OWNER_\w+ -j WG_CLIENTS_wg0/);
      expect(installed).toContain('-A INPUT -i wg0 -j WG_CLIENTS_wg0');
      expect(installed).toContain('-A FORWARD -i wg0 -j WG_CLIENTS_wg0');
      expect(installed).not.toContain('wg-easy rebuild');
    }
  }
);

test('retains the serving filter when PreDown prevents chain deletion and PreUp could repair it too late', async () => {
  const { driver, dir, control, store } = await simulatedHost(
    'echo ip6tables-delete-chain > "$WG_TEST_HOST/fault"',
    { filtering: true, rejectMessage: 'ip6tables-delete-chain' }
  );
  await store.hooks.update({
    preUp: 'echo ran >> "$WG_TEST_HOST/pre-up" && : > "$WG_TEST_HOST/fault"',
  });
  const original = await driver.step('save');
  const filter = () => readFile(join(dir, 'ip6tables'), 'utf8');
  const before = await filter();
  for (let attempt = 0; attempt < 2; attempt++) {
    expect(await driver.step('restart')).toMatchObject({
      generation: driver.original,
      address: '10.8.0.42',
      profile: original.profile,
      peers: original.peers,
      port: 51820,
      ready: false,
      publications: 0,
      hookRuns: 1,
      rejected: true,
    });
    expect(await filter()).toEqual(before);
    await expect(readFile(join(dir, 'pre-up'))).rejects.toMatchObject({
      code: 'ENOENT',
    });
  }
  await control('fault');
  await restartAndVerify(driver);
  expect(await readFile(join(dir, 'pre-up'), 'utf8')).toBe('ran\n');
});

test.each(['restart', 'rebuild'])(
  'PostDown loss of conntrack during %s blocks both filtered networks until repair',
  async (operation) => {
    const { driver, control, observe, observeDevice } = await simulatedHost(
      '',
      {
        filtering: true,
        postDown: 'echo ip6tables-conntrack > "$WG_TEST_HOST/fault"',
      }
    );
    const original = await driver.step('save');
    if (operation === 'rebuild') {
      await control('fault', 'lookup');
      await expect(
        lifecycle.commit((tx) => tx.hooks.update({ postUp: '' }))
      ).rejects.toMatchObject({
        message: expect.stringContaining('lookup'),
        outcome: { ready: false, next: 'rebuild' },
      });
      await control('fault');
    }
    await expect(
      operation === 'rebuild' ? lifecycle.maintain() : lifecycle.restart()
    ).rejects.toMatchObject({
      message: expect.stringMatching(
        /IPv6 conntrack.*ip6tables-conntrack.*restore serving tunnel.*IPv6 conntrack/s
      ),
      outcome: { generation: 'absent', ready: false },
    });
    expect(await observe()).toMatchObject(
      unpublishedAfterDown(original.profile)
    );
    expect(await observeDevice()).toMatchObject({
      generation: null,
      peers: [],
    });
    await expect(lifecycle.restart()).rejects.toThrow('ip6tables-conntrack');
    expect(await observe()).toMatchObject(
      unpublishedAfterDown(original.profile)
    );
    expect(await observeDevice()).toMatchObject({
      generation: null,
      peers: [],
    });
    await control('fault');
    await restartAndVerify(driver);
  }
);

test('a failed live reply rule keeps the site saved and traffic guarded until retry', async () => {
  const { dir, control, store, observe, live } = await simulatedHost('', {
    filtering: true,
  });
  const site = '192.0.2.0/24';
  const rules = () => readFile(join(dir, 'iptables'), 'utf8');
  await control('fault', 'iptables-conntrack');
  await expect(
    lifecycle.commitClient({ id: 1, role: roles.ADMIN }, (tx) =>
      tx.clients.update(1, { serverAllowedIps: [site] })
    )
  ).rejects.toMatchObject({
    data: { committed: true },
    message: expect.stringContaining('iptables-conntrack'),
    outcome: { ready: false, syncPending: true },
  });
  expect((await store.clients.get(1))?.serverAllowedIps).toEqual([site]);
  expect((await live()).peers[0]).toContain(site);
  expect(await observe()).toMatchObject({ ready: false, syncPending: true });
  await expectPacketGuards(dir, true);
  expect(await rules()).not.toContain('--ctdir REPLY');
  await control('fault');
  await lifecycle.maintain();
  expect(await observe()).toMatchObject({ ready: true, syncPending: false });
  expect(await rules()).toContain('--ctdir REPLY');
  await expectPacketGuards(dir, false);
});

test('rechecks conntrack after PostUp before publishing a filtered replacement', async () => {
  const { driver, store, control, observe, observeDevice } =
    await simulatedHost('', { filtering: true });
  const original = await driver.step('save');
  await store.hooks.update({
    postUp: 'echo iptables-conntrack > "$WG_TEST_HOST/fault"',
  });
  await expect(lifecycle.restart()).rejects.toThrow('iptables-conntrack');
  expect(await observe()).toMatchObject(unpublishedAfterDown(original.profile));
  expect((await observeDevice()).generation).toBeNull();
  await store.hooks.update({ postUp: '' });
  await control('fault');
  await restartAndVerify(driver);
});
