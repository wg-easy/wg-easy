import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { join } from 'node:path';

import { createClient } from '@libsql/client';
import { expect, onTestFinished, test, vi } from 'vitest';

import { vpnDatabaseFixture, watchAssignments } from '../helpers/database';
import { profileAddresses, type Driver } from '../helpers/lifecycleModel';
import { requestEvent } from '../helpers/request';
import { simulatedManager } from '../helpers/simulatedManager';
import { testKeyPair } from '../helpers/wireguardKeys';

import health from '#server/api/health.get';
import * as clients from '#server/features/vpn/clients';
import * as lifecycle from '#server/features/vpn/lifecycle';
import { download } from '#server/features/vpn/provisioning';
import { interfaceUpdateSchemas } from '#shared/contracts/interface';
import { roles } from '#shared/utils/permissions';
import { WG_ENV } from '#server/utils/config';

vi.mock('#server/utils/config', () => ({
  WG_ENV: {
    WG_INTERFACE: 'wg0',
    WG_KIND: 'wireguard',
    PORT: '51821',
    DISABLE_IPV6: false,
  },
}));

const admin = { id: 1, role: roles.ADMIN };
const a = testKeyPair(32);
const b = testKeyPair(48);
const v6 = 'fdcc:ad94:bacf:61a4::cafe:';
const originalA = `${a.publicKey} 10.8.0.42/32 ${v6}2/128`;
const originalB = `${b.publicKey} 10.8.0.11/32 ${v6}3/128`;

async function profile(id: number) {
  const { contents } = await download(admin, id);
  return {
    address: profileAddresses(contents),
    padding: contents.match(/^S4 = (\d+)$/m)?.[1],
    digest: createHash('sha256').update(contents).digest('hex'),
  };
}

type History = {
  backend: 'kernel' | 'userspace';
  phase: 'clean' | 'early' | 'preDown' | 'postDown' | 'blockedRestore';
  revokeInHook: boolean;
};

function expectReplacement(
  current: Driver['original'],
  previous: Driver['original']
) {
  expect(current.namespace).toBe(previous.namespace);
  expect(current.protocol).toBe(previous.protocol);
  expect(current.linkGroup).not.toBe(previous.linkGroup);
  expect(current.index).not.toBe(previous.index);
}

async function twoPeers({ backend, phase, revokeInHook }: History) {
  const { dir, readDevice, control, interruptStats } =
    await simulatedManager(backend);
  const url = 'file:' + join(dir, 'wg-easy.db');
  const { store } = await vpnDatabaseFixture(url);
  await store.clients.update(1, { ...a, ipv4Address: '10.8.0.42' });
  await store.clients.insert({
    ...(await store.clients.get(1))!,
    ...b,
    id: 2,
    name: 'B',
    ipv4Address: '10.8.0.11',
    ipv6Address: v6 + '3',
  });
  const observer = createClient({ url });
  onTestFinished(() => observer.close());
  const assignments = await watchAssignments(observer);
  const read = (file: string) => readFile(join(dir, file), 'utf8');
  const filter = async (tool: string) => {
    const listing = await read(tool);
    expect(listing).toContain('-A INPUT -i wg0 -j WG_CLIENTS_wg0');
    expect(listing).toContain('-A FORWARD -i wg0 -j WG_CLIENTS_wg0');
    expect(listing).toMatch(/-A WG_OWNER_[0-9a-f]{16} -j WG_CLIENTS_wg0/);
    expect(listing).not.toContain('client 2:');
    for (const address of ['10.8.0.11/32', '10.91.0.3/32', v6 + '3/128']) {
      expect(listing).not.toContain('-s ' + address);
    }
    return listing.replaceAll(/WG_OWNER_[0-9a-f]{16}/g, 'WG_OWNER');
  };
  const saved = async () => ({
    assignments: await assignments(),
    profiles: [await profile(1), await profile(2)],
    status: lifecycle.interfaceStatus(await store.interfaces.get()),
    health: (await health(requestEvent('http://localhost/api/health'))).status,
    hooks: await read('runs'),
  });
  const observe = async () => ({
    ...(await saved()),
    ...(await readDevice()),
  });
  await control('runs');
  const postDown = phase === 'postDown' || phase === 'blockedRestore';
  const hook = [
    'echo original >> "$WG_TEST_HOST/runs"',
    phase === 'preDown' || postDown
      ? 'echo 51901 > "$WG_TEST_HOST/occupied"'
      : '',
    // The conflict blocks replacement. A second failure can also prevent
    // binding the previous port when the manager attempts restoration.
    phase === 'blockedRestore'
      ? 'echo before:bind > "$WG_TEST_HOST/fault"'
      : '',
    revokeInHook
      ? `node -e 'new (require("node:sqlite").DatabaseSync)(process.env.WG_TEST_HOST + "/wg-easy.db").exec("UPDATE clients_table SET enabled=0 WHERE id=2")'`
      : '',
  ]
    .filter(Boolean)
    .join(' && ');
  await store.hooks.update({
    postUp: '',
    preDown: postDown ? '' : hook,
    postDown: postDown ? hook : '',
  });
  // Exercise an independent MTU and one coupled to staged transport
  // across the same clean, rejected and recovered histories.
  WG_ENV.WG_KIND = backend === 'kernel' ? 'amneziawg' : 'wireguard';
  await store.interfaces.update({
    routingTable: '600',
    firewallEnabled: true,
    h1: '5',
    h2: '6',
    h3: '7',
    h4: '8',
  });
  await lifecycle.start();
  return {
    control,
    interruptStats,
    store,
    read,
    saved,
    observe,
    filter,
  };
}

async function stage(history: History) {
  const host = await twoPeers(history);
  const { store, observe } = host;
  const original = await observe();
  expect(original.peers.toSorted()).toEqual([originalA, originalB].sort());
  expect(original).toMatchObject({
    assignments: [
      { id: 1, ipv4: '10.8.0.42', ipv6: v6 + '2', enabled: 1, writes: 0 },
      { id: 2, ipv4: '10.8.0.11', ipv6: v6 + '3', enabled: 1, writes: 0 },
    ],
    profiles: [
      { address: [`Address = 10.8.0.42/32, ${v6}2/128`] },
      { address: [`Address = 10.8.0.11/32, ${v6}3/128`] },
    ],
    gateways: ['10.8.0.1/24', v6 + '1/112'],
    port: 51820,
    mtu: 1420,
    health: 204,
    hooks: '',
  });
  // Only a restored generation can run this hook before the new network serves.
  await lifecycle.commit(
    (tx) =>
      tx.hooks.update({
        preDown: 'echo successor >> "$WG_TEST_HOST/runs"',
        postDown: '',
      }),
    'live'
  );
  const network = await store.interfaces.get();
  const settings = {
    ...interfaceUpdateSchemas[WG_ENV.WG_KIND].parse(network),
    ...(WG_ENV.WG_KIND === 'amneziawg' ? { s4: 32 } : {}),
    port: 51901,
    mtu: 1372,
  };
  await lifecycle.commitInterface(settings);
  const pools = {
    ipv4Cidr: '10.91.0.0/24',
    ipv6Cidr: network.ipv6Cidr,
  };
  await lifecycle.stageCidrs(pools);
  const saveGateway = () =>
    lifecycle.commitClient(admin, (tx) =>
      tx.clients.update(1, { serverAllowedIps: ['0.0.0.0/0'] })
    );
  await saveGateway();
  const { revokeInHook } = history;
  if (!revokeInHook) {
    await clients.apply(admin, 2, 'disable');
  }
  const staged = await observe();
  const revoked = [
    original.assignments[0],
    { ...original.assignments[1], enabled: 0 },
  ];
  // Shared parameters can be downloaded immediately. The addresses
  // remain unchanged until the replacement is verified and published.
  const padded = WG_ENV.WG_KIND === 'amneziawg';
  expect(staged).toEqual({
    ...original,
    assignments: revokeInHook ? original.assignments : revoked,
    peers: revokeInHook ? original.peers : [originalA],
    profiles: padded
      ? original.profiles.map(({ address }) =>
          expect.objectContaining({ address, padding: '32' })
        )
      : original.profiles,
    mtu: padded ? 1420 : 1372,
    status: expect.objectContaining({
      restartRequired: true,
      syncReason: undefined,
      pendingFields: expect.arrayContaining(['ipv4Cidr', 'port']),
    }),
  });
  return { ...host, staged, revoked, settings, pools, saveGateway };
}

type Staged = Awaited<ReturnType<typeof stage>>;

async function rejectTwice({ phase }: History, host: Staged) {
  const { control, read, observe, saved, staged, revoked, filter } = host;
  let serving = staged.generation;
  if (phase === 'clean') {
    return serving;
  }
  if (phase === 'early') {
    await control('occupied', '51901');
  }
  for (const attempt of [1, 2]) {
    if (phase === 'blockedRestore') {
      await expect(lifecycle.restart()).rejects.toMatchObject({
        outcome: { generation: 'absent', ready: false },
      });
      await expect(read('link.json')).rejects.toMatchObject({ code: 'ENOENT' });
      expect(await saved()).toMatchObject({
        assignments: revoked,
        profiles: staged.profiles,
        health: 503,
        status: { restartRequired: true },
        hooks: 'original\n',
      });
      expect((await read('occupied')).trim()).toBe('51901');
      continue;
    }
    const restored = phase === 'postDown' && attempt === 1;
    await expect(lifecycle.restart()).rejects.toMatchObject({
      message: expect.stringContaining('listen port'),
      outcome: {
        generation: restored ? 'restored' : 'retained',
        accessConfirmed: true,
      },
    });
    const rejected = await observe();
    if (restored) {
      expectReplacement(rejected.generation, serving);
      serving = rejected.generation;
    }
    expect(rejected, 'attempt ' + attempt).toEqual({
      ...staged,
      generation: serving,
      assignments: revoked,
      peers: [originalA],
      health: phase === 'preDown' ? 503 : 204,
      hooks: phase === 'early' ? '' : 'original\n',
      status: expect.objectContaining({
        restartRequired: true,
        restartReason: expect.stringContaining('listen port'),
        syncReason: undefined,
      }),
    });
    expect(await filter('iptables')).toContain('-s 10.8.0.42/32');
    expect(await filter('ip6tables')).toContain('-s ' + v6 + '2/128');
  }
  await control('occupied');
  await control('fault');
  return serving;
}

async function replay(history: History, interrupt = false) {
  const host = await stage(history);
  const { phase, backend } = history;
  const { read, control, filter, observe, interruptStats } = host;
  const serving = await rejectTwice(history, host);
  if (interrupt) {
    const removed = await interruptStats();
    if (backend === 'userspace') {
      expect(removed).toEqual(serving);
    }
    expect(await lifecycle.tunnelReady()).toBe(false);
    await lifecycle.maintain();
  } else {
    await lifecycle.restart();
  }
  // The simulator has no packet engine. Supply a traffic sample on A and
  // verify that ordinary saves and maintenance preserve its live counters.
  const link = JSON.parse(await read('link.json'));
  const peer = link.Device.Peers[0];
  expect(Buffer.from(peer.PublicKey).toString('base64')).toBe(a.publicKey);
  peer.ReceiveBytes += 1200;
  peer.TransmitBytes += 900;
  await control('link.json', JSON.stringify(link));
  const published = async () => ({
    defaultTable: JSON.parse(await read('link.json')).Defaults?.['0.0.0.0/0'],
    ...(await observe()),
    traffic: await lifecycle.peerStats('wg0'),
    ipv4: await filter('iptables'),
    ipv6: await filter('ip6tables'),
  });
  const active = await published();
  expectReplacement(active.generation, serving);
  expect(active).toMatchObject({
    defaultTable: 600,
    assignments: [
      { id: 1, ipv4: '10.91.0.2', ipv6: v6 + '2', enabled: 1, writes: 1 },
      { id: 2, ipv4: '10.91.0.3', ipv6: v6 + '3', enabled: 0, writes: 1 },
    ],
    profiles: [
      { address: [`Address = 10.91.0.2/32, ${v6}2/128`] },
      { address: [`Address = 10.91.0.3/32, ${v6}3/128`] },
    ],
    peers: [`${a.publicKey} 0.0.0.0/0 10.91.0.2/32 ${v6}2/128`],
    traffic: [{ publicKey: a.publicKey, transferRx: 1200, transferTx: 900 }],
    ipv4: expect.stringContaining('-s 10.91.0.2/32'),
    ipv6: expect.stringContaining('-s ' + v6 + '2/128'),
    gateways: ['10.91.0.1/24', v6 + '1/112'],
    port: 51901,
    mtu: 1372,
    ...(WG_ENV.WG_KIND === 'amneziawg' ? { padding: 32 } : {}),
    status: {
      restartRequired: false,
      pendingFields: [],
      syncReason: undefined,
    },
    health: 204,
    hooks: phase === 'postDown' ? 'original\nsuccessor\n' : 'original\n',
  });
  await lifecycle.commitInterface(host.settings);
  expect(await published()).toEqual(active);
  await lifecycle.stageCidrs(host.pools);
  expect(await published()).toEqual(active);
  await host.saveGateway();
  expect(await published()).toEqual(active);
  await lifecycle.maintain();
  expect(await published()).toEqual(active);
  await lifecycle.stop();
  const { generation: _generation, hooks: _hooks, ...effective } = active;
  return effective;
}

test.each([
  { phase: 'early', backend: 'kernel', revokeInHook: false },
  { phase: 'preDown', backend: 'kernel', revokeInHook: false },
  { phase: 'postDown', backend: 'kernel', revokeInHook: false },
  { phase: 'blockedRestore', backend: 'kernel', revokeInHook: false },
  { phase: 'preDown', backend: 'userspace', revokeInHook: true },
  { phase: 'postDown', backend: 'userspace', revokeInHook: true },
] as const)(
  'activates gateway A after two listener rejections ($phase, $backend, revoke B in hook=$revokeInHook)',
  { timeout: 30000 },
  async (history) => {
    const clean = await replay({
      backend: history.backend,
      phase: 'clean',
      revokeInHook: false,
    });
    expect(await replay(history), 'warm retry').toEqual(clean);
    expect(await replay(history, true), 'fresh manager').toEqual(clean);
  }
);
