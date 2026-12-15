import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import { simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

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
      expect(await observe()).toMatchObject({
        address: '10.8.0.42',
        profile: original.profile,
        publications: 0,
        ready: false,
        hookRuns: 1,
        restartRequired: true,
      });
    }
    await control('fault');
    const next = await driver.step('restart');
    expect(next.generation.linkGroup).not.toBe(driver.original.linkGroup);
    expect(next).toMatchObject({
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
      port: 51901,
      publications: 1,
      ready: true,
      hookRuns: 1,
      restartRequired: false,
    });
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
  expect(await driver.step('restart')).toMatchObject({
    address: '10.91.0.2',
    publications: 1,
    hookRuns: 1,
    ready: true,
    restartRequired: false,
  });
  expect(await readFile(join(dir, 'pre-up'), 'utf8')).toBe('ran\n');
});
