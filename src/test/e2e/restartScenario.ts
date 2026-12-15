import type { APIRequestContext } from '@playwright/test';

import { type App, type admin, expect } from './fixtures';

const iface = '/api/admin/interface';
const manual = '10.8.0.42';
const replacement = '10.91.0.2';
const hooks = { preUp: '', postUp: '', preDown: '', postDown: '' };

function readAddressQuery(id: number) {
  expect(Number.isSafeInteger(id), 'client ID').toBe(true);
  return `const db = new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db", { readOnly: true });
    const row = db.prepare("SELECT ipv4_address FROM clients_table WHERE id = ?").get(${id});
    if (!row) throw new Error("Missing SQLite client ${id}");
    console.log(row.ipv4_address);`;
}

export async function generation(app: App) {
  const [boot, net, index, group, flags] = (
    await app.shell(`cat /proc/sys/kernel/random/boot_id
readlink /proc/self/ns/net
cat /sys/class/net/wg0/ifindex /sys/class/net/wg0/netdev_group /sys/class/net/wg0/flags`)
  ).split('\n');
  expect(boot, 'Linux boot ID').toMatch(/^[a-f0-9-]{36}$/);
  expect(net, 'network namespace').toMatch(/^net:\[\d+\]$/);
  expect(index, 'wg0 interface index').toMatch(/^[1-9]\d*$/);
  expect(group, 'wg0 generation marker').toMatch(/^-?\d+$/);
  expect(Number(flags) & 1, 'wg0 must be up').toBe(1);
  // sysfs can print a signed value for the 32-bit link group.
  const linkGroup = Number(group) >>> 0;
  expect(linkGroup, 'wg0 must have a generation marker').not.toBe(0);
  const identity = {
    namespace: `${boot}/${net}`,
    index: Number(index),
    linkGroup,
  };
  const journal = JSON.parse(
    await app.read('/etc/wireguard/.wg-easy/go-hooks-wg0')
  );
  expect(journal, 'journal must identify the live wg0').toMatchObject(identity);
  return identity;
}

type Generation = Awaited<ReturnType<typeof generation>>;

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
  const addresses = (address: string) => [
    address + '/32',
    peer.ipv6Address + '/128',
  ];

  async function expectLive(
    address: string,
    port: number,
    sites: string[] = []
  ) {
    const identity = await generation(app);
    expect(await app.show('listen-port')).toBe(String(port));
    expect(await app.peers()).toEqual([peer.publicKey]);
    const [key, ...allowed] = (await app.show('allowed-ips')).split(/[\s,]+/);
    expect(key, 'peer with allowed addresses').toBe(peer.publicKey);
    expect(allowed.sort(), 'live allowed addresses').toEqual(
      [...addresses(address), ...sites].sort()
    );
    return identity;
  }

  async function expectPublished(address: string, ready: boolean) {
    expect(await savedAddress(), 'SQLite client address').toBe(address);
    const profile = await api.download(client);
    expect(
      profile.split('\n').filter((line) => line.startsWith('Address'))
    ).toEqual(['Address = ' + addresses(address).join(', ')]);
    expect((await request.get('/api/health')).status()).toBe(ready ? 204 : 503);
  }

  const expectPreviousNetwork = () => expectLive(manual, saved.port);
  const expectProposedNetwork = (sites?: string[]) =>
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
      expect(serving.linkGroup).not.toBe(original.linkGroup);
    }
    expect(await reject()).toEqual(serving);
    return serving;
  }

  async function arm(phase: 'preDown' | 'postDown', command: string) {
    await app.shell(': > /tmp/runs');
    await api.post('/api/admin/hooks', {
      ...hooks,
      [phase]: `echo ran >> /tmp/runs && ${command}`,
    });
    await api.post(iface + '/restart');
    const original = await generation(app);
    await api.post('/api/admin/hooks', hooks);
    return original;
  }

  async function stageNetwork() {
    await api.post(iface, { ...saved, port: proposedPort });
    await api.post(iface + '/cidr', {
      ipv4Cidr: '10.91.0.0/24',
      ipv6Cidr: saved.ipv6Cidr,
    });
  }

  async function stage(phase: 'preDown' | 'postDown', command: string) {
    const original = await arm(phase, command);
    await stageNetwork();
    expect((await api.json(iface)).restartRequired).toBe(true);
    await expectPublished(manual, true);
    expect(await expectPreviousNetwork()).toEqual(original);
    expect(await app.read('/tmp/runs')).toBe('');
    return original;
  }

  async function expectActivated(previous: Generation, sites?: string[]) {
    const current = await expectProposedNetwork(sites);
    expect(current.namespace).toBe(previous.namespace);
    expect(current.linkGroup).not.toBe(previous.linkGroup);
    expect(await app.read('/tmp/runs')).toBe('ran');
    return current;
  }

  async function expectReplacement(previous: Generation, sites?: string[]) {
    await expectPublished(replacement, true);
    await expectActivated(previous, sites);
    expect((await api.json(iface)).restartRequired).toBe(false);
  }

  return {
    client,
    peer,
    arm,
    stageNetwork,
    stage,
    readAddress,
    savedAddress,
    expectRejected,
    expectRejectedTwice,
    expectPreviousNetwork,
    expectProposedNetwork,
    expectActivated,
    expectReplacement,
  };
}
