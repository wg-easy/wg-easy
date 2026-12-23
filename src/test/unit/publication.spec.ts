import { mkdir, readFile, rmdir, unlink } from 'node:fs/promises';
import { join } from 'node:path';

import { createClient, LibsqlError } from '@libsql/client';
import { expect, test, onTestFinished, vi } from 'vitest';

import {
  expectPacketGuards,
  restartAndVerify,
  simulatedHost,
} from '../helpers/simulatedHost';
import { testKey } from '../helpers/wireguardKeys';
import { profileAddresses } from '../helpers/lifecycleModel';

import * as lifecycle from '#server/features/vpn/lifecycle';
import { download, redeemOneTimeLink } from '#server/features/vpn/provisioning';
import { roles } from '#shared/utils/permissions';
import type { DatabaseStore } from '#db/store';
import { InterfaceRepository } from '#db/repositories/interface/repository';

// Keep the real writer locked until redemption has actually attempted BEGIN.
async function waitingRedemption(store: DatabaseStore, token: string) {
  const busy = Promise.withResolvers<undefined>();
  const acquire = store.linkTransaction;
  const attempt = acquire.bind(store);
  store.linkTransaction = async (run) => {
    try {
      return await attempt(run);
    } catch (error) {
      if (error instanceof LibsqlError && error.code === 'SQLITE_BUSY') {
        busy.resolve(undefined);
      }
      throw error;
    }
  };
  try {
    const redemption = redeemOneTimeLink(token);
    await Promise.race([
      busy.promise,
      redemption.then(() => {
        throw new Error('Redeemed before the writer committed');
      }),
    ]);
    return { redemption };
  } finally {
    store.linkTransaction = acquire;
  }
}

async function interrupted(crash?: 'activation' | 'commit', filtering = false) {
  const host = await simulatedHost('', { filtering });
  const { dir, driver, store, observe, live } = host;
  const observer = createClient({ url: 'file:' + join(dir, 'wg-easy.db') });
  onTestFinished(() => observer.close());
  await driver.step('save');
  await store.hooks.update({
    preDown: `node -e 'const fs=require("node:fs"),root=process.env.WG_TEST_HOST;
const db=new (require("node:sqlite").DatabaseSync)(root+"/wg-easy.db");
const config=fs.readFileSync(process.env.CONFIG_FILE,"utf8");
const configPeers=config.split("\\n").filter(line=>line==="[Peer]").length;
const peers=fs.existsSync(root+"/link.json")?JSON.parse(fs.readFileSync(root+"/link.json")).Device.Peers:[];
const address=db.prepare("SELECT ipv4_address FROM clients_table WHERE id=1").get().ipv4_address;
fs.appendFileSync(root+"/at-teardown",JSON.stringify({address,peers:peers?.length ?? 0,configPeers})+"\\n")'`,
  });
  if (crash) {
    await host.crashBeforeReply(
      crash === 'activation' ? '"kind":"publish"' : '"result":true'
    );
  } else {
    await observer.execute(`CREATE TRIGGER reject_update BEFORE UPDATE OF ipv4_address ON clients_table
    BEGIN SELECT RAISE(ABORT,'publication interrupted'); END`);
    await expect(lifecycle.restart()).rejects.toMatchObject({
      cause: { message: expect.stringContaining('publication interrupted') },
      outcome: {
        generation: 'started',
        ready: false,
        next: 'recover',
        terminal: { scope: 'startup', state: 'unpublished' },
      },
    });
    await observer.execute('DROP TRIGGER reject_update');
  }
  const replacement = await live();
  expect(replacement.generation.linkGroup).not.toBe(driver.original.linkGroup);
  expect(replacement).toMatchObject({
    peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
    port: 51901,
  });
  const unpublished = async () => {
    expect(await observe()).toMatchObject({
      address: '10.8.0.42',
      profile: [`Address = 10.8.0.42/32, ${driver.ipv6}/128`],
      publications: 0,
      ready: false,
      hookRuns: 1,
    });
  };
  if (crash === 'commit') {
    expect(await observe()).toMatchObject({
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      publications: 1,
      ready: false,
    });
  } else {
    await unpublished();
  }
  const teardown = async () =>
    (await readFile(join(dir, 'at-teardown'), 'utf8'))
      .trim()
      .split('\n')
      .map((line) => JSON.parse(line));
  return { ...host, replacement, unpublished, teardown };
}

test.each([true, false])(
  'blocks both traffic directions until publication succeeds (filter=%s)',
  async (filtering) => {
    const { dir, driver, replacement } = await interrupted(
      undefined,
      filtering
    );
    const exported = () => readFile(join(dir, 'wg0.conf'), 'utf8');
    expect(await exported()).toContain('10.8.0.42/32');
    expect(await exported()).not.toContain('10.91.0.2/32');
    await expectPacketGuards(dir, true);
    expect(await driver.step('restart')).toMatchObject({
      ...replacement,
      publications: 1,
      ready: true,
    });
    expect(await exported()).toContain('10.91.0.2/32');
    await expectPacketGuards(dir, false);
  }
);

test.each([
  'S1',
  'S4',
  'H1',
  'HeaderProtectionKey',
  'RandomTrailers',
  'SQLite',
])(
  'a change to %s during PostUp blocks publication of replacement addresses',
  async (field) => {
    const { driver, store, observe } = await simulatedHost('', {
      protocol: 'amneziawg',
    });
    const serving = await driver.step('save');
    const changeDevice = field !== 'SQLite';
    const editDevice = (edit: string) =>
      `node -e 'const fs=require("node:fs"),file=process.env.WG_TEST_HOST+"/link.json",link=JSON.parse(fs.readFileSync(file)); ${edit}; fs.writeFileSync(file,JSON.stringify(link))'`;
    const postUp = changeDevice
      ? editDevice(`delete link.Device.${field}`)
      : `node -e 'new (require("node:sqlite").DatabaseSync)(process.env.WG_TEST_HOST + "/wg-easy.db").exec("UPDATE interfaces_table SET s4 = 64 WHERE s4 = 32")'`;
    await lifecycle.commit(async (tx) => {
      await tx.interfaces.update({
        s1: 24,
        s2: 12,
        s3: 12,
        s4: 32,
        h1: '10-10',
        headerProtectionKey: testKey(33),
        randomTrailers: true,
        mtu: 1300,
      });
      await tx.hooks.update({ postUp });
    }, 'live');
    const restart = lifecycle.restart();
    await expect(restart).rejects.toThrow(
      changeDevice ? field : 'tunnel settings changed'
    );
    await expect(restart).rejects.not.toThrow(testKey(33));
    expect(await observe()).toMatchObject({
      profile: serving.profile,
      address: serving.address,
      publications: 0,
      ready: false,
      hookRuns: 1,
    });
    // Independent junk settings may differ from the profile.
    await store.hooks.update({ postUp: editDevice('link.Device.Jc=3') });
    expect(await restartAndVerify(driver)).toMatchObject({
      padding: changeDevice ? 32 : 64,
      mtu: 1300,
    });
  }
);

test.each(['gateway', 'listener', 'grant', 'disable'])(
  'discards a pending allocation after a %s change',
  async (change) => {
    const { driver, dir, replacement, control, teardown, store } =
      await interrupted();
    const link = JSON.parse(await readFile(join(dir, 'link.json'), 'utf8'));
    if (change === 'gateway') {
      link.Addresses = [];
    }
    if (change === 'listener') {
      link.Device.ListenPort = 51902;
    }
    if (change === 'grant') {
      link.Device.Peers[0].AllowedIPs[0].IP = '10.91.0.12';
    }
    if (change === 'disable') {
      await store.clients.update(1, { enabled: false });
    }
    await control('link.json', JSON.stringify(link));
    const retry = await restartAndVerify(
      driver,
      change === 'disable' ? [] : undefined
    );
    expect(await teardown()).toEqual([
      { address: '10.8.0.42', peers: 0, configPeers: 0 },
    ]);
    expect(retry.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
  }
);

test('a live export failure after recovered publication only needs a sync', async () => {
  const { dir, store, observe } = await interrupted();
  const config = join(dir, 'wg0.conf');
  await unlink(config);
  await mkdir(config);
  try {
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: { terminal: { scope: 'live', state: 'published' } },
    });
    expect(await observe()).toMatchObject({
      publications: 1,
      ready: true,
      restartRequired: false,
    });
    expect(
      lifecycle.interfaceStatus(await store.interfaces.get())
    ).toMatchObject({
      restartReason: undefined,
      syncReason: expect.stringContaining('wg0.conf'),
    });
  } finally {
    await rmdir(config);
  }
  await lifecycle.maintain();
  const exported = await readFile(config, 'utf8');
  expect(exported).toContain('ListenPort = 51901');
  expect(exported).toContain('Address = 10.91.0.1/24');
  expect(exported).toContain('AllowedIPs = 10.91.0.2/32');
  expect(await observe()).toMatchObject({
    publications: 1,
    syncPending: false,
  });
});

test('recognizes an already committed allocation without touching the managed replacement', async () => {
  const { driver, replacement, store } = await interrupted();
  // Recreate the SQLite state after the write succeeded but the caller
  // could not acknowledge it. The live generation still has its proof.
  await store.clients.update(1, { ipv4Address: '10.91.0.2' });
  const retry = await driver.step('restart');
  expect(retry).toMatchObject({
    ...replacement,
    address: '10.91.0.2',
    profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
    publications: 1,
    ready: true,
    hookRuns: 1,
  });
});

test.each(['read-device', 'read-addresses', 'lookup', 'foreign'])(
  'keeps the generation and allocation untouched on an inconclusive observation (%s)',
  async (fault) => {
    const { driver, live, replacement, unpublished, dir, control } =
      await interrupted();
    const before = await readFile(join(dir, 'link.json'), 'utf8');
    const changed =
      fault === 'foreign'
        ? JSON.stringify({ ...JSON.parse(before), Group: 12345 })
        : before;
    try {
      if (fault === 'foreign') {
        await control('link.json', changed);
      } else {
        await control('fault', fault);
      }
      await expect(lifecycle.restart()).rejects.toMatchObject({
        outcome: {
          operation: 'recover',
          generation: 'unknown',
          ready: false,
          next: 'recover',
          accessConfirmed: false,
        },
      });
      await unpublished();
      expect(await readFile(join(dir, 'link.json'), 'utf8')).toBe(changed);
      await expect(readFile(join(dir, 'at-teardown'))).rejects.toMatchObject({
        code: 'ENOENT',
      });
    } finally {
      if (fault === 'foreign') {
        await control('link.json', before);
      } else {
        await control('fault');
      }
    }
    expect(await live()).toEqual(replacement);
    expect(await driver.step('restart')).toMatchObject({
      ...replacement,
      address: '10.91.0.2',
      publications: 1,
      ready: true,
    });
  }
);

test.each(['activation', 'commit'] as const)(
  'loses the %s reply, then recovers an inherited generation without replaying the write',
  async (point) => {
    const { replacement, driver, teardown } = await interrupted(point);
    const retry = await restartAndVerify(driver);
    expect(await teardown()).toEqual([
      { address: '10.91.0.2', peers: 1, configPeers: 1 },
    ]);
    expect(retry.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
  }
);

test('a later edit survives a manager crash after a successful commit', async () => {
  const { replacement, driver, store, teardown } = await interrupted('commit');
  await store.clients.update(1, { ipv4Address: '10.91.0.57' });
  const retry = await driver.step('restart');
  expect(await teardown()).toEqual([
    { address: '10.91.0.57', peers: 1, configPeers: 1 },
  ]);
  expect(retry.generation.linkGroup).not.toBe(replacement.generation.linkGroup);
  expect(retry).toMatchObject({
    address: '10.91.0.57',
    profile: [`Address = 10.91.0.57/32, ${driver.ipv6}/128`],
    peers: [`${driver.key} 10.91.0.57/32 ${driver.ipv6}/128`],
    publications: 2,
    ready: true,
  });
});

test('an acknowledged publication cannot be replayed after an edit back to the original address', async () => {
  const { driver, store, teardown, control } = await interrupted('commit');
  await store.clients.update(1, { ipv4Address: '10.8.0.42' });
  await control('occupied', '51901');
  await expect(lifecycle.restart()).rejects.toThrow('listen port');
  expect(await teardown()).toEqual([
    { address: '10.8.0.42', peers: 1, configPeers: 1 },
  ]);
  await control('occupied');
  expect(await driver.step('restart')).toMatchObject({
    address: '10.91.0.2',
    // Initial publication, manual edit back, then the new activation.
    publications: 3,
    ready: true,
  });
});

test.each(['absent', 'legacy'] as const)(
  'a %s generation cannot authorize publication before a new activation',
  async (scenario) => {
    const { dir, driver, replacement, control, unpublished, teardown } =
      await interrupted('activation');
    if (scenario === 'absent') {
      await unlink(join(dir, 'link.json'));
    } else {
      const file = '.wg-easy/go-hooks-wg0';
      const journal = JSON.parse(await readFile(join(dir, file), 'utf8'));
      delete journal.addressProof;
      await control(file, JSON.stringify(journal));
    }
    await control('occupied', '51901');
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: { generation: 'absent', ready: false },
    });
    await unpublished();
    expect(await teardown()).toEqual([
      { address: '10.8.0.42', peers: 0, configPeers: 0 },
    ]);
    await control('occupied');
    const retry = await driver.step('restart');
    expect(retry.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
    expect(retry).toMatchObject({
      address: '10.91.0.2',
      publications: 1,
      ready: true,
    });
  }
);

test.each(['managed', 'inherited', 'inherited before proof'])(
  'a save during %s publication recovery cannot activate another allocation',
  async (owner) => {
    const { store, observe, live, teardown, replacement, control, dir } =
      await interrupted(owner === 'managed' ? undefined : 'activation');
    if (owner === 'inherited before proof') {
      const file = '.wg-easy/go-hooks-wg0';
      const journal = JSON.parse(await readFile(join(dir, file), 'utf8'));
      expect(journal.unpublished).toBe(true);
      delete journal.addressPlan;
      delete journal.addressProof;
      delete journal.gateways;
      await control(file, JSON.stringify(journal));
    }
    await lifecycle.commit(
      (tx) => tx.clients.update(1, { enabled: false }),
      'peer'
    );
    expect((await store.clients.get(1))?.enabled).toBe(false);
    expect(await observe()).toMatchObject({
      address: '10.8.0.42',
      publications: 0,
      ready: false,
      restartRequired: true,
    });
    expect(await teardown()).toEqual([
      { address: '10.8.0.42', peers: 0, configPeers: 0 },
    ]);
    await lifecycle.maintain();
    expect(await observe()).toMatchObject({
      address: '10.91.0.2',
      publications: 1,
      ready: true,
      restartRequired: false,
    });
    const next = await live();
    expect(next.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
    expect(next.peers).toEqual([]);
  }
);

test.each([
  'inherited',
  'inherited retry',
  'shutdown',
  'shutdown after discard',
])(
  'withdraws unpublished grants for a roaming peer during %s',
  async (scenario) => {
    const managed = scenario.startsWith('shutdown');
    const { driver, dir, control, teardown, observeDevice } = await interrupted(
      managed ? undefined : 'activation'
    );
    const withdrawn = [{ address: '10.8.0.42', peers: 0, configPeers: 0 }];
    const link = JSON.parse(await readFile(join(dir, 'link.json'), 'utf8'));
    link.Device.Peers[0].Endpoint = { IP: '10.91.0.99', Port: 51821 };
    await control('link.json', JSON.stringify(link));
    if (scenario !== 'inherited') {
      const journal = join(dir, '.wg-easy/go-learned-wg0');
      await mkdir(journal);
      try {
        if (scenario !== 'shutdown') {
          await expect(
            lifecycle.commit(
              (tx) => tx.clients.update(1, { name: 'First edit' }),
              'peer'
            )
          ).rejects.toMatchObject({
            outcome: { ready: false, next: 'recover' },
          });
        }
        if (managed) {
          await expect(lifecycle.stop()).rejects.toThrow(
            'Tunnel manager exited (1)'
          );
          expect((await observeDevice()).generation).toBeNull();
          expect(await teardown()).toEqual(withdrawn);
          await expect(lifecycle.restart()).rejects.toThrow(/wg0.*unsafe/);
        } else {
          await expect(teardown()).rejects.toMatchObject({ code: 'ENOENT' });
          const held = JSON.parse(
            await readFile(join(dir, 'link.json'), 'utf8')
          );
          expect(held.Up).toBe(false);
          expect(held.Device.Peers?.[0]?.Endpoint).toMatchObject(
            link.Device.Peers[0].Endpoint
          );
        }
      } finally {
        await rmdir(journal);
      }
    }
    await lifecycle.commit(
      (tx) => tx.clients.update(1, { name: 'Updated' }),
      'peer'
    );
    expect(await teardown()).toEqual(withdrawn);
    if (!managed) {
      const hints = JSON.parse(
        await readFile(join(dir, '.wg-easy/go-learned-wg0'), 'utf8')
      );
      expect(hints.peers[driver.key]).toBe('10.91.0.99:51821');
    }
  }
);

test.each([false, true])(
  'defers PreDown when withdrawing discarded grants fails (filtering %s)',
  async (filtering) => {
    const { driver, store, replacement, control, live, unpublished, teardown } =
      await interrupted(undefined, filtering);
    await store.clients.update(1, { enabled: false });
    await control('fault', 'before:peers');
    for (let attempt = 0; attempt < 2; attempt++) {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        outcome: {
          ready: false,
          next: 'recover',
          accessConfirmed: false,
        },
      });
      await expect(teardown()).rejects.toMatchObject({ code: 'ENOENT' });
      await unpublished();
      expect(await live(false)).toEqual(replacement);
    }

    await control('fault');
    const retry = await restartAndVerify(driver, []);
    expect(await teardown()).toEqual([
      { address: '10.8.0.42', peers: 0, configPeers: 0 },
    ]);
    expect(retry.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
  }
);

test.each(['acknowledge', 'interrupt', 'edit'] as const)(
  'profile readers see the whole commit before acknowledgement (%s)',
  async (action) => {
    const { driver, store, dir, observe, live, interruptStats, assignments } =
      await simulatedHost();
    const ipv6 = 'fdcc:ad94:bacf:61a4::cafe:3';
    await store.clients.insert({
      ...(await store.clients.get(1))!,
      id: 2,
      publicKey: testKey(32),
      ipv4Address: '10.8.0.43',
      ipv6Address: ipv6,
      enabled: false,
    });
    const checkWrites = async (first: number, second: number) => {
      expect(await assignments()).toMatchObject([
        { id: 1, writes: first },
        { id: 2, writes: second },
      ]);
    };
    const checkSecondProfile = async (address: string) => {
      const file = await download({ id: 1, role: roles.ADMIN }, 2);
      expect(profileAddresses(file.contents)).toEqual([
        `Address = ${address}/32, ${ipv6}/128`,
      ]);
    };
    await driver.step('save');
    const token = 'profile2';
    await store.oneTimeLinks.save(
      2,
      token,
      new Date(Date.now() + 300_000).toISOString()
    );
    const writing = Promise.withResolvers<undefined>();
    const commit = Promise.withResolvers<undefined>();
    const committed = Promise.withResolvers<undefined>();
    const acknowledge = Promise.withResolvers<undefined>();
    const transaction = store.transaction;
    store.transaction = async (run) => {
      let publishing = false;
      const result = await transaction((tx) => {
        const update = tx.clients.update.bind(tx.clients);
        tx.clients.update = async (...args) => {
          const updated = await update(...args);
          publishing = true;
          writing.resolve(undefined);
          await commit.promise;
          return updated;
        };
        return run(tx);
      });
      if (publishing) {
        committed.resolve(undefined);
        await acknowledge.promise;
      }
      return result;
    };

    const restart = lifecycle.restart();
    let replacement;
    try {
      await Promise.race([writing.promise, restart]);
      replacement = await live();
      expect(replacement.generation.linkGroup).not.toBe(
        driver.original.linkGroup
      );
      expect(replacement.peers).toEqual([
        `${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`,
      ]);
      expect(await observe()).toMatchObject({
        address: '10.8.0.42',
        profile: [`Address = 10.8.0.42/32, ${driver.ipv6}/128`],
        publications: 0,
        ready: false,
      });
      await checkSecondProfile('10.8.0.43');
      await checkWrites(0, 0);
      await expectPacketGuards(dir, true);
      // Redemption is a writer. It waits for the publication transaction,
      // but doesn't need to wait for the manager's acknowledgement.
      const { redemption } = await waitingRedemption(store, token);
      commit.resolve(undefined);
      await Promise.race([committed.promise, restart]);
      expect(await observe()).toMatchObject({
        address: '10.91.0.2',
        profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
        publications: 1,
        ready: false,
      });
      await checkSecondProfile('10.91.0.3');
      await checkWrites(1, 1);
      await expectPacketGuards(dir, true);
      expect(profileAddresses((await redemption).contents)).toEqual([
        `Address = 10.91.0.3/32, ${ipv6}/128`,
      ]);
      const redeemed = await store.oneTimeLinks.getByToken(token);
      expect(Date.parse(redeemed!.expiresAt)).toBeLessThanOrEqual(
        Date.now() + 10_000
      );
      expect(await live()).toEqual(replacement);
      if (action !== 'acknowledge') {
        // Interrupt an unrelated read with SQLite committed but the publication
        // receipt still in transit. The kernel link and journal survive.
        await interruptStats();
      }
    } finally {
      store.transaction = transaction;
      commit.resolve(undefined);
      acknowledge.resolve(undefined);
    }
    if (action === 'acknowledge') {
      await restart;
      expect(await live()).toEqual(replacement);
      expect(await observe()).toMatchObject({ publications: 1, ready: true });
      await checkWrites(1, 1);
      await expectPacketGuards(dir, false);
      return;
    }
    await expect(restart).rejects.toThrow('Tunnel manager');
    await expectPacketGuards(dir, true);
    const edited = action === 'edit';
    if (edited) {
      await store.clients.update(1, { ipv4Address: '10.91.0.57' });
    }
    const address = edited ? '10.91.0.57' : '10.91.0.2';
    const retry = await driver.step('restart');
    expect(retry.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
    await checkSecondProfile('10.91.0.3');
    await checkWrites(edited ? 2 : 1, 1);
    await expectPacketGuards(dir, false);
    expect(retry).toMatchObject({
      address,
      profile: [`Address = ${address}/32, ${driver.ipv6}/128`],
      peers: [`${driver.key} ${address}/32 ${driver.ipv6}/128`],
      publications: edited ? 2 : 1,
      ready: true,
    });
  }
);

test('a waiting redemption respects revocation before the writer releases SQLite', async () => {
  const { store } = await simulatedHost();
  const token = 'revoked';
  await store.oneTimeLinks.save(
    1,
    token,
    new Date(Date.now() + 300_000).toISOString()
  );
  const { redemption } = await store.transaction(async (tx) => {
    await tx.oneTimeLinks.delete(1);
    // Start redemption before committing the revocation.
    return waitingRedemption(store, token);
  });
  await expect(redemption).rejects.toMatchObject({ status: 404 });
});

test('a separate SQLite writer can commit while a link waits, and the next save still works', async () => {
  const { dir, store } = await simulatedHost();
  const writer = createClient({ url: 'file:' + join(dir, 'wg-easy.db') });
  onTestFinished(() => writer.close());
  const token = 'external';
  await store.oneTimeLinks.save(
    1,
    token,
    new Date(Date.now() + 300_000).toISOString()
  );
  const tx = await writer.transaction();
  try {
    await tx.execute("UPDATE clients_table SET name='After' WHERE id=1");
    const { redemption } = await waitingRedemption(store, token);
    await tx.commit();
    expect((await redemption).filename).toBe('After.conf');
  } finally {
    tx.close();
  }
  await lifecycle.commit(
    (tx) => tx.clients.update(1, { name: 'Next' }),
    'peer'
  );
  expect((await store.clients.get(1))?.name).toBe('Next');
});

test.each(['before commit', 'before acknowledgement'] as const)(
  'rechecks the replacement gateway %s',
  async (point) => {
    const { driver, store, dir, control, observe, readDevice } =
      await simulatedHost();
    await driver.step('save');
    const transaction = store.transaction;
    let original = '';
    async function removeGateway() {
      original = await readFile(join(dir, 'link.json'), 'utf8');
      await control(
        'link.json',
        JSON.stringify({ ...JSON.parse(original), Addresses: [] })
      );
    }
    store.transaction = async (run) => {
      let publishing = false;
      const result = await transaction((tx) => {
        const update = tx.clients.update.bind(tx.clients);
        tx.clients.update = async (...args) => {
          const updated = await update(...args);
          publishing = true;
          if (point === 'before commit') {
            await removeGateway();
          }
          return updated;
        };
        return run(tx);
      });
      if (publishing && point === 'before acknowledgement') {
        await removeGateway();
      }
      return result;
    };
    try {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        outcome: {
          ready: false,
          next: 'recover',
          terminal: { state: 'unpublished' },
        },
      });
      expect(original).not.toBe('');
      expect(await readDevice()).toMatchObject({
        gateways: [],
        port: 51901,
        peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
      });
      await expectPacketGuards(dir, true);
      const committed = point === 'before acknowledgement';
      expect(await observe()).toMatchObject({
        address: committed ? '10.91.0.2' : '10.8.0.42',
        publications: committed ? 1 : 0,
        ready: false,
      });
    } finally {
      store.transaction = transaction;
      if (original) {
        await control('link.json', original);
      }
    }
    expect(await driver.step('restart')).toMatchObject({
      address: '10.91.0.2',
      publications: 1,
      ready: true,
    });
    await expectPacketGuards(dir, false);
  }
);

test.each(['managed', 'inherited'])(
  'revocation retires %s unpublished grants without reading publication settings',
  async (owner) => {
    const { driver, teardown, observe } = await interrupted(
      owner === 'inherited' ? 'activation' : undefined
    );
    const settings = vi
      .spyOn(InterfaceRepository.prototype, 'get')
      .mockRejectedValue(new Error('publication settings unavailable'));
    try {
      await lifecycle.commitClientAccess(
        { id: 1, role: roles.ADMIN },
        async (tx) => ({
          result: await tx.clients.setEnabled([1], false),
          peers: [{ id: 1, publicKey: driver.key }],
        }),
        'revoke'
      );
    } finally {
      settings.mockRestore();
    }
    expect(await teardown()).toEqual([
      { address: '10.8.0.42', peers: 0, configPeers: 0 },
    ]);
    expect(await observe(true)).toMatchObject({
      enabled: false,
      publications: 0,
      ready: false,
    });
  }
);

test('a failed post-hook verification withdraws the proposed peers before PreDown', async () => {
  const { dir, store, driver } = await simulatedHost();
  await driver.step('save');
  await store.hooks.update({
    postUp: `node -e 'const fs=require("node:fs"),file=process.env.WG_TEST_HOST+"/link.json",link=JSON.parse(fs.readFileSync(file)); link.Device.ListenPort++; link.Device.Peers[0].Endpoint={IP:"10.91.0.77",Port:51821}; fs.writeFileSync(file,JSON.stringify(link))'`,
    preDown: `node -e 'const fs=require("node:fs"),root=process.env.WG_TEST_HOST;fs.writeFileSync(root+"/peer-count",String(require(root+"/link.json").Device.Peers?.length ?? 0))'`,
  });
  await expect(lifecycle.restart()).rejects.toThrow(/listen|port|device/i);
  expect(await readFile(join(dir, 'peer-count'), 'utf8')).toBe('0');
  const hints = JSON.parse(
    await readFile(join(dir, '.wg-easy/go-learned-wg0'), 'utf8')
  );
  expect(hints.peers[driver.key]).toBe('10.91.0.77:51821');
});
