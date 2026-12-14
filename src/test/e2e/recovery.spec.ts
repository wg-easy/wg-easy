import type { APIRequestContext } from '@playwright/test';

import { admin, expect, test } from './fixtures';
import { clientCard, goto, login } from './helpers';

const iface = '/api/admin/interface';
const record = '/etc/wireguard/.wg-easy/go-hooks-wg0';

function stagedSubnet(ipv6Cidr: string) {
  return { ipv4Cidr: '10.91.0.0/24', ipv6Cidr };
}

async function liveHookPid(
  app: {
    read(path: string): Promise<string>;
    execServer(args: string[]): Promise<string>;
  },
  path: string
) {
  let pid = '';
  await expect(async () => {
    pid = await app.read(path);
    expect(pid).toMatch(/^[1-9]\d*$/);
    await app.execServer(['kill', '-0', pid]);
  }).toPass({ timeout: 10_000 });
  return pid;
}

test.use({ keepNamespace: true, ipv6: true });

test('preserves a manual address when cold recovery blocks socket cleanup for the kernel driver', async ({
  app,
  api: { post, json, create },
}) => {
  const link = await app.execServer(['ip', '-details', 'link', 'show', 'wg0']);
  test.skip(link.includes('tun type tun'), 'Requires kernel WireGuard');
  const client = await create('Peer with a saved manual address');
  const peer = await json(client);
  await post(client, { ...peer, ipv4Address: '10.8.0.42' });
  const stage = '/var/run/amneziawg/.wg-easy';
  await post('/api/admin/hooks', {
    preUp: 'true',
    postUp: '',
    preDown: '',
    postDown: `if test -f /tmp/block-recovery; then rm /tmp/block-recovery && mkdir -p ${stage} && rmdir ${stage} && touch ${stage}; fi`,
  });
  await post(iface + '/restart');
  await post(iface + '/cidr', stagedSubnet((await json(iface)).ipv6Cidr));
  await app.execServer(['touch', '/tmp/block-recovery']);
  await app.stopProcess('KILL');
  await app.startProcess();
  await expect(async () => {
    expect((await json(iface)).restartReason).toContain(stage);
  }).toPass({ timeout: 10_000 });
  await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  await app.execServer(['rm', stage]);
  await post(iface + '/restart');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.peers()).toEqual([peer.publicKey]);
  expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
});

test('preserves the manual address when PostDown assigns the interface name to another link', async ({
  app,
  api: { post, json, create },
}) => {
  const saved = await json(iface);
  const client = await create('Peer with a staged subnet');
  const peer = await json(client);
  await post(client, { ...peer, ipv4Address: '10.8.0.42' });
  await post('/api/admin/hooks', {
    preUp: 'true',
    postUp: '',
    preDown: '',
    postDown:
      'if test -f /tmp/take-name; then ip link add %i type dummy && cat /sys/class/net/%i/ifindex > /tmp/foreign-index; fi',
  });
  await post(iface + '/restart');
  await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
  await app.execServer(['touch', '/tmp/take-name']);
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(
    await app.read('/tmp/foreign-index')
  );
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  await app.shell('rm /tmp/take-name && ip link del wg0');
  await post(iface + '/restart');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.peers()).toEqual([peer.publicKey]);
});

test.describe('AmneziaWG socket recovery', () => {
  test.use({ backend: 'awg' });

  test.beforeEach(async ({ app }) => {
    const link = await app.execServer([
      'ip',
      '-details',
      'link',
      'show',
      'wg0',
    ]);
    test.skip(!link.includes('tun type tun'), 'Requires userspace AmneziaWG');
  });

  for (const kind of ['amneziawg', 'wireguard'] as const) {
    test(`retains the serving daemon when PreDown occupies a freed ${kind} staging name`, async ({
      app,
      api: { post, json, create },
    }) => {
      const client = await create('Peer with a staged subnet');
      const peer = await json(client);
      await post(client, { ...peer, ipv4Address: '10.8.0.42' });
      // The inherited listener retains its original bound address after unlink.
      const servingStage = await app.shell(
        "awk '$NF ~ /amneziawg\\/\\.wg-easy\\/wgt/ { print $NF; exit }' /proc/net/unix"
      );
      expect(servingStage).toMatch(
        /^\/var\/run\/amneziawg\/\.wg-easy\/wgt[0-9a-f]+$/
      );
      const staging = servingStage.replace('/amneziawg/', '/' + kind + '/');
      await post('/api/admin/hooks', {
        preUp: '',
        postUp: '',
        preDown: `if test -f /tmp/take-stage; then rm /tmp/take-stage && mkdir -p /var/run/${kind}/.wg-easy && printf 'operator' > ${staging}; fi`,
        postDown: 'true',
      });
      await post(iface + '/restart');
      const index = await app.read('/sys/class/net/wg0/ifindex');
      await post(iface + '/cidr', stagedSubnet((await json(iface)).ipv6Cidr));
      await app.execServer(['touch', '/tmp/take-stage']);
      await expect(post(iface + '/restart')).rejects.toThrow();
      expect(await app.read(staging)).toBe('operator');
      expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(index);
      expect(await app.peers()).toEqual([peer.publicKey]);
      expect((await json(client)).ipv4Address).toBe('10.8.0.42');
      await app.execServer(['rm', staging]);
      await post(iface + '/restart');
      expect((await json(client)).ipv4Address).toBe('10.91.0.2');
      expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
    });
  }

  for (const phase of ['preDown', 'postDown'] as const) {
    test(`preserves a manual address when ${phase} moves socket staging across filesystems`, async ({
      app,
      api: { post, json, create },
    }) => {
      const client = await create('Peer with cross-mount socket staging');
      const peer = await json(client);
      await post(client, { ...peer, ipv4Address: '10.8.0.42' });
      const stage = '/var/run/amneziawg/.wg-easy';
      await post('/api/admin/hooks', {
        preUp: 'true',
        postUp: '',
        preDown: '',
        postDown: '',
        [phase]: `if test -f /tmp/move-stage; then rm /tmp/move-stage && rmdir ${stage} && ln -s /dev/shm/wg-stage ${stage}; fi`,
      });
      await post(iface + '/restart');
      const index = await app.read('/sys/class/net/wg0/ifindex');
      await post(iface + '/cidr', stagedSubnet((await json(iface)).ipv6Cidr));
      await app.shell('mkdir /dev/shm/wg-stage && touch /tmp/move-stage');
      await expect(post(iface + '/restart')).rejects.toThrow();
      expect((await json(client)).ipv4Address).toBe('10.8.0.42');
      if (phase === 'preDown') {
        expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(index);
        expect(await app.peers()).toEqual([peer.publicKey]);
      } else {
        await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
      }
      await app.execServer(['unlink', stage]);
      await post(iface + '/restart');
      expect((await json(client)).ipv4Address).toBe('10.91.0.2');
      expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
    });
  }

  test('preserves a manual address when PostDown occupies the public userspace socket', async ({
    app,
    api: { post, json, create },
  }) => {
    const client = await create('Peer with a staged subnet');
    const peer = await json(client);
    await post(client, { ...peer, ipv4Address: '10.8.0.42' });
    const socket = '/var/run/amneziawg/wg0.sock';
    await post('/api/admin/hooks', {
      preUp: 'true',
      postUp: '',
      preDown: '',
      postDown: `if test -f /tmp/take-socket; then ln /var/run/amneziawg/operator ${socket}; fi`,
    });
    await post(iface + '/restart');
    await post(iface + '/cidr', stagedSubnet((await json(iface)).ipv6Cidr));
    await app.shell('touch /var/run/amneziawg/operator /tmp/take-socket');
    await expect(post(iface + '/restart')).rejects.toThrow();
    await app.shell(`test /var/run/amneziawg/operator -ef ${socket}`);
    await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
    expect((await json(client)).ipv4Address).toBe('10.8.0.42');
    await app.execServer(['rm', socket, '/tmp/take-socket']);
    await post(iface + '/restart');
    expect((await json(client)).ipv4Address).toBe('10.91.0.2');
    expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
  });
});

test('preserves the serving peer when PreDown removes the route to a cached passive endpoint', async ({
  app,
  api: { post, json, create },
}) => {
  const saved = await json(iface);
  const client = await create('Silent roaming peer');
  const peer = await json(client);
  await post(client, { ...peer, ipv4Address: '10.8.0.42' });
  await post(iface, { ...saved, mtu: 1400 });
  const endpoint = '10.91.0.99';
  const route = endpoint + '/32 dev eth0';
  const journal = '/etc/wireguard/.wg-easy/go-learned-wg0';
  await app.shell('ip route add ' + route);
  await post('/api/admin/hooks', {
    preUp: '',
    postUp: '',
    preDown: `if test -f /tmp/remove-route; then rm ${journal} /tmp/remove-route && ip route del ${route}; fi`,
    postDown: '',
  });
  await app.execServer([
    'wg',
    'set',
    'wg0',
    'peer',
    peer.publicKey,
    'endpoint',
    endpoint + ':51821',
  ]);
  await app.stopProcess('TERM');
  await app.startProcess();
  await expect(async () => {
    expect(await app.peers()).toEqual([peer.publicKey]);
  }).toPass({ timeout: 10_000 });
  expect(await app.show('endpoints')).toContain('(none)');
  expect(await app.read(journal)).toContain(endpoint);
  const index = await app.read('/sys/class/net/wg0/ifindex');
  await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
  await app.execServer(['touch', '/tmp/remove-route']);
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(index);
  expect(await app.peers()).toEqual([peer.publicKey]);
  await app.shell('ip route add ' + route);
  await post(iface + '/restart');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
});

test('preserves the serving peer and manual address while a host chain references its filter', async ({
  app,
  api: { post, json, create },
}) => {
  const saved = await json(iface);
  const client = await create('Peer with an operator filter');
  const peer = await json(client);
  await post(client, { ...peer, ipv4Address: '10.8.0.42' });
  await post(iface, { ...saved, firewallEnabled: true });
  await post('/api/admin/hooks', {
    preUp: '',
    postUp: '',
    preDown: '',
    postDown: 'true',
  });
  await post(iface + '/restart');
  await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
  const index = await app.read('/sys/class/net/wg0/ifindex');
  await app.shell(
    'ip6tables -N host_filter && ip6tables -A host_filter -g WG_CLIENTS_wg0'
  );
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(index);
  expect(await app.peers()).toEqual([peer.publicKey]);
  await app.execServer([
    'ip6tables',
    '-D',
    'host_filter',
    '-g',
    'WG_CLIENTS_wg0',
  ]);
  await post(iface + '/restart');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
});

for (const start of ['warm', 'cold'] as const) {
  test(`preserves a manual address when ${start} startup cannot read the learned endpoints`, async ({
    app,
    api: { post, json, create },
  }) => {
    const saved = await json(iface);
    const client = await create('Peer with a remembered endpoint');
    const peer = await json(client);
    await post(client, { ...peer, ipv4Address: '10.8.0.42' });
    await post('/api/admin/hooks', {
      preUp: 'true',
      postUp: '',
      preDown: '',
      postDown: '',
    });
    await post(iface + '/restart');
    await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
    const index = await app.read('/sys/class/net/wg0/ifindex');
    if (start === 'cold') {
      await app.stopProcess('TERM');
    }
    const snapshot =
      '/etc/wireguard/.wg-easy/go-learned-' +
      (start === 'cold' ? 'wg0' : 'old0');
    await app.shell(`umask 077; printf '{' > ${snapshot}`);
    if (start === 'cold') {
      await app.startProcess();
      await expect(async () => {
        expect((await json(iface)).restartReason).toContain('unexpected EOF');
      }).toPass({ timeout: 10_000 });
    } else {
      await expect(post(iface + '/restart')).rejects.toThrow();
      expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(index);
      expect(await app.peers()).toEqual([peer.publicKey]);
    }
    expect((await json(client)).ipv4Address).toBe('10.8.0.42');
    await app.execServer(['rm', snapshot]);
    await post(iface + '/restart');
    expect((await json(client)).ipv4Address).toBe('10.91.0.2');
    expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
  });
}

test('preserves a manual address while the server configuration export is blocked', async ({
  app,
  api: { post, json, create },
}) => {
  const saved = await json(iface);
  const client = await create('Client with a manual address');
  const peer = await json(client);
  await post(client, { ...peer, ipv4Address: '10.8.0.42' });
  await post('/api/admin/hooks', {
    preUp: 'true',
    postUp: '',
    preDown: '',
    postDown: '',
  });
  await post(iface + '/restart');
  await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
  const originalIndex = await app.read('/sys/class/net/wg0/ifindex');
  await app.shell(
    'cd /etc/wireguard && mv wg0.conf saved.conf && mkdir wg0.conf'
  );
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(originalIndex);
  expect(await app.peers()).toEqual([peer.publicKey]);

  await app.stopProcess('TERM');
  await app.startProcess();
  await expect(async () => {
    expect((await json(iface)).restartReason).toContain('wg0.conf');
  }).toPass({ timeout: 10_000 });
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  await app.execServer(['rmdir', '/etc/wireguard/wg0.conf']);
  await post(iface + '/restart');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
});

for (const [feature, match] of [
  ['routed replies', 'conntrack'],
  ['an automatic gateway', 'addrtype'],
] as const) {
  test(`preserves a manual address when PostDown removes the match for ${feature}`, async ({
    app,
    api: { post, json, create },
  }) => {
    const saved = await json(iface);
    const client = await create('Peer with a routed address');
    const peer = await json(client);
    const oldAddress = '10.8.0.42';
    const filtering = match === 'conntrack';
    // The old host becomes a routed site on the replacement. The gateway
    // needs its match on both generations, independently of client filtering.
    const site = filtering ? oldAddress + '/32' : '0.0.0.0/0';
    const extension = '/usr/lib/xtables/libxt_' + match + '.so';
    await post(iface, { ...saved, firewallEnabled: filtering });
    await post(client, {
      ...peer,
      ipv4Address: oldAddress,
      serverAllowedIps: [site],
    });
    await post('/api/admin/hooks', {
      preUp: '',
      postUp: '',
      preDown: '',
      postDown: `if [ -f /tmp/remove-match ]; then mv ${extension} /tmp/match.so && rm /tmp/remove-match; fi`,
    });
    await post(iface + '/restart');
    await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));

    await app.execServer(['touch', '/tmp/remove-match']);
    await expect(post(iface + '/restart')).rejects.toThrow();
    await app.execServer(['test', '-f', '/tmp/match.so']);
    expect((await json(client)).ipv4Address).toBe(oldAddress);
    if (filtering) {
      expect(await app.peers()).toEqual([peer.publicKey]);
    }

    await app.execServer(['mv', '/tmp/match.so', extension]);
    await post(iface + '/restart');
    expect((await json(client)).ipv4Address).toBe('10.91.0.2');
    expect(await app.peers()).toEqual([peer.publicKey]);
    const allowed = await app.show('allowed-ips');
    expect(allowed).toContain(site);
    expect(allowed).toContain('10.91.0.2/32');
  });
}

test('requires a free staged port on warm restart and allows PreUp handoff on cold start', async ({
  app,
  api: { post, json, create },
}) => {
  const client = await create('Peer with a staged port and subnet');
  const peer = await json(client);
  await post(client, { ...peer, ipv4Address: '10.8.0.42' });
  await app.execServer(['wireguard-go', 'wg-port-owner']);
  await app.execServer(['wg', 'set', 'wg-port-owner', 'listen-port', '51901']);
  await post('/api/admin/hooks', {
    preUp: 'wg set wg-port-owner listen-port 51902',
    postUp: '',
    preDown: '',
    postDown: '',
  });
  const saved = await json(iface);
  await post(iface, { ...saved, port: 51901 });
  await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
  const index = await app.read('/sys/class/net/wg0/ifindex');
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(index);
  expect(await app.peers()).toEqual([peer.publicKey]);
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  await app.stopProcess('TERM');
  await app.startProcess();
  await expect(async () => {
    expect(await app.show('listen-port')).toBe('51901');
  }).toPass({ timeout: 10_000 });
  expect(
    await app.execServer(['wg', 'show', 'wg-port-owner', 'listen-port'])
  ).toBe('51902');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
});

function readAddressQuery(id: number) {
  return `const db = new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db", { readOnly: true });
    console.log(db.prepare("SELECT ipv4_address FROM clients_table WHERE id = ?").get(${id}).ipv4_address);`;
}

for (const phase of ['preDown', 'postDown'] as const) {
  test(`rejects a port taken during ${phase} and retries without replaying the hook`, async ({
    app,
    request,
    api: { post, json, create },
  }) => {
    const saved = await json(iface);
    const client = await create('Peer with a manual address');
    const peer = await json(client);
    const address = () =>
      app.execServer(['node', '-e', readAddressQuery(peer.id)]);
    await post(client, { ...peer, ipv4Address: '10.8.0.42' });
    await app.shell(
      '(ip link add wg-holder type wireguard || wireguard-go wg-holder) && ip link set wg-holder up'
    );
    const hooks = { preUp: '', postUp: '', preDown: '', postDown: '' };
    await post('/api/admin/hooks', {
      ...hooks,
      [phase]: 'wg set wg-holder listen-port 51901 && echo ran >> /tmp/runs',
    });
    await post(iface + '/restart');
    const generation = async () => {
      const journal = JSON.parse(await app.read(record));
      expect(String(journal.index)).toBe(
        await app.read('/sys/class/net/wg0/ifindex')
      );
      const group =
        Number(await app.read('/sys/class/net/wg0/netdev_group')) >>> 0;
      expect(group).toBe(journal.linkGroup);
      return group;
    };
    const before = await generation();
    await post('/api/admin/hooks', hooks);
    await post(iface, { ...saved, port: 51901 });
    await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
    await expect(post(iface + '/restart')).rejects.toThrow();
    expect(await address()).toBe('10.8.0.42');
    const serving = await generation();
    expect(serving === before).toBe(phase === 'preDown');
    expect((await request.get('/api/health')).status()).toBe(
      phase === 'preDown' ? 503 : 204
    );
    // The listener still owns the port. A rejected retry must neither
    // replace the surviving generation nor replay a completed down hook.
    await expect(post(iface + '/restart')).rejects.toThrow();
    expect(await generation()).toBe(serving);
    expect(await address()).toBe('10.8.0.42');
    expect(await app.read('/tmp/runs')).toBe('ran');
    expect(JSON.parse(await app.read(record)).addressPlan).toBeUndefined();
    expect(await app.show('listen-port')).toBe(String(saved.port));
    expect(await app.peers()).toEqual([peer.publicKey]);
    expect(await app.show('allowed-ips')).toContain('10.8.0.42/32');
    expect(
      await app.execServer(['wg', 'show', 'wg-holder', 'listen-port'])
    ).toBe('51901');
    await app.execServer(['wg', 'set', 'wg-holder', 'listen-port', '0']);
    await post(iface + '/restart');
    expect(await generation()).not.toBe(serving);
    expect((await request.get('/api/health')).status()).toBe(204);
    expect(await app.peers()).toEqual([peer.publicKey]);
    expect(await address()).toBe('10.91.0.2');
    expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
    expect(await app.show('listen-port')).toBe('51901');
    expect(await app.read('/tmp/runs')).toBe('ran');
  });
}

test('keeps client addresses while the previous listen port is occupied after PostDown', async ({
  app,
  api: { post, json, create },
}) => {
  const saved = await json(iface);
  const client = await create('Staged client');
  const original = (await json(client)).ipv4Address;
  await app.shell(
    '(ip link add wg-holder type wireguard || wireguard-go wg-holder) && ip link set wg-holder up'
  );
  await post('/api/admin/hooks', {
    preUp: '',
    postUp: '',
    preDown: '',
    postDown: 'wg set wg-holder listen-port {{port}}',
  });
  await post(iface + '/restart');
  await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
  for (let attempt = 0; attempt < 2; attempt++) {
    await expect(post(iface + '/restart')).rejects.toThrow();
    expect(
      await app.execServer(['wg', 'show', 'wg-holder', 'listen-port'])
    ).toBe(String(saved.port));
    expect((await json(client)).ipv4Address).toBe(original);
  }
  await app.stopProcess('TERM');
  await app.startProcess();
  await expect(async () => {
    expect((await json(client)).ipv4Address).toBe(original);
  }).toPass({ timeout: 10_000 });
  await app.execServer(['wg', 'set', 'wg-holder', 'listen-port', '0']);
  await post(iface + '/restart');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.show('listen-port')).toBe(String(saved.port));
  // The replacement PreUp can deliberately reclaim the same port from PostDown.
  await post('/api/admin/hooks', {
    preUp: 'wg set wg-holder listen-port 0',
    postUp: '',
    preDown: '',
    postDown: 'wg set wg-holder listen-port {{port}}',
  });
  await post(iface + '/restart');
  expect(await app.show('listen-port')).toBe(String(saved.port));
});

test('keeps client addresses across a cold restart after PostDown removes a peer endpoint zone', async ({
  app,
  api: { post, json, create },
}) => {
  const saved = await json(iface);
  const client = await create('Scoped peer');
  const original = await json(client);
  await post('/api/admin/hooks', {
    preUp: '',
    postUp: '',
    preDown: '',
    postDown:
      'if ip link show scope-wan >/dev/null 2>&1; then ip link del scope-wan; fi',
  });
  await post(iface + '/restart');
  const addZone = () =>
    app.execServer(['ip', 'link', 'add', 'scope-wan', 'type', 'dummy']);
  await addZone();
  await post(client, {
    ...original,
    serverEndpoint: '[fe80::2%scope-wan]:51820',
  });
  await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect((await json(client)).ipv4Address).toBe(original.ipv4Address);
  await app.execServer(['test', '!', '-e', '/sys/class/net/scope-wan']);
  await app.stopProcess('TERM');
  await app.startProcess();
  await expect(async () => {
    expect((await json(iface)).restartReason).toContain('scope-wan');
  }).toPass({ timeout: 10_000 });
  expect((await json(client)).ipv4Address).toBe(original.ipv4Address);
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect((await json(client)).ipv4Address).toBe(original.ipv4Address);
  await addZone();
  await post(iface + '/restart');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.peers()).toContain(original.publicKey);
});

test('preserves a manual address until a cold subnet change can resolve and route the peer endpoint', async ({
  app,
  api: { post, json, create },
}) => {
  const saved = await json(iface);
  const client = await create('Peer with an uplink endpoint');
  const peer = await json(client);
  const publishPeer = () =>
    app.shell("printf '\\n10.91.0.99 cold-peer.invalid\\n' >> /etc/hosts");
  await post('/api/admin/hooks', {
    preUp: '',
    postUp: '',
    preDown: '',
    postDown: '',
  });
  await publishPeer();
  await post(client, {
    ...peer,
    ipv4Address: '10.8.0.42',
    serverEndpoint: 'cold-peer.invalid:51821',
  });
  await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
  await app.stopProcess('TERM');
  await app.shell(
    'grep -v cold-peer.invalid /etc/hosts > /tmp/hosts.fixture && cat /tmp/hosts.fixture > /etc/hosts'
  );
  await app.startProcess();
  await expect(async () => {
    expect((await json(iface)).restartReason).toMatch(/resolve.*cold-peer/i);
  }).toPass({ timeout: 15_000 });
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  await publishPeer();
  await expect(async () => {
    await expect(post(iface + '/restart')).rejects.toThrow();
    expect((await json(iface)).restartReason).toContain('10.91.0.99');
  }).toPass({ timeout: 15_000 });
  expect((await json(client)).ipv4Address).toBe('10.8.0.42');
  await app.execServer(['ip', 'route', 'add', '10.91.0.99/32', 'dev', 'eth0']);
  await post(iface + '/restart');
  expect((await json(client)).ipv4Address).toBe('10.91.0.2');
  expect(await app.peers()).toEqual([peer.publicKey]);
  expect(await app.show('endpoints')).toContain('10.91.0.99:51821');
});

test('recovers the serving subnet after a crash between PostUp and the SQLite commit', async ({
  app,
  api: { create, json, post },
}) => {
  const link = await app.execServer(['ip', '-details', 'link', 'show', 'wg0']);
  test.skip(link.includes('tun type tun'), 'Requires a surviving kernel link');
  const client = await create('Peer with a pending renumber');
  const peer = await json(client);
  await post(client, { ...peer, ipv4Address: '10.8.0.42' });
  const readAddress = readAddressQuery(peer.id);
  const savedAddress = () => app.execServer(['node', '-e', readAddress]);
  // Stop the caller while Go finishes startup and writes its reply.
  await post('/api/admin/hooks', {
    preUp: '',
    postUp:
      'if test -f /tmp/freeze; then rm /tmp/freeze && kill -STOP "$(cat /tmp/e2e-node.pid)"; fi',
    preDown: `node -e '${readAddress}' >> /tmp/addresses-at-teardown`,
    postDown: '',
  });
  await post(iface + '/cidr', stagedSubnet((await json(iface)).ipv6Cidr));
  await app.execServer(['touch', '/tmp/freeze']);
  const restarting = post(iface + '/restart').catch(() => {});
  try {
    await expect(async () => {
      const journal = JSON.parse(await app.read(record));
      expect(journal.addressPlan).toMatch(/^[a-f0-9]{64}$/);
      expect(String(journal.index)).toBe(
        await app.read('/sys/class/net/wg0/ifindex')
      );
    }).toPass({ timeout: 10_000 });
    expect(await savedAddress()).toBe('10.8.0.42');
    expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
  } finally {
    await app.stopProcess('KILL');
    await restarting;
  }
  await app.startProcess();
  await expect(async () => {
    expect(await app.read('/tmp/addresses-at-teardown')).toBe('10.91.0.2');
    expect(await savedAddress()).toBe('10.91.0.2');
    expect(await app.peers()).toEqual([peer.publicKey]);
    expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
  }).toPass({ timeout: 10_000 });
});

test('SIGTERM cancels a blocked startup hook and cleans up its tunnel', async ({
  app,
  api: { post },
}) => {
  await post('/api/admin/hooks', {
    preUp: 'echo $$ > /tmp/starting-hook; exec sleep 120',
    postUp: '',
    preDown: '',
    postDown: '',
  });
  await app.stopProcess('TERM');
  await app.startProcess();
  const pid = await liveHookPid(app, '/tmp/starting-hook');
  await app.stopProcess('TERM');
  expect(await app.logs()).not.toContain('Graceful shutdown timeout');
  await app.execServer(['sh', '-ec', '! kill -0 "$1" 2>/dev/null', 'sh', pid]);
  await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
});

test('SIGTERM cancels a hook while its restart request is still open', async ({
  app,
  api: { post },
}) => {
  await post('/api/admin/hooks', {
    preUp: 'echo $$ > /tmp/restart-hook; exec sleep 120',
    postUp: '',
    preDown: '',
    postDown: '',
  });
  let settled = false;
  const restart = post(iface + '/restart')
    .catch(() => {})
    .finally(() => {
      settled = true;
    });
  const pid = await liveHookPid(app, '/tmp/restart-hook');
  expect(settled).toBe(false);
  const signaled = Date.now();
  await app.stopProcess('TERM');
  expect(Date.now() - signaled).toBeLessThan(10_000);
  await restart;
  await app.execServer(['sh', '-ec', '! kill -0 "$1" 2>/dev/null', 'sh', pid]);
  await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
});

test('a second server cannot consume an expiry from the serving tunnel', async ({
  app,
  api: { create, json },
}) => {
  test.slow();
  const url = await create('Expiring client');
  const client = await json(url);
  expect(await app.peers()).toContain(client.publicKey);
  const owner = await app.read('/tmp/e2e-node.pid');
  // A directory flock would exclude local competitors but not other NFS hosts.
  await app.shell(
    'test -f /etc/wireguard/.wg-easy-server.lock && ! flock -n 3 3<>/etc/wireguard/.wg-easy-server.lock'
  );
  // Keep the serving process from running its maintenance until the second
  // process has had a chance to open the shared database.
  await app.execServer(['kill', '-STOP', owner]);
  try {
    await app.execServer([
      'node',
      '-e',
      `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
       db.prepare('UPDATE clients_table SET expires_at = ? WHERE id = ?').run('2020-01-01', Number(process.argv[1]));`,
      String(client.id),
    ]);
    await expect(
      app.execServer([
        'timeout',
        '8',
        'env',
        'PORT=51822',
        'WG_INTERFACE=wg1',
        'node',
        'server/index.mjs',
      ])
    ).rejects.toThrow('Only one wg-easy server can use a configuration volume');
    expect(
      await app.execServer([
        'node',
        '-e',
        `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
         console.log(db.prepare('SELECT enabled FROM clients_table WHERE interface_id = ? AND id = ?').get('wg0', Number(process.argv[1]))?.enabled);`,
        String(client.id),
      ])
    ).toBe('1');
  } finally {
    await app.execServer(['kill', '-CONT', owner]);
  }
  await expect
    .poll(app.peers, { timeout: 75_000, intervals: [1000] })
    .not.toContain(client.publicKey);
  expect((await json(url)).enabled).toBe(false);
});

test('an administrator can repair a saved endpoint from the client editor after startup fails', async ({
  app,
  page,
  request,
  api: { create, json, headers, post },
}) => {
  const url = await create('Branch router');
  const client = await json(url);
  const endpoint = 'offline.invalid:51820';
  const manualAddress = '10.8.0.25';
  const edit = await request.post(url, {
    headers,
    data: { ...client, ipv4Address: manualAddress, serverEndpoint: endpoint },
  });
  expect(edit.ok()).toBe(false);
  expect((await json(url)).serverEndpoint).toBe(endpoint);
  await post(iface + '/cidr', {
    ipv4Cidr: manualAddress + '/24',
    ipv6Cidr: (await json(iface)).ipv6Cidr,
  });

  await app.stopProcess('TERM');
  await app.startProcess();
  await expect(async () => {
    expect((await json(iface)).restartReason).toMatch(
      /resolve.*offline\.invalid/i
    );
  }).toPass({ timeout: 15_000 });
  expect((await json(url)).ipv4Address).toBe(manualAddress);
  await login(page);
  const card = clientCard(page, 'Branch router');
  await expect(card).toContainText('Live status unavailable');
  await card.getByRole('link', { name: 'Branch router', exact: true }).click();
  const configuredEndpoint = page.getByLabel('Configured peer endpoint');
  await expect(configuredEndpoint).toHaveValue(endpoint);
  await configuredEndpoint.fill('');
  await page.getByRole('button', { name: 'Save', exact: true }).click();
  await expect(page).toHaveURL(app.url + '/');
  await expect.poll(app.peers).toEqual([client.publicKey]);
  expect((await json(url)).ipv4Address).toBe('10.8.0.1');
  await expect(card).toContainText('Offline', { ignoreCase: true });
});

test('repairs two malformed saved endpoints across separate client saves', async ({
  app,
  api: { create, json, post },
}) => {
  const first = await create('First site');
  const second = await create('Second site');
  await app.stopProcess('TERM');
  await app.execServer([
    'node',
    '-e',
    `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
     db.prepare('UPDATE clients_table SET server_endpoint = ?').run('missing-port');`,
  ]);
  await app.startProcess();
  await expectRestartRequired(json, true);
  await post(first, { ...(await json(first)), serverEndpoint: null });
  expect((await json(first)).serverEndpoint).toBeNull();
  const remaining = await json(second);
  expect((await json(iface)).restartReason).toContain(
    `client ${remaining.id} has an invalid endpoint`
  );
  expect(await app.execServer(['wg', 'show', 'interfaces'])).toBe('');
  await post(second, { ...remaining, serverEndpoint: null });
  await expectRestartRequired(json, false);
  expect(await app.peers()).toHaveLength(2);
});

function expectRestartRequired(
  json: Awaited<ReturnType<typeof admin>>['json'],
  required: boolean
) {
  return expect(async () => {
    expect((await json(iface)).restartRequired).toBe(required);
  }).toPass({ timeout: 10_000 });
}

test('requires a valid saved IPv6 pool even on an IPv4-only server', async ({
  app,
  api: { json, post },
}) => {
  await app.stopProcess('TERM');
  await app.execServer([
    'node',
    '-e',
    `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
     db.prepare('UPDATE interfaces_table SET ipv6_cidr = ?').run('fe80::1%eth0/64');`,
  ]);
  await app.startProcess(true);
  await expect(async () => {
    expect((await json(iface)).restartReason).toContain('ipv6Cidr');
  }).toPass({ timeout: 10_000 });
  const network = await json(iface);
  await post('/api/admin/interface/cidr', {
    ipv4Cidr: network.ipv4Cidr,
    ipv6Cidr: 'fd08::/64',
  });
  await post('/api/admin/interface/restart', {});
  await expectRestartRequired(json, false);
});

for (const backend of ['wg', 'awg'] as const) {
  test.describe(backend, () => {
    test.use({ backend });
    test('recovers the surviving tunnel, its applied hooks and recorded default rules', async ({
      app,
      request,
      api: { post, json, create, download },
    }) => {
      const settings = await json(iface);
      const hooks = (tag: string) => {
        const rule = `INPUT -i {{device}} -p udp --dport {{port}} -m comment --comment ${tag} -j ACCEPT`;
        return post('/api/admin/hooks', {
          preUp: '',
          postUp: 'iptables -A ' + rule,
          preDown: 'iptables -D ' + rule,
          postDown: `echo ${tag}-$INTERFACE-{{port}}-$DISABLE_IPV6 >> /tmp/teardowns`,
        });
      };
      await hooks('old-hook');
      const rules = () => app.execServer(['iptables', '-w', '-S', 'INPUT']);
      await app.shell(
        'iptables -A INPUT -m comment --comment foreign-rule -j ACCEPT'
      );
      const url = await create('Recovery peer');
      const client = await json(url);
      await post(url, { ...client, serverAllowedIps: ['0.0.0.0/0', '::/0'] });
      await post(iface + '/restart');
      const index = await app.read('/sys/class/net/wg0/ifindex');
      const link = await app.execServer([
        'ip',
        '-details',
        'link',
        'show',
        'wg0',
      ]);
      expect(await app.execServer(['stat', '-c', '%u %a', record])).toBe(
        '0 600'
      );
      await expect(
        app.execServer([
          'su',
          '-s',
          '/bin/sh',
          'nobody',
          '-c',
          `cat ${record} >/dev/null`,
        ])
      ).rejects.toThrow(/Permission denied/i);
      const policy = (family: string) =>
        app.execServer(['ip', family, 'rule', 'show']);
      const oldPolicy = await app.execServer([
        'iptables',
        '-t',
        'mangle',
        '-S',
      ]);
      expect(oldPolicy).toMatch(/wg-easy-[a-zA-Z0-9]+/);
      // The old generation gained filtering during a live edit.
      await post(iface, { ...settings, firewallEnabled: true });
      expect(await app.execServer(['ip6tables', '-w', '-S'])).toContain(
        'WG_CLIENTS_wg0'
      );
      // A firewall reader can hold the lock while the running rules are edited.
      await app.shell(`flock /run/xtables.lock sh -c 'touch /tmp/locked; sleep 2' >/dev/null 2>&1 &
while [ ! -f /tmp/locked ]; do sleep 0.05; done`);
      await hooks('new-hook');
      await post(iface, {
        ...settings,
        device: 'lo',
        port: 51830,
        firewallEnabled: true,
      });
      await app.stopProcess('KILL');
      const survivingIndex = await app.shell(
        'cat /sys/class/net/wg0/ifindex 2>/dev/null || test ! -e /sys/class/net/wg0'
      );
      if (!link.includes('tun type tun') || survivingIndex) {
        expect(survivingIndex).toBe(index);
      }
      expect(await rules()).toContain('old-hook');
      const namespace = await app.execServer(['readlink', '/proc/self/ns/net']);
      await app.startProcess(true);
      await expect
        .poll(
          async () => {
            const value = await app.read(record).catch(() => '');
            return value ? JSON.parse(value) : null;
          },
          { timeout: 12000 }
        )
        .toMatchObject({
          phase: 'ready',
          postDown: expect.stringContaining('new-hook'),
        });
      expect(await app.execServer(['readlink', '/proc/self/ns/net'])).toBe(
        namespace
      );
      const recoveredRules = await rules();
      expect(recoveredRules).not.toContain('old-hook');
      expect(
        recoveredRules.match(/-i lo .*--dport 51830 .*new-hook/g)
      ).toHaveLength(1);
      expect(recoveredRules).toContain('foreign-rule');
      expect(await app.read('/tmp/teardowns')).toBe('old-hook-wg0-51820-false');
      expect(
        await app.execServer(['iptables', '-w', '-t', 'mangle', '-S'])
      ).not.toContain(oldPolicy.match(/wg-easy-[a-zA-Z0-9]+/)![0]);
      expect((await policy('-4')).match(/not .*fwmark/g)).toHaveLength(1);
      expect(await policy('-6')).not.toContain('fwmark');
      expect(await app.execServer(['ip6tables', '-w', '-S'])).not.toMatch(
        /WG_CLIENTS_wg0|wg-easy rebuild wg0/
      );
      expect(await app.execServer(['iptables', '-w', '-S'])).toContain(
        'WG_CLIENTS_wg0'
      );
      // The advertised endpoint has no port forwarder in this fixture.
      await admin(request, app.url);
      const config = await download(url);
      await app.connectClient(
        config.replace('vpn.example.test:51820', 'vpn.example.test:51830')
      );
      await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(true);
      await app.stopProcess('TERM');
      expect(await app.read('/tmp/teardowns')).toBe(
        'old-hook-wg0-51820-false\nnew-hook-wg0-51830-true'
      );
      expect(await rules()).not.toMatch(/old-hook|new-hook/);
      expect(await app.execServer(['iptables', '-w', '-S'])).not.toMatch(
        /WG_CLIENTS_wg0|wg-easy rebuild wg0/
      );
      expect(await rules()).toContain('foreign-rule');
      for (const family of ['-4', '-6']) {
        expect(await policy(family)).not.toContain('fwmark');
      }
    });
  });
}

test('recovers down hooks with the running file after a deferred table change', async ({
  app,
  request,
  api: { create, headers, json, post },
}) => {
  const settings = await json(iface);
  const peer = await create('Default gateway');
  const table = (file: string) => `$(sed -n 's/^Table = //p' "${file}")`;
  const log = (phase: string) =>
    `echo "${phase} $TABLE ${table('$CONFIG_FILE')} ${table('/etc/wireguard/%i.conf')}" >> /tmp/tables`;
  await post('/api/admin/hooks', {
    preUp: '',
    postUp: log('PostUp'),
    preDown: log('PreDown'),
    postDown: log('PostDown'),
  });
  await post(iface, { ...settings, routingTable: '100' });
  await post(peer, { ...(await json(peer)), serverAllowedIps: ['0.0.0.0/0'] });
  await post(iface + '/restart');
  const hostRule = 'pref 32765 lookup 600';
  await app.shell('ip -4 rule add ' + hostRule);
  await post(iface, { ...settings, routingTable: 'auto' });
  const deferred = await request.post(iface + '/restart', { headers });
  expect(deferred.status()).toBe(409);
  expect((await deferred.json()).message).toContain('routing rule priorities');

  await app.stopProcess('KILL');
  await app.startProcess();
  await expect(async () => {
    const status = await json(iface);
    expect(status.restartRequired).toBe(true);
    expect(status.routingRestartReason).toContain(
      'IPv4 host rule priority 32765 is occupied'
    );
    expect(status.routingRestartReason).toContain('tunnel is down');
    expect(status.restartReason).toBe(status.routingRestartReason);
  }).toPass({ timeout: 10_000 });
  await app.shell('ip -4 rule del ' + hostRule);
  await post(iface + '/restart');
  expect((await json(iface)).restartRequired).toBe(false);
  await expect
    .poll(() => app.read('/tmp/tables'))
    .toBe(
      [
        'PostUp 100 100 100',
        'PreDown 100 100 auto',
        'PostDown 100 100 auto',
        'PostUp auto auto auto',
      ].join('\n')
    );
});

test('retains both failed hook names and guards the old filtered link during an explicit restart', async ({
  app,
  page,
  request,
  api: { create, headers, json, post },
}) => {
  const disable = await create('Disable during hook repair');
  const remove = await create('Delete during hook repair');
  await post(iface, { ...(await json(iface)), firewallEnabled: true });
  await post('/api/admin/hooks', {
    preUp: '',
    postUp: '',
    preDown:
      'iptables -w 2 -C FORWARD -i %i -m comment --comment "wg-easy rebuild %i" -j DROP && echo guarded >> /tmp/phases; false',
    postDown: 'echo post >> /tmp/phases; false',
  });
  await post(iface + '/restart');
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect(JSON.parse(await app.read(record)).failed).toBe(
    'PreDown and PostDown'
  );
  await post(disable + '/disable');
  expect((await json(disable)).enabled).toBe(false);
  await app.stopProcess('KILL');
  await app.startProcess();
  await expectRestartRequired(json, true);
  await admin(page.request, app.url);
  await goto(page, '/admin/interface');
  const notice = page
    .getByRole('status')
    .filter({ hasText: 'Restart required' });
  await expect(notice).toContainText('PreDown and PostDown failed for wg0');
  expect(await app.read('/tmp/phases')).toBe('guarded\npost');
  expect(await app.execServer(['wg', 'show', 'interfaces'])).toBe('');
  expect((await request.delete(remove, { headers })).ok()).toBe(true);
  expect((await request.get(remove, { headers })).status()).toBe(404);
  expect(JSON.parse(await app.read(record)).phase).toBe('held');
  await post(iface + '/restart');
  expect((await json(iface)).restartRequired).toBe(false);
  await expect(notice).toBeHidden();
});

test('recovers owned default rules only after the recorded link is gone', async ({
  app,
  api: { post, json, create },
}) => {
  const peer = await create('Default gateway');
  await post(peer, { ...(await json(peer)), serverAllowedIps: ['0.0.0.0/0'] });
  await post(iface + '/restart');
  const readRecord = () => app.read(record);
  const running = await readRecord();
  const tag = JSON.parse(running).gateway.tag;
  const rules = () => app.execServer(['ip', '-4', 'rule', 'show']);
  const mangle = () =>
    app.execServer(['iptables', '-w', '2', '-t', 'mangle', '-S']);
  await app.execServer(['ip', 'rule', 'add', 'pref', '15000', 'lookup', '741']);
  expect(await mangle()).toContain(tag);
  await app.execServer(['ip', 'link', 'set', 'wg0', 'down']);
  await app.execServer(['ip', 'link', 'set', 'wg0', 'name', 'moved0']);
  await expect(post(iface + '/restart')).rejects.toThrow();
  expect(await readRecord()).toBe(running);
  expect(await mangle()).toContain(tag);
  await app.stopProcess('KILL');
  await app.execServer(['ip', 'link', 'del', 'moved0']);
  await app.startProcess();
  // Wait for PostUp before inspecting xtables. Raw hooks can use iptables without -w.
  await expect
    .poll(async () => {
      const value = await readRecord().catch(() => '');
      if (!value) {
        return false;
      }
      const current = JSON.parse(value);
      return current.phase === 'ready' && current.gateway?.tag !== tag;
    })
    .toBe(true);
  expect(await mangle()).not.toContain(tag);
  expect(await rules()).toMatch(/not .*fwmark/);
  expect(await rules()).toContain('lookup 741');
  expect((await rules()).match(/not .*fwmark/g)).toHaveLength(1);
  expect(JSON.parse(await readRecord()).gateway.tag).not.toBe(tag);
});

test('keeps a failed boot hook stopped across container replacement until an admin restarts it', async ({
  app,
  playwright,
  request,
  api: { headers, post },
}) => {
  const hooksUrl = '/api/admin/hooks';
  const attempts = '/etc/wireguard/boot-hook-attempts';
  const hooks = {
    preUp: '',
    postUp: `echo failed >> ${attempts}; false`,
    preDown: '',
    postDown: '',
  };
  await post(hooksUrl, hooks);
  const expectStopped = async (api: APIRequestContext, origin: string) => {
    await expect(async () => {
      const { json } = await admin(api, origin);
      expect(await json(iface)).toMatchObject({
        restartRequired: true,
        restartReason: expect.stringContaining('PostUp failed for wg0'),
      });
    }).toPass({ timeout: 15_000 });
    await expect
      .poll(() => app.execServer(['wg', 'show', 'interfaces']))
      .toBe('');
    expect(await app.read(attempts)).toBe('failed');
  };
  await app.stopProcess('TERM');
  await app.startProcess();
  await expectStopped(request, app.url);
  const fixed = { ...hooks, postUp: `echo recovered >> ${attempts}` };
  expect(
    (await request.post(hooksUrl, { headers, data: fixed })).status()
  ).toBe(503);
  await app.stopProcess('KILL');
  const origin = await app.recreateContainer();
  const replacement = await playwright.request.newContext({ baseURL: origin });
  try {
    await expectStopped(replacement, origin);
    await replacement.post(iface + '/restart', {
      headers: { Origin: origin },
      failOnStatusCode: true,
    });
    expect(await app.read(attempts)).toBe('failed\nrecovered');
    await app.stopProcess('TERM');
    await app.startProcess();
    await expect
      .poll(() => app.read(attempts))
      .toBe('failed\nrecovered\nrecovered');
  } finally {
    await replacement.dispose();
  }
  expect(await app.execServer(['wg', 'show', 'interfaces'])).toBe('wg0');
});

test('preserves an untracked userspace WireGuard interface until its owner stops it', async ({
  app,
  request,
  api: { json, post },
}) => {
  const publicKey = await app.serverPublicKey();
  await app.stopProcess('TERM');
  await app.execServer(['test', '!', '-e', record]);
  await app.execServer(['wireguard-go', 'wg0']);
  const previous = await app.read('/sys/class/net/wg0/ifindex');

  await app.startProcess();
  await expect(async () => {
    expect(await json(iface)).toMatchObject({
      restartRequired: true,
      restartReason: expect.stringContaining(
        'interface is not the expected VPN tunnel'
      ),
    });
  }).toPass({ timeout: 15_000 });
  expect((await request.get('/api/health')).status()).toBe(503);
  expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(previous);
  await app.execServer(['test', '!', '-e', record]);

  await app.execServer(['ip', 'link', 'del', 'dev', 'wg0']);
  await post(iface + '/restart');
  await expect(async () => {
    expect(await app.serverPublicKey()).toBe(publicKey);
    expect(await app.read('/sys/class/net/wg0/ifindex')).not.toBe(previous);
    expect(JSON.parse(await app.read(record)).phase).toBe('ready');
  }).toPass({ timeout: 15_000 });
});

for (const [evidence, reason] of [
  ['stale record', 'wg0: interface is not the expected VPN tunnel'],
  ['missing record', 'wg0: interface is not the expected VPN tunnel'],
  ['unsafe permissions', 'unsafe hook recovery file or directory'],
] as const) {
  test(`refuses a collision with ${evidence} before changing the namespace`, async ({
    app,
    request,
    api: { json, post },
  }) => {
    const link = await app.execServer([
      'ip',
      '-details',
      'link',
      'show',
      'wg0',
    ]);
    if (evidence === 'stale record') {
      test.skip(link.includes('tun type tun'), 'Requires kernel WireGuard');
    }
    await post('/api/admin/hooks', {
      preUp: '',
      postUp: '',
      preDown: 'touch /tmp/ran-down',
      postDown: 'touch /tmp/ran-down',
    });
    await post(iface + '/restart');
    const index = await app.read('/sys/class/net/wg0/ifindex');
    await app.stopProcess('KILL');
    if (evidence === 'unsafe permissions') {
      // Even a matching live generation must not authorize untrusted hooks.
      await app.execServer(['chmod', '0640', record]);
    } else {
      await app.shell('ip link del wg0 || test ! -e /sys/class/net/wg0');
      await app.execServer([
        'ip',
        'link',
        'add',
        'name',
        'wg0',
        'index',
        index,
        'type',
        evidence === 'stale record' ? 'wireguard' : 'dummy',
      ]);
      await app.execServer(['ip', 'link', 'set', 'wg0', 'up']);
      if (evidence === 'missing record') {
        await app.execServer(['rm', record]);
      }
    }
    const witness =
      evidence === 'unsafe permissions' && link.includes('tun type tun')
        ? 'lo'
        : 'wg0';
    const expectTunnelGone = () =>
      app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
    if (witness === 'lo') {
      await expect(expectTunnelGone).toPass({ timeout: 10_000 });
    }
    await app.shell(`ip route add 192.0.2.0/24 dev ${witness} table 741`);
    await app.shell('ip rule add pref 14444 lookup 741');
    await app.shell(
      'iptables -A FORWARD -i wg0 -m comment --comment foreign -j ACCEPT'
    );
    const inspect = () =>
      Promise.all([
        app.read(`/sys/class/net/${witness}/ifindex`),
        app.execServer(['ip', 'route', 'show', 'table', '741']),
        app.execServer(['ip', 'rule', 'show']),
        app.execServer(['iptables', '-w', '-S']),
      ]);
    const before = await inspect();
    await app.startProcess();
    await expect(async () => {
      expect(await json(iface)).toMatchObject({
        restartRequired: true,
        restartReason: expect.stringContaining(reason),
      });
    }).toPass({ timeout: 10_000 });
    const health = await request.get('/api/health');
    expect(health.status()).toBe(503);
    expect(await health.text()).toBe('');
    expect(await inspect()).toEqual(before);
    if (witness === 'lo') {
      await expectTunnelGone();
    }
    await app.execServer(['test', '!', '-e', '/tmp/ran-down']);
  });
}

for (const phase of ['PostUp', 'PreDown', 'PostDown'] as const) {
  test(`resumes after a kill during ${phase} without replaying down hooks`, async ({
    app,
    request,
    api: { post },
  }) => {
    const pause =
      "if test -e /tmp/pause; then rm /tmp/pause; sh -c 'echo $$ >/tmp/paused-hook; exec sleep 60'; :; fi";
    await post('/api/admin/hooks', {
      preUp: '',
      postUp: phase === 'PostUp' ? pause : '',
      preDown:
        'echo pre >> /tmp/teardown; ' + (phase === 'PreDown' ? pause : ''),
      postDown:
        'echo post >> /tmp/teardown; ' + (phase === 'PostDown' ? pause : ''),
    });
    if (phase !== 'PostUp') {
      await post(iface + '/restart');
    }
    await app.execServer(['touch', '/tmp/pause']);
    const cutover = post(iface + '/restart').catch(() => {});
    await expect
      .poll(() =>
        app.execServer([
          'sh',
          '-c',
          'test -e /tmp/paused-hook && echo paused || true',
        ])
      )
      .toBe('paused');
    expect((await request.get('/api/health', { timeout: 5000 })).status()).toBe(
      503
    );
    await app.stopProcess('KILL');
    await cutover;
    await app.startProcess();
    await expect
      .poll(async () =>
        (await request.get('/api/information').catch(() => undefined))?.status()
      )
      .toBe(200);
    const teardowns = () =>
      app.execServer([
        'sh',
        '-c',
        'if test -e /tmp/teardown; then cat /tmp/teardown; fi',
      ]);
    await app.shell('! kill -0 "$(cat /tmp/paused-hook)" 2>/dev/null');
    expect(await teardowns()).toBe(phase === 'PostUp' ? '' : 'pre\npost');
    expect(await app.execServer(['wg', 'show', 'interfaces'])).toBe('');
    await post(iface + '/restart');
    await app.stopProcess('TERM');
    expect(await teardowns()).toBe(
      phase === 'PostUp' ? 'pre\npost' : 'pre\npost\npre\npost'
    );
  });
}

test('withdraws filtering after deleting a link whose PostUp failed', async ({
  app,
  request,
  api: { headers, json, post },
}) => {
  const settings = await json(iface);
  await post(iface, { ...settings, firewallEnabled: true });
  await post('/api/admin/hooks', {
    preUp:
      'iptables -C FORWARD -i %i -m comment --comment "wg-easy rebuild %i" -j DROP && touch /tmp/guarded',
    postUp: 'false',
    preDown: 'touch /tmp/ran-down',
    postDown: 'touch /tmp/ran-down',
  });
  const restart = await request.post(iface + '/restart', { headers });
  expect(restart.status()).toBe(503);
  await app.execServer(['test', '-e', '/tmp/guarded']);
  await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
  await app.execServer(['test', '!', '-e', '/tmp/ran-down']);
  for (const command of ['iptables', 'ip6tables']) {
    expect(await app.execServer([command, '-S'])).not.toMatch(
      /WG_CLIENTS_wg0|wg-easy rebuild wg0/
    );
  }
});
