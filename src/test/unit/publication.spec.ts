import { readFile, unlink } from 'node:fs/promises';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { expect, test, onTestFinished } from 'vitest';

import { simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';

async function interrupted(crash?: 'activation' | 'commit', filtering = false) {
  const host = await simulatedHost('', { filtering });
  const { dir, driver, store, observe, live } = host;
  const observer = createClient({ url: 'file:' + join(dir, 'wg-easy.db') });
  onTestFinished(() => observer.close());
  await driver.step('save');
  await store.hooks.update({
    preDown: `node -e 'const fs=require("node:fs"),root=process.env.WG_TEST_HOST;
const db=new (require("node:sqlite").DatabaseSync)(root+"/wg-easy.db");
const peers=fs.existsSync(root+"/link.json")?JSON.parse(fs.readFileSync(root+"/link.json")).Device.Peers:[];
const address=db.prepare("SELECT ipv4_address FROM clients_table WHERE id=1").get().ipv4_address;
fs.appendFileSync(root+"/at-teardown",JSON.stringify({address,peers:peers?.length ?? 0})+"\\n")'`,
  });
  if (crash) {
    await host.crashBeforeReply(
      crash === 'activation' ? '"kind":"publish"' : '"result":true'
    );
  } else {
    await observer.execute(`CREATE TRIGGER reject_update BEFORE UPDATE OF ipv4_address ON clients_table
    BEGIN SELECT RAISE(ABORT,'publication interrupted'); END`);
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: { generation: 'started', ready: false, next: 'recover' },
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
    const retry = await driver.step('restart');
    expect(await teardown()).toEqual([{ address: '10.8.0.42', peers: 0 }]);
    expect(retry.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
    expect(retry).toMatchObject({
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      peers:
        change === 'disable'
          ? []
          : [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
      publications: 1,
      ready: true,
      hookRuns: 1,
    });
  }
);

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
    const retry = await driver.step('restart');
    expect(await teardown()).toEqual([{ address: '10.91.0.2', peers: 1 }]);
    expect(retry.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
    expect(retry).toMatchObject({
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
      publications: 1,
      ready: true,
      hookRuns: 1,
    });
  }
);

test('a later edit survives a manager crash after a successful commit', async () => {
  const { replacement, driver, store, teardown } = await interrupted('commit');
  await store.clients.update(1, { ipv4Address: '10.91.0.57' });
  const retry = await driver.step('restart');
  expect(await teardown()).toEqual([{ address: '10.91.0.57', peers: 1 }]);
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
  expect(await teardown()).toEqual([{ address: '10.8.0.42', peers: 1 }]);
  await control('occupied');
  expect(await driver.step('restart')).toMatchObject({
    address: '10.91.0.2',
    publications: 2,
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
      { address: '10.8.0.42', peers: scenario === 'legacy' ? 1 : 0 },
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

test.each(['managed', 'inherited'])(
  'a save during %s publication recovery cannot activate another allocation',
  async (owner) => {
    const { store, observe, live, teardown, replacement } = await interrupted(
      owner === 'inherited' ? 'activation' : undefined
    );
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
      { address: '10.8.0.42', peers: owner === 'managed' ? 0 : 1 },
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
    const retry = await driver.step('restart');
    expect(await teardown()).toEqual([{ address: '10.8.0.42', peers: 0 }]);
    expect(retry.generation.linkGroup).not.toBe(
      replacement.generation.linkGroup
    );
    expect(retry).toMatchObject({
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      publications: 1,
      ready: true,
      hookRuns: 1,
      port: 51901,
      peers: [],
    });
  }
);
