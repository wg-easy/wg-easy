import { readFile, rmdir } from 'node:fs/promises';
import { join } from 'node:path';

import { expect, test, vi } from 'vitest';

import { restartAndVerify, simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';
import * as clients from '#server/features/vpn/clients';
import { startMaintenance } from '#server/jobs/maintenance';
import { roles } from '#shared/utils/permissions';

test('the initial expiry sweep does not retry a failed boot before the first scheduled tick', async () => {
  const { store, control, dir } = await simulatedHost();
  await lifecycle.stop();
  await store.hooks.update({ postUp: 'echo up >> "$WG_TEST_HOST/starts"' });
  await store.oneTimeLinks.save(1, 'expired', '2020-01-01T00:00:00Z');
  await control('starts');
  await control('occupied', '51820');
  const errors = vi.spyOn(console, 'error').mockImplementation(() => {});
  try {
    await lifecycle.start();
  } finally {
    errors.mockRestore();
  }
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  expect((await status()).restartReason).toContain('listen port');
  await control('occupied');
  const stop = startMaintenance(lifecycle.maintain);
  await stop();
  expect(await store.oneTimeLinks.getByToken('expired')).toBeUndefined();
  expect(await readFile(join(dir, 'starts'), 'utf8')).toBe('');
  expect((await status()).restartReason).toContain('listen port');
  await lifecycle.maintain();
  expect(await readFile(join(dir, 'starts'), 'utf8')).toBe('up\n');
  expect(await lifecycle.tunnelReady()).toBe(true);
});

test('repairs two saved settings independently, then waits for inspection before starting the corrected network', async () => {
  const { store, driver, observe, dir, control } = await simulatedHost();
  const original = await driver.step('save');
  await lifecycle.stop();
  await store.clients.update(1, { serverEndpoint: 'missing-port' });
  await store.interfaces.update({ mtu: 1400.5 });
  await store.hooks.update({
    preUp:
      'echo ran >> "$WG_TEST_HOST/pre-up"; test -s "$WG_TEST_HOST/repaired"',
  });
  const errors = vi.spyOn(console, 'error').mockImplementation(() => {});
  try {
    await lifecycle.start();
  } finally {
    errors.mockRestore();
  }
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  expect(lifecycle.isRepairingSavedSettings()).toBe(true);
  await lifecycle.commit((tx) => tx.interfaces.update({ mtu: 1400 }), 'live');
  await lifecycle.maintain();
  expect((await status()).restartReason).toContain('invalid endpoint');
  await expect(readFile(join(dir, 'pre-up'))).rejects.toMatchObject({
    code: 'ENOENT',
  });
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { serverEndpoint: null }),
      'peer'
    )
  ).rejects.toMatchObject({
    outcome: { inspectionHold: true, generation: 'absent' },
  });
  const runs = () => readFile(join(dir, 'pre-up'), 'utf8');
  expect(await runs()).toBe('ran\n');
  expect((await status()).restartReason).toContain('PreUp');
  await control('repaired', 'yes');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { name: 'Edited during inspection' }),
      'peer'
    )
  ).rejects.toMatchObject({ outcome: { inspectionHold: true } });
  await clients.apply({ id: 1, role: roles.ADMIN }, 1, 'disable');
  await lifecycle.maintain();
  expect(await runs()).toBe('ran\n');
  expect(await observe()).toMatchObject({
    profile: original.profile,
    address: '10.8.0.42',
    publications: 0,
    ready: false,
    restartRequired: true,
  });
  expect((await store.clients.get(1))?.enabled).toBe(false);
  await restartAndVerify(driver, []);
  expect(await runs()).toBe('ran\nran\n');
});

for (const phase of ['preDown', 'postDown']) {
  test(`retries a failed save and expiry independently of a rejected restart during ${phase}`, async () => {
    const occupy = 'echo 51902 > "$WG_TEST_HOST/occupied"';
    const { driver, control, store, live, observe, crashBeforeReply } =
      await simulatedHost(phase === 'preDown' ? occupy : '', {
        postDown: phase === 'postDown' ? occupy : '',
      });
    const initial = await driver.step('save');
    const status = async () =>
      lifecycle.interfaceStatus(await store.interfaces.get());
    await lifecycle.stageCidrs({
      ipv4Cidr: '10.92.0.0/24',
      ipv6Cidr: (await store.interfaces.get()).ipv6Cidr,
    });
    await control('fault', 'read-routes');
    await expect(
      lifecycle.commit((tx) => tx.interfaces.update({ port: 51902 }), 'live')
    ).rejects.toThrow('read-routes');
    await control('fault');
    let survivor;
    for (let i = 0; i < 2; i++) {
      await expect(lifecycle.restart()).rejects.toThrow('listen port');
      const current = await live();
      survivor ??= current;
      expect(current).toEqual(survivor);
      expect(current).toMatchObject({ peers: initial.peers, port: 51820 });
      if (phase === 'preDown') {
        expect(current.generation).toEqual(driver.original);
      } else {
        expect(current.generation.linkGroup).not.toBe(
          driver.original.linkGroup
        );
      }
      expect(await observe()).toMatchObject({
        profile: initial.profile,
        address: '10.8.0.42',
        publications: 0,
        ready: phase === 'postDown',
        restartRequired: true,
        syncPending: true,
        hookRuns: 1,
      });
      expect((await status()).syncReason).toContain('read-routes');
    }
    const reason = (await status()).restartReason;
    expect(reason).toContain('listen port');
    await store.clients.update(1, { expiresAt: '2000-01-01' });
    await control('fault', 'read-routes');
    await lifecycle.maintain();
    expect((await store.clients.get(1))?.enabled).toBe(false);
    expect(await live()).toEqual({ ...survivor, peers: [] });
    expect(await status()).toMatchObject({
      restartReason: reason,
      syncReason: expect.stringContaining('read-routes'),
    });
    await control('fault');
    await lifecycle.maintain();
    expect(await status()).toMatchObject({
      restartReason: reason,
      syncReason: undefined,
    });
    expect(await live()).toEqual({ ...survivor, peers: [] });
    expect(await observe()).toMatchObject({
      profile: initial.profile,
      address: '10.8.0.42',
      publications: 0,
      hookRuns: 1,
    });
    await control('occupied');
    await crashBeforeReply('"kind":"publish"');
    await lifecycle.maintain();
    expect(await observe()).toMatchObject({
      address: '10.92.0.2',
      profile: [`Address = 10.92.0.2/32, ${driver.ipv6}/128`],
      publications: 1,
      ready: true,
      restartRequired: false,
      syncPending: false,
      hookRuns: 1,
    });
    const activated = await live();
    expect(activated).toMatchObject({ port: 51902, peers: [] });
    expect(activated.generation.linkGroup).not.toBe(
      survivor!.generation.linkGroup
    );
  }, 20000);
}

test('withdrawing the staged port leaves the completed PreDown restart notice until a verified start', async () => {
  const { driver, store, control, live, dir } = await simulatedHost(
    'echo 51901 > "$WG_TEST_HOST/occupied"',
    { gateway: true }
  );
  await lifecycle.commit((tx) => tx.interfaces.update({ port: 51901 }), 'live');
  const file = join(dir, '.wg-easy', 'down-configs', 'wg0.conf');
  expect(await readFile(file, 'utf8')).toContain(driver.key);
  await control('occupied', '51901');
  await expect(lifecycle.restart()).rejects.toThrow('listen port');
  await control('occupied');
  await control('fault', 'read-routes');
  await expect(
    lifecycle.commit((tx) =>
      tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
    )
  ).rejects.toThrow('read-routes');
  await control('fault');
  await expect(lifecycle.restart()).rejects.toThrow('PreDown');
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).restartReason
  ).toContain('PreDown');
  await expect(readFile(file)).rejects.toMatchObject({ code: 'ENOENT' });
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).syncPending
  ).toBe(true);
  await lifecycle.commit(async (tx) => {
    await tx.interfaces.update({ port: 51820 });
    await tx.clients.update(1, { serverAllowedIps: [] });
  });
  expect(await live()).toMatchObject({
    generation: driver.original,
    port: 51820,
  });
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: true,
      restartReason: expect.stringContaining('PreDown'),
      pendingFields: [],
      syncPending: false,
      syncReason: undefined,
    }
  );
  await control('occupied');
  await lifecycle.restart();
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: false,
      restartReason: undefined,
    }
  );
});

test.each(['maintenance', 'revocation'])(
  'rechecks an unknown serving generation on %s without installing the staged subnet',
  async (operation) => {
    const { driver, store, control, observe, live } = await simulatedHost();
    const staged = await driver.step('save');
    await control('fault', 'read-routes');
    await expect(
      lifecycle.commit((tx) => tx.clients.update(1, { name: 'Edited' }), 'peer')
    ).rejects.toThrow('read-routes');
    await control('fault', 'lookup-after-probe');
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: {
        generation: 'unknown',
        ready: false,
        syncPending: true,
        next: 'recover',
      },
    });
    expect(await observe()).toMatchObject({
      profile: staged.profile,
      address: '10.8.0.42',
      ready: false,
      hookRuns: 0,
      publications: 0,
    });
    expect(await live()).toMatchObject({
      generation: driver.original,
      port: 51820,
      peers: staged.peers,
    });
    await control('fault');
    if (operation === 'revocation') {
      await store.clients.update(1, { expiresAt: '2000-01-01' });
    }
    await lifecycle.maintain();
    const peers = operation === 'revocation' ? [] : staged.peers;
    expect(await live()).toMatchObject({
      generation: driver.original,
      port: 51820,
      peers,
    });
    await lifecycle.maintain();
    expect(await observe()).toMatchObject({
      profile: staged.profile,
      address: '10.8.0.42',
      ready: true,
      hookRuns: 0,
      publications: 0,
      syncPending: false,
      restartRequired: true,
    });
    await restartAndVerify(driver, operation === 'revocation' ? [] : undefined);
  }
);

test.each(['save', 'revoke'])(
  'a %s between teardown and a blocked startup retry preserves the allocation',
  async (action) => {
    const { driver, control, observe, dir, store, live } = await simulatedHost(
      '',
      {
        postDown:
          'mv "$WG_TEST_HOST/wg0.conf" "$WG_TEST_HOST/saved.conf" && mkdir "$WG_TEST_HOST/wg0.conf"',
      }
    );
    const staged = await driver.step('save');
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: {
        operation: 'prepare',
        generation: 'absent',
        ready: false,
        next: 'recover',
      },
    });
    await rmdir(join(dir, 'wg0.conf'));
    await control('occupied', '51901');
    if (action === 'revoke') {
      await clients.apply({ id: 1, role: roles.ADMIN }, 1, 'disable');
      expect((await store.clients.get(1))?.enabled).toBe(false);
    } else {
      await lifecycle.commit(
        (tx) => tx.clients.update(1, { name: 'Edited while stopped' }),
        'peer'
      );
      expect((await store.clients.get(1))?.name).toBe('Edited while stopped');
    }
    await expect(lifecycle.maintain()).rejects.toThrow('listen port');
    await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
      code: 'ENOENT',
    });
    expect(await observe()).toMatchObject({
      address: '10.8.0.42',
      profile: staged.profile,
      ready: false,
      hookRuns: 1,
      publications: 0,
    });
    await control('occupied');
    await lifecycle.maintain();
    expect(await observe()).toMatchObject({
      address: '10.91.0.2',
      ready: true,
      publications: 1,
      hookRuns: 1,
    });
    expect(await live()).toMatchObject({
      port: 51901,
      peers:
        action === 'revoke'
          ? []
          : [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
    });
  }
);

test('a failed live grant and PostDown hold prevent automatic rebuild', async () => {
  const { driver, control, observe, store, dir } = await simulatedHost('', {
    postDown: 'false',
  });
  const staged = await driver.step('save');
  await driver.step('failSync');
  expect(
    lifecycle.interfaceStatus(await store.interfaces.get()).syncReason
  ).toContain('read-routes');
  await control('occupied', '51901');
  await expect(lifecycle.restart()).rejects.toThrow('listen port');
  await control('occupied');
  await control('fault', 'before:peers');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { serverAllowedIps: ['192.0.2.9/32'] }),
      'peer'
    )
  ).rejects.toMatchObject({
    outcome: {
      generation: 'absent',
      inspectionHold: true,
      ready: false,
      next: 'hold',
    },
  });
  await control('fault');
  await lifecycle.maintain();
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartRequired: true,
      restartReason: expect.stringContaining('PostDown'),
      syncReason: undefined,
    }
  );
  await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
    code: 'ENOENT',
  });
  expect(await observe()).toMatchObject({
    profile: staged.profile,
    address: '10.8.0.42',
    ready: false,
    publications: 0,
    hookRuns: 1,
  });
  await restartAndVerify(driver, [
    `${driver.key} 10.91.0.2/32 192.0.2.9/32 ${driver.ipv6}/128`,
  ]);
});

test('a rebuild reports the staged gateway through its follow-up grant read', async () => {
  const { store, control, live } = await simulatedHost('', { gateway: true });
  const serving = await live();
  await control('fault', 'before:peers');
  await expect(
    lifecycle.commit((tx) =>
      tx.clients.update(1, { serverAllowedIps: ['192.0.2.9/32'] })
    )
  ).rejects.toMatchObject({
    outcome: { generation: 'absent', next: 'rebuild' },
  });
  await control('fault');
  await store.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] });
  await lifecycle.maintain();
  expect((await live()).peers).toEqual(serving.peers);
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartReason: expect.stringContaining('default routes'),
      syncPending: true,
    }
  );
  await lifecycle.maintain();
  expect(lifecycle.interfaceStatus(await store.interfaces.get())).toMatchObject(
    {
      restartReason: expect.stringContaining('default routes'),
      syncPending: false,
      syncReason: undefined,
    }
  );
});

test('keeps the gateway notice separate from live synchronization errors', async () => {
  const { store, driver, control, live } = await simulatedHost();
  const savePort = (port: number) =>
    lifecycle.commit((tx) => tx.interfaces.update({ port }), 'live');
  await savePort(51901);
  await control('occupied', '51901');
  await expect(lifecycle.restart()).rejects.toThrow('listen port');
  await control('fault', 'read-routes');
  await expect(
    lifecycle.commit(
      (tx) => tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] }),
      'peer'
    )
  ).rejects.toMatchObject({
    outcome: {
      generation: 'retained',
      restartCause: 'routing',
      syncPending: true,
    },
  });
  const status = async () =>
    lifecycle.interfaceStatus(await store.interfaces.get());
  const pending = await status();
  expect(pending.routingRestartReason).toContain('default routes');
  expect(pending.restartReason).toEqual(pending.routingRestartReason);
  expect(pending.syncReason).toContain('read-routes');
  await control('fault');
  await lifecycle.maintain();
  expect((await status()).syncReason).toBeUndefined();
  expect((await live()).generation).toEqual(driver.original);
  await savePort(51820);
  await lifecycle.commit(
    (tx) => tx.clients.update(1, { serverAllowedIps: [] }),
    'peer'
  );
  expect(await status()).toMatchObject({
    restartRequired: false,
    routingRestartReason: undefined,
    restartReason: undefined,
    syncReason: undefined,
  });
});

test.each([false, true])(
  'maintenance resumes a corrected PreDown checkpoint without repeating the hook (filtering %s)',
  async (filtering) => {
    const { driver } = await simulatedHost('', { filtering });
    await driver.step('armCheckpoint');
    const armed = await driver.step('restart');
    await driver.step('save');
    expect(await driver.step('checkpoint')).toMatchObject({
      generation: armed.generation,
      profile: armed.profile,
      peers: filtering ? armed.peers : [],
      address: '10.8.0.42',
      port: 51820,
      ready: false,
      restartRequired: true,
      publications: 0,
      hookRuns: 2,
    });
    const corrected = await driver.step('maintain');
    expect(corrected).toMatchObject({
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      port: 51901,
      peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
      ready: true,
      restartRequired: false,
      publications: 1,
      hookRuns: 2,
    });
    expect(corrected.generation.linkGroup).not.toBe(armed.generation.linkGroup);
  }
);

test('route maintenance recovers from a transient lookup failure without a restart', async () => {
  const { control, observe } = await simulatedHost();
  await control('fault', 'lookup');
  await expect(lifecycle.maintain()).rejects.toThrow('lookup');
  expect(await lifecycle.tunnelReady()).toBe(false);
  await control('fault');
  await lifecycle.maintain();
  await lifecycle.maintain();
  expect(await observe()).toMatchObject({
    ready: true,
    restartRequired: false,
  });
});
