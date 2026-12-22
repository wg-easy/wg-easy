import { readFile, rmdir } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test } from 'vitest';

import {
  breakGrantRead,
  disableInHook,
  expireInHook,
  inspectPostUp,
  restartAndVerify,
  simulatedHost,
  unpublishedAfterDown,
} from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';
import { roles } from '#shared/utils/permissions';

const occupy = 'echo 51901 > "$WG_TEST_HOST/occupied"';

test.each(['keep', 'postDown', 'expiry', 'postUp'])(
  'restores the original network with current grants after PostDown takes the staged port (%s)',
  async (change) => {
    const postDown = [
      occupy,
      change === 'postDown'
        ? disableInHook
        : change === 'expiry'
          ? expireInHook
          : '',
    ]
      .filter(Boolean)
      .join(' && ');
    const { driver, dir, readDevice, observe, store } = await simulatedHost(
      '',
      {
        postDown,
      }
    );
    await lifecycle.commit(
      (tx) =>
        tx.hooks.update({
          postUp:
            change === 'postUp'
              ? inspectPostUp + ' && ' + disableInHook
              : inspectPostUp,
        }),
      'live'
    );
    const original = await driver.step('save');
    const grants = (address: string) =>
      change === 'keep'
        ? [`${driver.key} ${address}/32 ${driver.ipv6}/128`]
        : [];
    const up = () => readFile(join(dir, 'up'), 'utf8');
    const restored =
      change === 'keep' || change === 'postUp' ? '51820 1\n' : '51820 0\n';
    let previous;
    for (let attempt = 0; attempt < 2; attempt++) {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        message: expect.stringContaining('listen port'),
        outcome: {
          operation: 'prepare',
          generation: attempt === 0 ? 'restored' : 'retained',
          ready: true,
          accessConfirmed: true,
          restartRequired: true,
          // Only PostUp removes a peer already in the restored route plan.
          syncPending: change === 'postUp',
          next: change === 'postUp' ? 'sync' : 'routes',
        },
      });
      const serving = await readDevice();
      expect(serving.generation.linkGroup).not.toBe(driver.original.linkGroup);
      previous ??= serving.generation;
      expect(serving).toMatchObject({
        generation: previous,
        gateways: original.gateways,
        peers: grants('10.8.0.42'),
        port: 51820,
      });
      expect(previous).toMatchObject({
        namespace: driver.original.namespace,
        protocol: driver.original.protocol,
      });
      expect(await observe(true)).toMatchObject({
        ...unpublishedAfterDown(original.profile, true),
        enabled: change === 'keep' || change === 'expiry',
        savedKey: driver.key,
        syncPending: change === 'postUp',
      });
      if (change === 'expiry') {
        expect((await store.clients.get(1))?.expiresAt).toBeTruthy();
      }
      expect(await up()).toBe(restored);
      const { restartReason } = lifecycle.interfaceStatus(
        await store.interfaces.get()
      );
      expect(restartReason).toContain('listen port');
      expect(restartReason).toContain('51820');
    }
    if (change === 'postUp') {
      await lifecycle.maintain();
      expect(await observe()).toMatchObject({
        ...unpublishedAfterDown(original.profile, true),
        syncPending: false,
      });
    }
    await driver.step('release');
    const next = await restartAndVerify(driver, grants('10.91.0.2'));
    expect(next.generation.linkGroup).not.toBe(previous!.linkGroup);
    expect(await up()).toBe(
      restored + (change === 'keep' ? '51901 1\n' : '51901 0\n')
    );
  }
);

test.each([
  {
    generation: 'absent',
    postDown:
      'mv "$WG_TEST_HOST/wg0.conf" "$WG_TEST_HOST/saved.conf" && mkdir "$WG_TEST_HOST/wg0.conf"',
    reason: 'wg0.conf',
  },
  {
    generation: 'unknown',
    postDown: occupy + ' && echo lookup > "$WG_TEST_HOST/fault"',
    reason: 'lookup',
  },
])(
  'keeps the allocation unpublished when the original generation is $generation after PostDown',
  async ({ generation, postDown, reason }) => {
    const { driver, dir, observe, store, control } = await simulatedHost('', {
      postDown,
    });
    const original = await driver.step('save');
    for (let attempt = 0; attempt < 2; attempt++) {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        outcome: {
          generation,
          ready: false,
          restartRequired: true,
          next: 'recover',
        },
      });
      await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
        code: 'ENOENT',
      });
      expect(await observe()).toMatchObject(
        unpublishedAfterDown(original.profile)
      );
      expect(
        lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
      ).toContain(reason);
    }
    if (generation === 'absent') {
      await rmdir(join(dir, 'wg0.conf'));
    } else {
      await control('fault');
      await control('occupied');
    }
    await restartAndVerify(driver);
  }
);

test('a disable after a failed grant read preserves the previous network for restoration', async () => {
  const postDown = occupy + ' && ' + breakGrantRead;
  const {
    driver,
    store,
    observe,
    observeDevice,
    live,
    control,
    expectBrokenGrant,
  } = await simulatedHost('', {
    postDown,
  });
  const original = await driver.step('save');
  await expect(lifecycle.restart()).rejects.toMatchObject({
    message: expect.stringMatching(/listen port[\s\S]*access is pending/),
    outcome: {
      generation: 'absent',
      ready: false,
      restorePending: true,
      next: 'rebuild',
    },
  });
  expect((await observeDevice()).generation).toBeNull();
  await expectBrokenGrant(true);
  await store.clients.update(1, { serverAllowedIps: [] });
  expect(await observe(true)).toMatchObject({
    ...unpublishedAfterDown(original.profile),
    enabled: true,
  });
  await lifecycle.commitClientAccess(
    { id: 1, role: roles.ADMIN },
    async (tx) => ({
      result: await tx.clients.setEnabled([1], false),
      peers: [{ id: 1, publicKey: driver.key }],
    }),
    'revoke'
  );
  expect(await observe()).toMatchObject(unpublishedAfterDown(original.profile));
  await control('occupied');
  await lifecycle.maintain();
  const previous = await live();
  expect(previous.generation.linkGroup).not.toBe(driver.original.linkGroup);
  expect(previous).toMatchObject({ port: 51820, peers: [] });
  expect(await observe()).toMatchObject(
    unpublishedAfterDown(original.profile, true)
  );
  await restartAndVerify(driver, []);
});

test.each([
  { backend: 'kernel', failure: 'admission' },
  { backend: 'userspace', failure: 'admission' },
  { backend: 'kernel', failure: 'activation' },
  { backend: 'userspace', failure: 'activation' },
  { backend: 'kernel', failure: 'MTU' },
] as const)(
  'retries a failed $backend restoration with fresh grants after a second $failure failure',
  async ({ backend, failure }) => {
    const { dir, driver, control, store, live, observe } = await simulatedHost(
      '',
      {
        backend,
        postDown: occupy + ' && echo before:bind > "$WG_TEST_HOST/fault"',
      }
    );
    const original = await driver.step('save');
    const originalTable = (await store.interfaces.get()).routingTable;
    const reasons = {
      admission: 'check listen port',
      activation: 'before:bind',
      MTU: 'after:mtu',
    };
    for (const attempt of [1, 2]) {
      if (attempt === 2 && failure !== 'admission') {
        await control('occupied');
        if (failure === 'MTU') {
          await store.interfaces.update({ routingTable: '100', mtu: 1300 });
          await control('fault', 'after:mtu');
        }
      }
      await expect(
        lifecycle.restart(),
        'attempt ' + attempt
      ).rejects.toMatchObject({
        message: expect.stringContaining(
          attempt === 1 ? 'listen port' : reasons[failure]
        ),
        outcome: {
          generation: 'absent',
          ready: false,
          restorePending: true,
          next: 'rebuild',
        },
      });
      await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
        code: 'ENOENT',
      });
      expect(await observe()).toMatchObject(
        unpublishedAfterDown(original.profile)
      );
      if (attempt === 2 && failure === 'activation') {
        // The first restoration failed on 51820. Only a fresh activation
        // reaches the staged listener.
        const bind = backend === 'kernel' ? 'raise' : 'configure';
        expect(await readFile(join(dir, 'attempts'), 'utf8')).toContain(
          `bind ${bind} 51901\n`
        );
      }
    }
    await store.clients.setEnabled([1], false);
    await control('fault');
    await lifecycle.maintain();
    expect(await live()).toMatchObject({ port: 51820, peers: [] });
    const journal = JSON.parse(
      await readFile(join(dir, '.wg-easy/go-hooks-wg0'), 'utf8')
    );
    expect(journal.environment.table).toBe(originalTable);
    expect(await observe()).toMatchObject(
      unpublishedAfterDown(original.profile, true)
    );
    await control('occupied');
    await restartAndVerify(driver, []);
  }
);
