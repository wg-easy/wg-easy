import type { APIRequestContext } from '@playwright/test';

import { profileAddresses, watchPublications } from '../helpers/lifecycleModel';

import { type App, type admin, expect } from './fixtures';

const iface = '/api/admin/interface';
const manual = '10.8.0.42';
const replacement = '10.91.0.2';
const hooks = { preUp: '', postUp: '', preDown: '', postDown: '' };

const idlePort = 51902;
export const releasePort = `wg set wg-holder listen-port ${idlePort}`;

export async function startPortHolder(app: App, port = idlePort) {
  // Never let Linux choose the staged port before the intended fault.
  await app.shell(`(ip link add wg-holder type wireguard || wireguard-go wg-holder) &&
    wg set wg-holder listen-port ${port} && ip link set wg-holder up`);
}

function readAddressQuery(id: number) {
  expect(Number.isSafeInteger(id), 'client ID').toBe(true);
  return `const db = new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db", { readOnly: true });
    const row = db.prepare("SELECT ipv4_address, ipv6_address FROM clients_table WHERE id = ?").get(${id});
    if (!row) throw new Error("Missing SQLite client ${id}");
    console.log(row.ipv4_address);`;
}

export async function generation(
  app: App,
  { up = true, record = '/etc/wireguard/.wg-easy/go-hooks-wg0' } = {}
) {
  const [boot, net, index, group, flags, ...link] = (
    await app.shell(`cat /proc/sys/kernel/random/boot_id
readlink /proc/self/ns/net
cat /sys/class/net/wg0/ifindex /sys/class/net/wg0/netdev_group /sys/class/net/wg0/flags
ip -details -json link show dev wg0`)
  ).split('\n');
  expect(boot, 'Linux boot ID').toMatch(/^[a-f0-9-]{36}$/);
  expect(net, 'network namespace').toMatch(/^net:\[\d+\]$/);
  expect(index, 'wg0 interface index').toMatch(/^[1-9]\d*$/);
  expect(group, 'wg0 generation marker').toMatch(/^-?\d+$/);
  expect(Boolean(Number(flags) & 1), 'wg0 up flag').toBe(up);
  // sysfs can print a signed value for the 32-bit link group.
  const linkGroup = Number(group) >>> 0;
  expect(linkGroup, 'wg0 must have a generation marker').not.toBe(0);
  const identity = {
    namespace: `${boot}/${net}`,
    index: Number(index),
    linkGroup,
  };
  const journal = JSON.parse(await app.read(record));
  expect(journal, 'journal must identify the live wg0').toMatchObject(identity);
  const kind = JSON.parse(link.join('\n'))[0].linkinfo.info_kind;
  const protocol = journal.environment.amnezia ? 'amneziawg' : 'wireguard';
  if (kind === 'tun') {
    await app.execServer(['test', '-S', `/var/run/${protocol}/wg0.sock`]);
  } else {
    expect(kind, 'kernel VPN protocol').toBe(protocol);
  }
  return { ...identity, protocol } as const;
}

type Generation = Awaited<ReturnType<typeof generation>>;
type Grants = string[] | 'disabled';

export async function gateways(app: App): Promise<string[]> {
  // iproute2 can emit an empty object for a TUN link-local address when
  // filtering by scope on the command line.
  const [link] = JSON.parse(await app.shell('ip -json address show dev wg0'));
  const addresses = link.addr_info
    .filter(({ scope }: { scope: string }) => scope === 'global')
    .map(
      ({ local, prefixlen }: { local: string; prefixlen: number }) =>
        `${local}/${prefixlen}`
    );
  return addresses.sort();
}

export async function expectGateways(app: App, expected: string[]) {
  expect(await gateways(app), 'live gateway prefixes').toEqual(expected);
}

export async function restartScenario(
  app: App,
  api: Awaited<ReturnType<typeof admin>>,
  request: APIRequestContext,
  proposedPort = 51901
) {
  const saved = await api.json(iface);
  const client = await api.create('Peer with a manual address');
  const peer = await api.json(client);
  await api.post(client, { ...peer, ipv4Address: manual });
  const readAddress = readAddressQuery(peer.id);
  const savedAddress = () => app.execServer(['node', '-e', readAddress]);
  // Full client forms rewrite the current address once. Account for each
  // intentional edit without hiding an identical write during restart.
  let clientEdits = 0;
  async function editClient(data: object, status = 200) {
    const before = await allocation();
    const response = await request.post(client, { headers: api.headers, data });
    expect(response.status()).toBe(status);
    clientEdits++;
    expect(await allocation(), 'client form rewrites its address once').toEqual(
      before
    );
  }

  async function allocation() {
    const output = await app.execServer([
      'node',
      '-e',
      `${readAddress}
      console.log(row.ipv6_address);
      console.log(db.prepare("SELECT count(*) AS n FROM publications").get().n);`,
    ]);
    const [address, ipv6, count] = output.split('\n');
    if (!address || !count) {
      throw new Error('Missing SQLite address or publication count');
    }
    expect(ipv6, 'SQLite IPv6 address').toBe(peer.ipv6Address);
    return { address, publications: Number(count) - clientEdits };
  }
  const addresses = (address: string) => [
    address + '/32',
    peer.ipv6Address + '/128',
  ];

  async function expectLive(address: string, port: number, sites: Grants = []) {
    const identity = await generation(app);
    await expectGateways(app, [
      address === manual ? '10.8.0.1/24' : '10.91.0.1/24',
      'fdcc:ad94:bacf:61a4::cafe:1/112',
    ]);
    expect(await app.show('listen-port')).toBe(String(port));
    if (sites === 'disabled') {
      expect(await app.peers()).toEqual([]);
      return identity;
    }
    expect(await app.peers()).toEqual([peer.publicKey]);
    const [key, ...allowed] = (await app.show('allowed-ips')).split(/[\s,]+/);
    expect(key, 'peer with allowed addresses').toBe(peer.publicKey);
    expect(allowed.sort(), 'live allowed addresses').toEqual(
      [...addresses(address), ...sites].sort()
    );
    return identity;
  }

  async function expectPublished(address: string, ready: boolean) {
    expect(await allocation(), 'SQLite client allocation').toEqual({
      address,
      publications: address === manual ? 0 : 1,
    });
    expect(profileAddresses(await api.download(client))).toEqual([
      'Address = ' + addresses(address).join(', '),
    ]);
    expect((await request.get('/api/health')).status()).toBe(ready ? 204 : 503);
  }

  const expectPreviousNetwork = () => expectLive(manual, 51820);
  const expectProposedNetwork = (sites?: Grants) =>
    expectLive(replacement, proposedPort, sites);

  async function expectRejected({
    ready,
    hookRan = true,
  }: {
    ready: boolean;
    hookRan?: boolean;
  }) {
    const response = await request.post(iface + '/restart', {
      headers: api.headers,
    });
    expect(
      response.status(),
      'restart must be rejected'
    ).toBeGreaterThanOrEqual(400);
    const status = await api.json(iface);
    expect(status.restartRequired).toBe(true);
    expect(status.restartReason).toBeTruthy();
    await expectPublished(manual, ready);
    expect(await app.read('/tmp/runs')).toBe(hookRan ? 'ran' : '');
  }

  async function expectRejectedTwice(
    phase: 'preDown' | 'postDown',
    original: Generation,
    observe: () => Promise<Generation>
  ) {
    const reject = async () => {
      await expectRejected({ ready: phase === 'postDown' });
      return observe();
    };
    const serving = await reject();
    if (phase === 'preDown') {
      expect(serving).toEqual(original);
    } else {
      expect(serving.namespace).toBe(original.namespace);
      expect(serving.protocol).toBe(original.protocol);
      expect(serving.linkGroup).not.toBe(original.linkGroup);
    }
    expect(await reject()).toEqual(serving);
    return serving;
  }

  let downHook = '';
  async function arm(
    phase: 'preDown' | 'postDown',
    command: string,
    { postDown = '', preUp = '' } = {}
  ) {
    clientEdits = 0;
    downHook = command && `echo ran >> /tmp/runs && ${command}`;
    await app.sqlite('db.exec(process.argv[1])', watchPublications(peer.id));
    await app.shell(': > /tmp/runs');
    await api.post('/api/admin/hooks', {
      ...hooks,
      postDown,
      [phase]: downHook,
    });
    await api.post(iface + '/restart');
    const original = await generation(app);
    await api.post('/api/admin/hooks', { ...hooks, preUp });
    return original;
  }

  async function stageNetwork() {
    await api.post(iface, { ...saved, port: proposedPort });
    await api.post(iface + '/cidr', {
      ipv4Cidr: '10.91.0.0/24',
      ipv6Cidr: saved.ipv6Cidr,
    });
  }

  async function stage(
    phase: 'preDown' | 'postDown',
    command: string,
    repair?: { postDown?: string; preUp?: string }
  ) {
    const original = await arm(phase, command, repair);
    await stageNetwork();
    expect((await api.json(iface)).restartRequired).toBe(true);
    await expectPublished(manual, true);
    expect(await expectPreviousNetwork()).toEqual(original);
    expect(await app.read('/tmp/runs')).toBe('');
    return original;
  }

  async function expectActivated(previous: Generation, sites?: Grants) {
    const current = await expectProposedNetwork(sites);
    expect(current.namespace).toBe(previous.namespace);
    expect(current.protocol).toBe(previous.protocol);
    expect(current.linkGroup).not.toBe(previous.linkGroup);
    expect(await app.read('/tmp/runs')).toBe(downHook ? 'ran' : '');
    return current;
  }

  async function expectReplacement(previous: Generation, sites?: Grants) {
    await expectPublished(replacement, true);
    await expectActivated(previous, sites);
    const status = await api.json(iface);
    expect(status.restartRequired).toBe(false);
    expect(status.pendingFields).toEqual([]);
    expect(status.restartReason).toBeUndefined();
    expect(status.syncReason).toBeUndefined();
  }

  return {
    client,
    peer,
    editClient,
    arm,
    stageNetwork,
    stage,
    readAddress,
    savedAddress,
    allocation,
    expectRejected,
    expectRejectedTwice,
    expectPreviousNetwork,
    expectProposedNetwork,
    expectActivated,
    expectReplacement,
  };
}
