import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { expect, test, onTestFinished } from 'vitest';

import { profileAddresses } from '../helpers/lifecycleModel';
import { testKey } from '../helpers/wireguardKeys';
import { simulatedHost } from '../helpers/simulatedHost';

import * as lifecycle from '#server/features/vpn/lifecycle';
import { download } from '#server/features/vpn/provisioning';
import { roles } from '#shared/utils/permissions';

const disable = `node -e 'new (require("node:sqlite").DatabaseSync)(process.env.WG_TEST_HOST + "/wg-easy.db").exec("UPDATE clients_table SET enabled = 0 WHERE id=1")'`;

test.each([
  { phase: 'preDown', renumber: true },
  { phase: 'preDown', renumber: false },
  { phase: 'postDown', renumber: true },
  { phase: 'postDown', renumber: false },
  { phase: 'postUp', renumber: true },
  { phase: 'postUp', renumber: false },
])(
  'discards a stale proposal when $phase disables a peer (renumber=$renumber)',
  async ({ phase, renumber }) => {
    const { driver, observe, dir, store } = await simulatedHost(
      phase === 'preDown' ? disable : '',
      { postDown: phase === 'postDown' ? disable : '' }
    );
    if (renumber) {
      await driver.step('save');
    }
    if (phase === 'postUp') {
      await store.hooks.update({
        postUp: disable,
        preDown: `node -e 'const fs=require("node:fs"),root=process.env.WG_TEST_HOST; fs.writeFileSync(root+"/retired", JSON.stringify(JSON.parse(fs.readFileSync(root+"/link.json")).Device.Peers ?? []))'`,
      });
    }
    await expect(lifecycle.restart()).rejects.toMatchObject({
      status: 409,
      outcome: {
        operation: 'activate',
        generation: 'absent',
        ready: false,
        restartRequired: true,
        next: 'recover',
      },
    });
    expect((await store.clients.get(1))?.enabled).toBe(false);
    expect(await observe()).toMatchObject({
      address: '10.8.0.42',
      profile: [`Address = 10.8.0.42/32, ${driver.ipv6}/128`],
      publications: 0,
      hookRuns: 1,
      ready: false,
    });
    await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
      code: 'ENOENT',
    });
    if (phase === 'postUp') {
      // Withdraw the stale grants before another hook can observe them.
      expect(await readFile(join(dir, 'retired'), 'utf8')).toBe('[]');
      await store.hooks.update({ postUp: '', preDown: '' });
    } else {
      // The prepared startup ticket must never be spent.
      expect(await readFile(join(dir, 'effects'), 'utf8')).toBe(
        'bind raise 51820\n'
      );
    }
    const address = renumber ? '10.91.0.2' : '10.8.0.42';
    const retry = await driver.step('restart');
    expect(retry).toMatchObject({
      address,
      profile: [`Address = ${address}/32, ${driver.ipv6}/128`],
      peers: [],
      port: renumber ? 51901 : 51820,
      publications: renumber ? 1 : 0,
      ready: true,
      hookRuns: 1,
      restartRequired: false,
    });
    expect(retry.generation.linkGroup).not.toBe(driver.original.linkGroup);
  }
);

test.each([true, false])(
  'rejects a missing gateway after PostUp (warm=%s)',
  async (warm) => {
    const { driver, dir, store, observe } = await simulatedHost();
    await driver.step('save');
    if (!warm) {
      await lifecycle.stop();
    }
    await store.hooks.update({
      postUp: `node -e 'const fs=require("node:fs"),file=process.env.WG_TEST_HOST+"/link.json",link=JSON.parse(fs.readFileSync(file)); link.Addresses=[]; fs.writeFileSync(file,JSON.stringify(link))'`,
    });
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringContaining('missing gateway'),
      outcome: { generation: 'absent', ready: false },
    });
    expect(await observe()).toMatchObject({
      address: '10.8.0.42',
      profile: [`Address = 10.8.0.42/32, ${driver.ipv6}/128`],
      ready: false,
      publications: 0,
      hookRuns: 1,
    });
    await expect(readFile(join(dir, 'link.json'))).rejects.toMatchObject({
      code: 'ENOENT',
    });
    await store.hooks.update({ postUp: '' });
    const retry = await driver.step('restart');
    expect(retry).toMatchObject({
      address: '10.91.0.2',
      profile: [`Address = 10.91.0.2/32, ${driver.ipv6}/128`],
      peers: [`${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`],
      port: 51901,
      publications: 1,
      ready: true,
      hookRuns: 1,
      restartRequired: false,
    });
    expect(retry.generation.linkGroup).not.toBe(driver.original.linkGroup);
  }
);

test.each([
  { warm: true, fault: "SELECT RAISE(ABORT,'second peer blocked')" },
  { warm: false, fault: "SELECT RAISE(ABORT,'second peer blocked')" },
  {
    warm: false,
    fault: "UPDATE clients_table SET ipv4_address='10.8.0.42' WHERE id=1",
  },
])(
  'publishes the whole allocation or rolls it back (warm=$warm, $fault)',
  async ({ warm, fault }) => {
    const { driver, dir, store, observe, live } = await simulatedHost();
    const observer = createClient({ url: 'file:' + join(dir, 'wg-easy.db') });
    onTestFinished(() => observer.close());
    const ipv6 = 'fdcc:ad94:bacf:61a4::cafe:3';
    await store.clients.insert({
      ...(await store.clients.get(1))!,
      id: 2,
      publicKey: testKey(32),
      ipv4Address: '10.8.0.43',
      ipv6Address: ipv6,
    });
    await driver.step('save');
    if (!warm) {
      await lifecycle.stop();
    }
    await observer.execute(`CREATE TRIGGER reject_second AFTER UPDATE OF ipv4_address ON clients_table
 WHEN OLD.id = 2 AND (SELECT ipv4_address FROM clients_table WHERE id=1) = '10.91.0.2'
 BEGIN ${fault}; END`);
    const allocation = async (
      ready: boolean,
      first: string,
      second: string
    ) => {
      const rows = await observer.execute(
        'SELECT ipv4_address FROM clients_table ORDER BY id'
      );
      expect(rows.rows.map((row) => row.ipv4_address)).toEqual([first, second]);
      expect(await observe()).toMatchObject({
        address: first,
        profile: [`Address = ${first}/32, ${driver.ipv6}/128`],
        ready,
        publications: ready ? 1 : 0,
        hookRuns: 1,
      });
      expect(
        profileAddresses(
          (await download({ id: 1, role: roles.ADMIN }, 2)).contents
        )
      ).toEqual([`Address = ${second}/32, ${ipv6}/128`]);
    };
    await expect(lifecycle.restart()).rejects.toMatchObject({
      outcome: { generation: 'started', ready: false, next: 'recover' },
    });
    await allocation(false, '10.8.0.42', '10.8.0.43');
    const replacement = await live();
    expect(replacement.generation.linkGroup).not.toBe(
      driver.original.linkGroup
    );
    expect(replacement.port).toBe(51901);
    expect([...replacement.peers].sort()).toEqual(
      [
        `${driver.key} 10.91.0.2/32 ${driver.ipv6}/128`,
        `${testKey(32)} 10.91.0.3/32 ${ipv6}/128`,
      ].sort()
    );
    await observer.execute('DROP TRIGGER reject_second');
    await lifecycle.restart();
    expect(await live()).toEqual(replacement);
    await allocation(true, '10.91.0.2', '10.91.0.3');
  }
);
