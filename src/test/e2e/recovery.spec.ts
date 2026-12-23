import type { APIRequestContext } from '@playwright/test';

import { type App, admin, expect, test } from './fixtures';
import { clientCard, goto, login, reload } from './helpers';
import {
  expectGateways,
  generation,
  releasePort,
  restartScenario,
  startPortHolder,
} from './restartScenario';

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
  api,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage(
    'postDown',
    'ip link add %i type dummy && cat /sys/class/net/%i/ifindex > /tmp/foreign-index'
  );
  for (let attempt = 0; attempt < 2; attempt++) {
    await scenario.expectRejected({ ready: false });
    expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(
      await app.read('/tmp/foreign-index')
    );
    expect(await app.shell('ip -details link show wg0')).toContain('dummy');
  }
  await app.execServer(['ip', 'link', 'del', 'wg0']);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
});

test('kernel WireGuard replaces the link without userspace resources', async ({
  app,
  api,
  request,
}) => {
  const kernelLink = () => app.shell('ip -details link show wg0');
  test.skip(
    (await kernelLink()).includes('tun type tun'),
    'Requires kernel WireGuard'
  );
  const scenario = await restartScenario(app, api, request);
  const socket = '/var/run/wireguard/wg0.sock';
  const original = await scenario.stage(
    'preDown',
    `mv /dev/net/tun /dev/net/tun-off && mkdir -p /var/run/wireguard && echo operator > ${socket}`
  );
  await app.shell('mv "$(command -v wireguard-go)" /tmp/wireguard-go');
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
  expect(await kernelLink()).toContain('wireguard');
  expect(await app.read(socket)).toBe('operator');
  await app.execServer(['test', '!', '-e', '/dev/net/tun']);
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

  async function servingStagingPath(app: App) {
    // The inherited listener retains its original bound address after unlink.
    const servingStage = await app.shell(
      "awk '$NF ~ /amneziawg\\/\\.wg-easy\\/wgt/ { print $NF; exit }' /proc/net/unix"
    );
    expect(servingStage).toMatch(
      /^\/var\/run\/amneziawg\/\.wg-easy\/wgt[0-9a-f]+$/
    );
    return servingStage;
  }

  for (const kind of ['amneziawg', 'wireguard'] as const) {
    test(`retains the serving daemon when PreDown occupies a freed ${kind} staging name`, async ({
      app,
      api,
      request,
    }) => {
      const scenario = await restartScenario(app, api, request);
      const servingStage = await servingStagingPath(app);
      const staging = servingStage.replace('/amneziawg/', '/' + kind + '/');
      const original = await scenario.stage(
        'preDown',
        `mkdir -p /var/run/${kind}/.wg-easy && printf 'operator' > ${staging}`
      );
      for (let attempt = 0; attempt < 2; attempt++) {
        await scenario.expectRejected({ ready: false });
        expect(await scenario.expectPreviousNetwork()).toEqual(original);
        expect(await app.read(staging)).toBe('operator');
      }
      await app.execServer(['rm', staging]);
      await api.post(iface + '/restart');
      await scenario.expectReplacement(original);
    });
  }

  test('lets PreDown release the generated staging slot before deletion', async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const staging = await servingStagingPath(app);
    const original = await scenario.stage('preDown', `rm ${staging}`);
    await app.shell(`printf 'operator' > ${staging}`);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original);
    await app.execServer(['test', '!', '-e', staging]);
  });

  async function expectTunnels(app: App, serving: boolean) {
    const tunnels = await app.shell(
      'for file in /sys/class/net/*/tun_flags; do if test -f "$file"; then echo "$file"; fi; done'
    );
    expect(tunnels).toBe(serving ? '/sys/class/net/wg0/tun_flags' : '');
  }

  const publicSocket = '/var/run/amneziawg/wg0.sock';
  const socketIdentity = (app: App) =>
    app.execServer(['stat', '-c', '%d:%i', publicSocket]);

  for (const phase of ['preDown', 'postDown'] as const) {
    test(`preserves a manual address when ${phase} moves socket staging across filesystems`, async ({
      app,
      api,
      request,
    }) => {
      const scenario = await restartScenario(app, api, request);
      const stage = '/var/run/amneziawg/.wg-easy';
      const original = await scenario.stage(
        phase,
        `mkdir /dev/shm/wg-stage && rmdir ${stage} && ln -s /dev/shm/wg-stage ${stage}`
      );
      const socket = await socketIdentity(app);
      await api.post('/api/admin/hooks', {
        preUp: 'echo ran >> /tmp/pre-up',
        postUp: '',
        preDown: '',
        postDown: '',
      });
      for (let attempt = 0; attempt < 2; attempt++) {
        await scenario.expectRejected({ ready: false });
        await app.execServer(['test', '!', '-e', '/tmp/pre-up']);
        await expectTunnels(app, phase === 'preDown');
        if (phase === 'preDown') {
          expect(await scenario.expectPreviousNetwork()).toEqual(original);
          expect(await socketIdentity(app)).toBe(socket);
        } else {
          await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
          await app.execServer(['test', '!', '-e', publicSocket]);
        }
      }
      await app.shell(
        `unlink ${stage} && mkdir /var/run/amneziawg/stage && ln -s /var/run/amneziawg/stage ${stage}`
      );
      await api.post(iface + '/restart');
      await scenario.expectReplacement(original);
      await expectTunnels(app, true);
      expect(await app.read('/tmp/pre-up')).toBe('ran');
    });
  }

  test('retries a daemon that passes its probe but fails during real link creation', async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const original = await scenario.stage('preDown', 'true');
    const socket = await socketIdentity(app);
    // The executable stays the same between the probe and startup. It
    // refuses new launches once the serving generation has run PreDown.
    await app.shell(`driver=$(command -v amneziawg-go)
mv "$driver" /tmp/original-go
cat > "$driver" <<'DRIVER'
#!/bin/sh
if test -s /tmp/runs; then
  echo "$2" >> /tmp/refused
  exit 1
fi
stat -c '%d:%i' ${publicSocket} > /tmp/serving-alias
exec /tmp/original-go "$@"
DRIVER
chmod +x "$driver"`);
    for (let attempt = 0; attempt < 2; attempt++) {
      await scenario.expectRejected({ ready: false });
      expect(await app.read('/tmp/serving-alias')).toBe(socket);
      expect(
        (await app.read('/tmp/refused'))
          .split('\n')
          .filter((name) => name === 'wg0')
      ).toHaveLength(attempt + 1);
      await expectTunnels(app, false);
      await app.execServer(['test', '!', '-e', publicSocket]);
    }
    await app.shell('mv /tmp/original-go "$(command -v amneziawg-go)"');
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original);
    await expectTunnels(app, true);
  });

  test('protects another entry at the private control socket during a rejected restart', async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const original = await scenario.stage('preDown', 'true');
    const socket = await app.shell('echo /var/run/amneziawg/:*.uapi');
    const inode = await socketIdentity(app);
    await app.shell(
      `mv ${socket} ${socket}.owned && echo operator > ${socket}`
    );
    for (let attempt = 0; attempt < 2; attempt++) {
      await scenario.expectRejected({ ready: false, hookRan: false });
      expect(await app.read(socket)).toBe('operator');
      expect(await socketIdentity(app)).toBe(inode);
      expect(Number(await app.read('/sys/class/net/wg0/ifindex'))).toBe(
        original.index
      );
      expect(
        Number(await app.read('/sys/class/net/wg0/netdev_group')) >>> 0
      ).toBe(original.linkGroup);
      expect(Number(await app.read('/sys/class/net/wg0/flags')) & 1).toBe(0);
      expect(await app.peers()).toEqual([scenario.peer.publicKey]);
    }
    await app.shell(`mv ${socket}.owned ${socket}`);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original);
  });

  test('preserves a manual address when PostDown occupies the public userspace socket', async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    // A refused socket at an unrelated path is still the operator's.
    const operator = '/var/run/amneziawg/operator';
    await app.execServer([
      'node',
      '-e',
      `const path = "${operator}.sock";
      const server = require("node:net").createServer().listen(path, () => {
        require("node:fs").linkSync(path, "${operator}");
        server.close();
      });`,
    ]);
    const inode = await app.execServer(['stat', '-c', '%d:%i', operator]);
    const original = await scenario.stage(
      'postDown',
      `ln ${operator} ${publicSocket}`
    );
    for (let attempt = 0; attempt < 2; attempt++) {
      await scenario.expectRejected({ ready: false });
      expect(await socketIdentity(app)).toBe(inode);
      await expectTunnels(app, false);
      await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
    }
    await app.execServer(['rm', publicSocket]);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original);
    expect(await socketIdentity(app)).not.toBe(inode);
    expect(await app.execServer(['stat', '-c', '%d:%i', operator])).toBe(inode);
  });
});

for (const phase of ['preDown', 'postDown'] as const) {
  test(`keeps a silent peer's route hint when ${phase} removes the snapshot and uplink`, async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const endpoint = '10.91.0.99';
    const route = endpoint + '/32 dev eth0';
    const journal = '/etc/wireguard/.wg-easy/go-learned-wg0';
    const key = scenario.peer.publicKey;
    await app.shell('ip route add ' + route);
    await app.execServer([
      'wg',
      'set',
      'wg0',
      'peer',
      key,
      'endpoint',
      endpoint + ':51821',
    ]);
    // A cold start remembers the peer's last address without configuring it.
    const expectSilent = async () =>
      expect((await app.show('endpoints')).split(/\s+/)).toEqual([
        key,
        '(none)',
      ]);
    await app.stopProcess('TERM');
    await app.startProcess();
    // The device is visible before startup finishes its SQLite transaction.
    // Wait for publication before stage() installs its database trigger.
    await expect(async () => {
      await expectSilent();
      expect((await request.get('/api/health')).status()).toBe(204);
    }).toPass({ timeout: 10_000 });
    const original = await scenario.stage(
      phase,
      `rm ${journal} && ip route del ${route}`
    );
    await expectSilent();
    expect(await app.read(journal)).toContain(endpoint);

    const observe = async () => {
      await expectSilent();
      return scenario.expectPreviousNetwork();
    };
    const serving = await scenario.expectRejectedTwice(
      phase,
      original,
      observe
    );

    await app.shell('ip route add ' + route);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(serving);
    await expectSilent();
    expect(await app.read(journal)).toContain(endpoint);
    expect(
      await app.shell(
        `ip route get ${endpoint} ipproto udp sport 51901 dport 51821`
      )
    ).toContain('dev eth0');
  });
}

for (const phase of ['preDown', 'postDown'] as const) {
  const reason =
    phase === 'preDown'
      ? 'PreDown adds a host reference'
      : 'PostDown would remove a host reference too late';
  test(`retains the serving filter when ${reason}`, async ({
    app,
    api,
    request,
  }) => {
    await api.post(iface, {
      ...(await api.json(iface)),
      firewallEnabled: true,
    });
    const scenario = await restartScenario(app, api, request);
    const add = 'ip6tables -A host_filter -g WG_CLIENTS_wg0';
    const late = phase === 'postDown';
    await app.shell('ip6tables -N host_filter');
    const original = await scenario.stage(
      phase,
      late ? 'ip6tables -F host_filter' : add
    );
    if (late) {
      await app.shell(add);
    }

    for (let attempt = 0; attempt < 2; attempt++) {
      await scenario.expectRejected({ ready: late, hookRan: !late });
      expect(await scenario.expectPreviousNetwork()).toEqual(original);
      await app.shell('ip6tables -C host_filter -g WG_CLIENTS_wg0');
    }
    await app.shell('ip6tables -D host_filter -g WG_CLIENTS_wg0');
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original);
  });
}

for (const start of ['warm', 'cold'] as const) {
  test(`preserves a manual address when ${start} startup cannot read the learned endpoints`, async ({
    app,
    api,
    request,
  }) => {
    const { json, post } = api;
    const saved = await json(iface);
    const scenario = await restartScenario(app, api, request);
    await post('/api/admin/hooks', {
      preUp: 'true',
      postUp: '',
      preDown: '',
      postDown: '',
    });
    await post(iface + '/restart');
    await post(iface + '/cidr', stagedSubnet(saved.ipv6Cidr));
    const original = await scenario.expectPreviousNetwork();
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
      expect(await scenario.expectPreviousNetwork()).toEqual(original);
    }
    expect(await scenario.savedAddress()).toBe('10.8.0.42');
    await app.execServer(['rm', snapshot]);
    await post(iface + '/restart');
    expect(await scenario.savedAddress()).toBe('10.91.0.2');
    expect(await app.peers()).toEqual([scenario.peer.publicKey]);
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

test.describe('filtered restart without sites', () => {
  const extension = '/usr/lib/xtables/libxt_conntrack.so';
  const remove = `mv ${extension} /tmp/match.so`;
  const repair = `mv /tmp/match.so ${extension} && echo repaired >> /tmp/repairs`;

  test.beforeEach(async ({ api }) => {
    await api.post(iface, {
      ...(await api.json(iface)),
      firewallEnabled: true,
    });
  });

  for (const when of ['before restart', 'in PreDown']) {
    test(`retains the serving generation when conntrack disappears ${when}`, async ({
      app,
      api,
      request,
    }) => {
      const early = when === 'before restart';
      const scenario = await restartScenario(app, api, request);
      const original = await scenario.stage('preDown', early ? '' : remove);
      if (early) {
        await app.shell(remove);
      }
      for (let attempt = 0; attempt < 2; attempt++) {
        await scenario.expectRejected({ ready: early, hookRan: !early });
        await app.shell(`test ! -e ${extension} && test -e /tmp/match.so`);
        expect((await api.json(iface)).restartReason).toContain(
          'IPv4 conntrack'
        );
        expect(await scenario.expectPreviousNetwork()).toEqual(original);
      }
      await app.shell(repair);
      await api.post(iface + '/restart');
      await scenario.expectReplacement(original);
    });
  }

  for (const hook of ['preDown', 'postDown', 'preUp'] as const) {
    test(`accepts a conntrack repair by ${hook}`, async ({
      app,
      api,
      request,
    }) => {
      const scenario = await restartScenario(app, api, request);
      const original = await scenario.stage(
        hook === 'preUp' ? 'postDown' : 'preDown',
        hook === 'preDown' ? repair : remove,
        {
          postDown: hook === 'postDown' ? repair : '',
          preUp: hook === 'preUp' ? repair : '',
        }
      );
      if (hook === 'preDown') {
        await app.shell(remove);
      }
      await api.post(iface + '/restart');
      await scenario.expectReplacement(original);
      expect(await app.read('/tmp/repairs')).toBe('repaired');
      await app.shell(`test -e ${extension} && test ! -e /tmp/match.so`);
    });
  }
});

for (const [feature, match] of [
  ['routed replies', 'conntrack'],
  ['an automatic gateway', 'addrtype'],
] as const) {
  test(`preserves a manual address when PostDown removes the match for ${feature}`, async ({
    app,
    api,
    request,
  }) => {
    const filtering = match === 'conntrack';
    // The filter must check conntrack with no sites on either generation.
    const sites = filtering ? [] : ['0.0.0.0/0'];
    const extension = '/usr/lib/xtables/libxt_' + match + '.so';
    await api.post(iface, {
      ...(await api.json(iface)),
      firewallEnabled: filtering,
    });
    const scenario = await restartScenario(app, api, request, 51820);
    if (!filtering) {
      await api.post(scenario.client, {
        ...(await api.json(scenario.client)),
        serverAllowedIps: sites,
      });
    }
    const original = await scenario.arm(
      'postDown',
      `mv ${extension} /tmp/match.so`
    );
    await scenario.stageNetwork();
    for (let attempt = 0; attempt < 2; attempt++) {
      await scenario.expectRejected({ ready: false });
      await app.shell('test ! -e /sys/class/net/wg0 && test -e /tmp/match.so');
      if (filtering) {
        const { restartReason } = await api.json(iface);
        expect(restartReason).toContain('IPv4 conntrack');
        if (attempt === 0) {
          expect(restartReason).toContain('restore serving tunnel');
        }
      }
    }
    await app.execServer(['mv', '/tmp/match.so', extension]);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original, sites);
  });
}

test('requires a free staged port on warm restart and allows PreUp handoff on cold start', async ({
  app,
  api,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage('preDown', 'true');
  await app.execServer(['wireguard-go', 'wg-port-owner']);
  await app.execServer(['wg', 'set', 'wg-port-owner', 'listen-port', '51901']);
  await api.post('/api/admin/hooks', {
    preUp: 'wg set wg-port-owner listen-port 51902',
    postUp: '',
    preDown: '',
    postDown: '',
  });
  await scenario.expectRejected({ ready: true, hookRan: false });
  expect(await scenario.expectPreviousNetwork()).toEqual(original);
  await app.stopProcess('TERM');
  await app.startProcess();
  await expect(async () => {
    expect(await app.show('listen-port')).toBe('51901');
  }).toPass({ timeout: 10_000 });
  expect(
    await app.execServer(['wg', 'show', 'wg-port-owner', 'listen-port'])
  ).toBe('51902');
  await scenario.expectReplacement(original);
});

test('maintenance retries a live site after a rejected restart without activating the staged network', async ({
  app,
  api,
  request,
}) => {
  test.slow();
  const scenario = await restartScenario(app, api, request);
  const saved = await api.json(iface);
  const profile = await api.download(scenario.client);
  const original = await scenario.stage('preDown', 'true');
  await api.post(iface, { ...saved, port: 51901, firewallEnabled: true });
  const client = await api.json(scenario.client);
  const site = '192.0.2.0/24';
  const ordinarySite = '203.0.113.0/24';
  const endpoint = '198.51.100.10:51820';
  await startPortHolder(app, 51901);
  await app.execServer(['ip', 'route', 'add', site, 'dev', 'lo']);
  await scenario.editClient(
    {
      ...client,
      serverAllowedIps: [site, ordinarySite],
      firewallIps: ['198.51.100.11:443/tcp'],
      serverEndpoint: endpoint,
    },
    409
  );
  const checkServing = async () => {
    expect(await generation(app)).toEqual(original);
    expect(await app.show('listen-port')).toBe(String(saved.port));
    const [key, ...allowed] = (await app.show('allowed-ips')).split(/[\s,]+/);
    expect(key).toBe(client.publicKey);
    expect(allowed.sort()).toEqual(
      ['10.8.0.42/32', client.ipv6Address + '/128', site, ordinarySite].sort()
    );
    expect(await app.show('endpoints')).toBe(
      client.publicKey + '\t' + endpoint
    );
    await expectGateways(app, [
      '10.8.0.1/24',
      'fdcc:ad94:bacf:61a4::cafe:1/112',
    ]);
    expect(
      await app.execServer(['ip', 'route', 'show', 'exact', ordinarySite])
    ).toContain(ordinarySite + ' dev wg0');
    expect(
      await app.execServer(['iptables', '-w', '-S', 'WG_CLIENTS_wg0'])
    ).toMatch(
      /-s 10\.8\.0\.42\/32 -d 198\.51\.100\.11\/32 -p tcp .*--dport 443 .* -j ACCEPT/
    );
    expect(await scenario.allocation()).toEqual({
      address: '10.8.0.42',
      publications: 0,
    });
    expect(await api.download(scenario.client)).toBe(profile);
    expect((await request.get('/api/health')).status()).toBe(204);
    expect(await app.read('/tmp/runs')).toBe('');
  };
  await checkServing();
  await scenario.expectRejected({ ready: true, hookRan: false });
  const status = await api.json(iface);
  expect(status.syncReason).toContain(site);
  expect(status.restartReason).toContain('51901');
  await checkServing();
  await app.execServer(['ip', 'route', 'del', site, 'dev', 'lo']);
  await expect
    .poll(() => app.execServer(['ip', 'route', 'show', 'exact', site]), {
      timeout: 75000,
      intervals: [1000],
    })
    .toContain('dev wg0');
  await checkServing();
  const synced = await api.json(iface);
  expect(synced.syncReason).toBeUndefined();
  expect(synced.restartReason).toBe(status.restartReason);
  await api.post(iface, { ...saved, firewallEnabled: true });
  await api.post(iface + '/cidr', {
    ipv4Cidr: saved.ipv4Cidr,
    ipv6Cidr: saved.ipv6Cidr,
  });
  expect((await api.json(iface)).restartRequired).toBe(false);
  await checkServing();
  await scenario.editClient(client);
  await scenario.stageNetwork();
  await app.shell(releasePort);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
});

async function expectPortConflict(
  app: App,
  api: Awaited<ReturnType<typeof admin>>
) {
  const status = await api.json(iface);
  expect(status.restartReason).toContain('51901');
  expect(status.pendingFields.sort()).toEqual(['ipv4Cidr', 'port']);
  expect(status.syncReason).toBeUndefined();
  expect(await app.execServer(['wg', 'show', 'wg-holder', 'listen-port'])).toBe(
    '51901'
  );
  expect(JSON.parse(await app.read(record)).addressPlan).toBeUndefined();
}

test('rejects an occupied port before PreDown and activates the corrected proposal', async ({
  app,
  api,
  page,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage('preDown', 'true');
  await startPortHolder(app, 51901);
  for (let attempt = 0; attempt < 2; attempt++) {
    await scenario.expectRejected({ ready: true, hookRan: false });
    await expectPortConflict(app, api);
    expect(await scenario.expectPreviousNetwork()).toEqual(original);
  }
  await admin(page.request, app.url);
  await goto(page, '/admin/interface');
  const notice = page
    .getByRole('status')
    .filter({ hasText: 'Restart required' });
  await expect(notice).toContainText('51901');
  // Pool-only edits do not contact the manager. Returning to the original
  // proposal must not bring its old rejection back.
  const { ipv6Cidr } = await api.json(iface);
  for (const ipv4Cidr of ['10.92.0.0/24', '10.91.0.0/24']) {
    await api.post(iface + '/cidr', { ipv4Cidr, ipv6Cidr });
    expect((await api.json(iface)).restartReason).toBeUndefined();
  }
  await reload(page);
  await expect(notice).toBeVisible();
  await expect(notice).not.toContainText('51901');
  expect(await scenario.expectPreviousNetwork()).toEqual(original);
  await app.shell(releasePort);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
});

test('publishes the new subnet and port when the down hook leaves the port free', async ({
  app,
  api,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage('preDown', 'true');
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
});

for (const phase of ['preDown', 'postDown'] as const) {
  test(`removes a grant revoked by ${phase} when it also blocks the port`, async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    await startPortHolder(app);
    const original = await scenario.stage(
      phase,
      `node -e 'new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db").exec("UPDATE clients_table SET enabled = 0")' && wg set wg-holder listen-port 51901`
    );
    await api.post('/api/admin/hooks', {
      preUp: '',
      postUp: 'wg show %i peers > /tmp/restored-grants',
      preDown: '',
      postDown: '',
    });
    const observe = async () => {
      await expectPortConflict(app, api);
      expect((await api.json(scenario.client)).enabled).toBe(false);
      expect(await app.peers()).toEqual([]);
      expect(await app.show('listen-port')).toBe('51820');
      if (phase === 'postDown') {
        expect(await app.read('/tmp/restored-grants')).toBe('');
      }
      return generation(app);
    };
    const previous = await scenario.expectRejectedTwice(
      phase,
      original,
      observe
    );
    await app.shell(releasePort);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(previous, 'disabled');
  });

  test(`rejects a port taken during ${phase} and retries without replaying the hook`, async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    await startPortHolder(app);
    const original = await scenario.stage(
      phase,
      'wg set wg-holder listen-port 51901'
    );
    // PreUp could free the proposed port. A changed warm port has to
    // pass the check first, even if the previous network is restored.
    await api.post('/api/admin/hooks', {
      preUp:
        'if test {{port}} = 51901; then wg set wg-holder listen-port 51902; fi',
      postUp: '',
      preDown: '',
      postDown: '',
    });
    const observe = async () => {
      await expectPortConflict(app, api);
      return scenario.expectPreviousNetwork();
    };

    const serving = await scenario.expectRejectedTwice(
      phase,
      original,
      observe
    );

    await app.shell(releasePort);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(serving);
  });
}

test('removes a grant revoked by PostUp on the restored network', async ({
  app,
  api,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  await startPortHolder(app);
  const original = await scenario.stage(
    'postDown',
    'wg set wg-holder listen-port 51901'
  );
  await api.post('/api/admin/hooks', {
    preUp: '',
    postUp: `if test {{port}} = 51820; then
      wg show %i peers >> /tmp/restored-grants &&
      node -e 'new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db").exec("UPDATE clients_table SET enabled = 0")'
    fi`,
    preDown: '',
    postDown: '',
  });
  const serving = await scenario.expectRejectedTwice(
    'postDown',
    original,
    async () => {
      await expectPortConflict(app, api);
      expect((await api.json(iface)).restartReason).toContain('51820');
      expect(await app.read('/tmp/restored-grants')).toBe(
        scenario.peer.publicKey
      );
      expect((await api.json(scenario.client)).enabled).toBe(false);
      expect(await app.peers()).toEqual([]);
      expect(await app.show('listen-port')).toBe('51820');
      return generation(app);
    }
  );
  await app.shell(releasePort);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(serving, 'disabled');
  expect((await api.json(iface)).syncPending).toBe(false);
});

test('preserves the manual address if another listener wins the bind after preparation', async ({
  app,
  api,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage('preDown', 'true');
  await startPortHolder(app);
  await app.shell('touch /tmp/take-port');
  // The changed warm port has passed its last check before PreUp runs.
  await api.post('/api/admin/hooks', {
    preUp:
      'if test -f /tmp/take-port; then ip -details link show dev %i > /tmp/binding && wg set wg-holder listen-port {{port}}; fi',
    postUp: '',
    preDown: '',
    postDown: '',
  });
  await scenario.expectRejected({ ready: false });
  expect((await api.json(iface)).restartReason).toContain(
    'bind UDP listen port 51901'
  );
  if (process.env.E2E_WG_DRIVER) {
    expect((await app.read('/tmp/binding')).includes('tun type tun')).toBe(
      process.env.E2E_WG_DRIVER === 'userspace'
    );
  }
  expect(await app.execServer(['wg', 'show', 'wg-holder', 'listen-port'])).toBe(
    '51901'
  );
  await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
  const failed = JSON.parse(await app.read(record));
  expect(failed).toMatchObject({
    phase: 'held',
    failed: 'startup after PreUp',
    namespace: original.namespace,
    linkGroup: expect.any(Number),
  });
  expect(failed.addressPlan).toBeUndefined();
  expect(failed.linkGroup).not.toBe(original.linkGroup);

  await app.shell('rm /tmp/take-port && wg set wg-holder listen-port 51902');
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
});

for (const phase of ['preDown', 'postDown'] as const) {
  const hook = phase === 'preDown' ? 'PreDown' : 'PostDown';
  test(`stays unready when ${hook} blocks the export needed by both networks`, async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const target = '/etc/wireguard/wg0.conf';
    const original = await scenario.stage(
      phase,
      `mv ${target} /etc/wireguard/saved.conf && mkdir ${target}`
    );

    for (let attempt = 0; attempt < 2; attempt++) {
      await scenario.expectRejected({ ready: false });
      await app.execServer(['test', '-d', target]);
      expect((await api.json(iface)).restartReason).toContain('wg0.conf');
      if (phase === 'preDown') {
        expect(await scenario.expectPreviousNetwork()).toEqual(original);
      } else {
        await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
        await app.execServer(['test', '!', '-e', record]);
      }
    }

    await app.execServer(['rmdir', target]);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original);
  });
}

for (const handoff of ['PreUp', 'manual release'] as const) {
  test(`reclaims the previous listen port after PostDown by ${handoff}`, async ({
    app,
    api,
    request,
  }) => {
    const port = (await api.json(iface)).port;
    const scenario = await restartScenario(app, api, request, port);
    await startPortHolder(app);
    const original = await scenario.stage(
      'postDown',
      'wg set wg-holder listen-port {{port}}'
    );
    const ownerPort = () =>
      app.execServer(['wg', 'show', 'wg-holder', 'listen-port']);
    if (handoff === 'PreUp') {
      await api.post('/api/admin/hooks', {
        preUp: releasePort,
        postUp: '',
        preDown: '',
        postDown: '',
      });
    } else {
      for (let attempt = 0; attempt < 2; attempt++) {
        await scenario.expectRejected({ ready: false });
        expect(await ownerPort()).toBe(String(port));
        await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
      }
      await app.stopProcess('TERM');
      await app.startProcess();
      await expect(async () => {
        expect((await api.json(iface)).restartReason).toContain(String(port));
      }).toPass({ timeout: 10_000 });
      expect(await scenario.savedAddress()).toBe('10.8.0.42');
      expect((await request.get('/api/health')).status()).toBe(503);
      expect(await ownerPort()).toBe(String(port));
      await app.shell(releasePort);
    }
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original);
    expect(await ownerPort()).toBe('51902');
  });
}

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

test('retries both client addresses on the same generation after SQLite aborts the second update', async ({
  app,
  api,
  request,
}) => {
  const peers: {
    url: string;
    publicKey: string;
    ipv6Address: string;
    manual: string;
    next: string;
  }[] = [];
  for (const [manual, next] of [
    ['10.8.0.42', '10.91.0.2'],
    ['10.8.0.43', '10.91.0.3'],
  ] as const) {
    const url = await api.create('Client at ' + manual);
    const peer = await api.json(url);
    await api.post(url, { ...peer, ipv4Address: manual });
    peers.push({ url, ...peer, manual, next });
  }
  const checkAllocation = async (version: 'manual' | 'next') => {
    const rows = await app.sqlite(
      'console.log(JSON.stringify(db.prepare("SELECT ipv4_address FROM clients_table ORDER BY id").all()))'
    );
    expect(JSON.parse(rows)).toEqual(
      peers.map((peer) => ({ ipv4_address: peer[version] }))
    );
    for (const peer of peers) {
      const profile = await api.download(peer.url);
      expect(profile.match(/^Address = .+$/gm)).toEqual([
        `Address = ${peer[version]}/32, ${peer.ipv6Address}/128`,
      ]);
    }
    const live = (await app.show('allowed-ips')).split('\n').map((line) => {
      const [key, ...prefixes] = line.split(/[\s,]+/);
      return [key, ...prefixes.sort()];
    });
    expect(live.sort()).toEqual(
      peers
        .map((peer) => [
          peer.publicKey,
          peer.next + '/32',
          peer.ipv6Address + '/128',
        ])
        .sort()
    );
    expect((await request.get('/api/health')).status()).toBe(
      version === 'manual' ? 503 : 204
    );
  };
  await api.post(
    iface + '/cidr',
    stagedSubnet((await api.json(iface)).ipv6Cidr)
  );
  const original = await generation(app);
  const fault = `CREATE TRIGGER reject_second BEFORE UPDATE OF ipv4_address ON clients_table
    WHEN OLD.ipv4_address = '10.8.0.43' AND EXISTS (SELECT 1 FROM clients_table WHERE ipv4_address = '10.91.0.2')
    BEGIN SELECT RAISE(ABORT, 'second update blocked'); END`;
  await app.sqlite('db.exec(process.argv[1])', fault);
  await expect(api.post(iface + '/restart')).rejects.toThrow();
  // Nitro hides unhandled SQLite errors in the HTTP response.
  await expect
    .poll(async () => (await app.logs()).includes('second update blocked'))
    .toBe(true);
  const replacement = await generation(app);
  expect(replacement.linkGroup).not.toBe(original.linkGroup);
  await checkAllocation('manual');
  await app.sqlite('db.exec("DROP TRIGGER reject_second")');
  await api.post(iface + '/restart');
  expect(await generation(app)).toEqual(replacement);
  await checkAllocation('next');
});

test('recovers a deletion committed before the manager could receive it', async ({
  app,
  api: { headers, json, create, post },
  request,
}) => {
  const link = await app.execServer(['ip', '-details', 'link', 'show', 'wg0']);
  test.skip(link.includes('tun type tun'), 'Requires a surviving kernel link');
  const client = await create('Deleted during crash');
  const removed = await json(client);
  const kept = await json(await create('Survivor'));
  await post('/api/admin/hooks', {
    preUp: '',
    postUp: '',
    preDown:
      'wg show %i peers > /tmp/at-stop && cp "$CONFIG_FILE" /tmp/at-stop.conf',
    postDown: '',
  });
  await post(iface + '/restart');
  const pending = () =>
    app.sqlite(
      'console.log(db.prepare("SELECT public_key FROM peer_withdrawals_table").get()?.public_key ?? "")'
    );
  const worker = await app.shell('pidof tunnel-manager');
  expect(worker).toMatch(/^[1-9]\d*$/);
  await app.execServer(['kill', '-STOP', worker]);
  // The HTTP reply is lost. Observe the commit from another connection,
  // then kill the parent while the old device is still serving both peers.
  const deletion = request.delete(client, { headers }).catch(() => undefined);
  try {
    await expect.poll(pending).toBe(removed.publicKey);
    expect(await app.peers()).toContain(removed.publicKey);
  } finally {
    await app.stopProcess('KILL');
    await deletion;
  }
  await app.startProcess();
  await expect(async () => {
    expect((await request.get('/api/health')).status()).toBe(204);
  }).toPass({ timeout: 15_000 });
  expect(await app.read('/tmp/at-stop')).toBe(kept.publicKey);
  const config = await app.read('/tmp/at-stop.conf');
  expect(config).toContain(kept.publicKey);
  expect(config).not.toContain(removed.publicKey);
  expect(await app.peers()).toEqual([kept.publicKey]);
  expect(await pending()).toBe('');
});

for (const disable of ['API', 'SQLite']) {
  test(`withdraws a stale allocation before PreDown after a disable via ${disable}`, async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const original = await scenario.stage('preDown', 'true');
    await api.post('/api/admin/hooks', {
      preUp: '',
      postUp: '',
      preDown: 'wg show %i peers > /tmp/remaining-grants',
      postDown: '',
    });
    const sql = (statement: string) =>
      app.sqlite('db.exec(process.argv[1])', statement);
    await sql(
      "CREATE TRIGGER reject_address BEFORE UPDATE OF ipv4_address ON clients_table BEGIN SELECT RAISE(ABORT, 'blocked'); END"
    );
    await scenario.expectRejected({ ready: false });
    const pending = await scenario.expectActivated(original);
    await sql('DROP TRIGGER reject_address');
    if (disable === 'API') {
      await api.post(scenario.client + '/disable');
      expect(await scenario.savedAddress()).toBe('10.8.0.42');
      await api.post(iface + '/restart');
    } else {
      await sql('UPDATE clients_table SET enabled=0');
      await api.post(iface + '/restart');
    }
    expect(await app.read('/tmp/remaining-grants')).toBe('');
    expect((await generation(app)).linkGroup).not.toBe(pending.linkGroup);
    expect(await app.peers()).toEqual([]);
    expect(await scenario.savedAddress()).toBe('10.91.0.2');
    expect((await request.get('/api/health')).status()).toBe(204);
  });
}

for (const renumber of [false, true]) {
  test(`revokes a peer disabled by PostUp ${renumber ? 'with' : 'without'} renumbering`, async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const original = await scenario.arm('preDown', 'true');
    if (renumber) {
      await scenario.stageNetwork();
    }
    await api.post('/api/admin/hooks', {
      preUp: '',
      postUp: `node -e 'new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db").exec("UPDATE clients_table SET enabled = 0")'`,
      preDown: 'wg show %i peers > /tmp/remaining-grants',
      postDown: '',
    });
    await scenario.expectRejected({ ready: false });
    await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
    expect(await app.read('/tmp/remaining-grants')).toBe('');
    await api.post(iface + '/restart');
    expect((await generation(app)).linkGroup).not.toBe(original.linkGroup);
    expect(await scenario.savedAddress()).toBe(
      renumber ? '10.91.0.2' : '10.8.0.42'
    );
    expect(await app.peers()).toEqual([]);
    expect((await request.get('/api/health')).status()).toBe(204);
  });
}

test('withholds addresses if PostUp removes the gateway', async ({
  app,
  api,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage('preDown', 'true');
  const hooks = { preUp: '', postUp: '', preDown: '', postDown: '' };
  await api.post('/api/admin/hooks', {
    ...hooks,
    postUp: 'ip -4 addr flush dev %i',
  });
  await scenario.expectRejected({ ready: false });
  await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
  await api.post('/api/admin/hooks', hooks);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
  expect(await app.shell('ip -4 addr show dev wg0')).toContain('10.91.0.1/24');
});

test('recovers the serving subnet after a crash between PostUp and the SQLite commit', async ({
  app,
  api,
  request,
}) => {
  const link = await app.execServer(['ip', '-details', 'link', 'show', 'wg0']);
  test.skip(link.includes('tun type tun'), 'Requires a surviving kernel link');
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage('preDown', 'true');
  // Stop the caller while Go finishes startup and writes its reply.
  await api.post('/api/admin/hooks', {
    preUp: '',
    postUp:
      'if test -f /tmp/freeze; then rm /tmp/freeze && kill -STOP "$(cat /tmp/e2e-node.pid)"; fi',
    preDown: `node -e '${scenario.readAddress}' >> /tmp/addresses-at-teardown`,
    postDown: '',
  });
  await app.execServer(['touch', '/tmp/freeze']);
  const restarting = api.post(iface + '/restart').catch(() => {});
  let interrupted: typeof original;
  try {
    await expect(async () => {
      const journal = JSON.parse(await app.read(record));
      expect(journal.addressPlan).toMatch(/^[a-f0-9]{64}$/);
    }).toPass({ timeout: 10_000 });
    expect(await scenario.savedAddress()).toBe('10.8.0.42');
    interrupted = await scenario.expectActivated(original);
  } finally {
    await app.stopProcess('KILL');
    await restarting;
  }
  await app.startProcess();
  await expect(async () => {
    expect((await request.get('/api/health')).status()).toBe(204);
  }).toPass({ timeout: 10_000 });
  expect(await app.read('/tmp/addresses-at-teardown')).toBe('10.91.0.2');
  await scenario.expectReplacement(interrupted);
});

test('maintenance resumes a corrected PreDown checkpoint without repeating the hook', async ({
  app,
  api,
  request,
}) => {
  test.setTimeout(120_000);
  const userspace = (await app.shell('ip -details link show wg0')).includes(
    'tun type tun'
  );
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage(
    'preDown',
    `mv ${record} ${record}.previous && mkdir ${record}`
  );
  await scenario.expectRejected({ ready: false });
  if (userspace) {
    await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
  } else {
    expect(
      await generation(app, { up: false, record: record + '.previous' })
    ).toEqual(original);
    expect(await app.peers()).toEqual([]);
  }
  await app.shell(`rmdir ${record} && mv ${record}.previous ${record}`);
  await expect
    .poll(async () => (await request.get('/api/health')).status(), {
      timeout: 75_000,
      intervals: [1000],
    })
    .toBe(204);
  await scenario.expectReplacement(original);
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
    .then(
      (response) => response.ok(),
      () => false
    )
    .finally(() => {
      settled = true;
    });
  const pid = await liveHookPid(app, '/tmp/restart-hook');
  expect(settled).toBe(false);
  const signaled = Date.now();
  await app.stopProcess('TERM');
  expect(Date.now() - signaled).toBeLessThan(10_000);
  expect(await restart).toBe(false);
  await app.execServer(['sh', '-ec', '! kill -0 "$1" 2>/dev/null', 'sh', pid]);
  await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
});

test('SIGTERM cancels a queued save and leaves interrupted PreDown for inspection', async ({
  app,
  api,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage(
    'preDown',
    'echo $$ > /tmp/blocked-down; exec sleep 120'
  );
  const restarting = api.post(iface + '/restart').catch(() => {});
  const pid = await liveHookPid(app, '/tmp/blocked-down');
  const peerOperations = async () =>
    (await app.logs()).split('Queued peer operation').length - 1;
  const before = await peerOperations();
  const queued = request.post(scenario.client, {
    headers: api.headers,
    data: { ...scenario.peer, name: 'Queued', ipv4Address: '10.8.0.42' },
  });
  await expect.poll(peerOperations).toBe(before + 1);
  expect(await scenario.expectPreviousNetwork()).toEqual(original);
  const signaled = Date.now();
  await app.stopProcess('TERM');
  expect(Date.now() - signaled).toBeLessThan(10_000);
  await restarting;
  expect((await queued).status()).toBeGreaterThanOrEqual(500);
  await app.execServer(['sh', '-ec', '! kill -0 "$1" 2>/dev/null', 'sh', pid]);
  await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
  expect(await scenario.allocation()).toEqual({
    address: '10.8.0.42',
    publications: 0,
  });
  await app.startProcess();
  await expect(async () => {
    expect((await api.json(iface)).restartReason).toContain('PreDown');
  }).toPass({ timeout: 10_000 });
  expect((await request.get('/api/health')).status()).toBe(503);
  expect((await api.json(scenario.client)).name).toBe(scenario.peer.name);
  expect(await api.download(scenario.client)).toContain(
    'Address = 10.8.0.42/32'
  );
  expect(await app.read('/tmp/runs')).toBe('ran');
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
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

for (const phase of ['preDown', 'postDown'] as const) {
  const renumber = phase === 'postDown';
  test(`rejects a peer disabled by ${phase} ${renumber ? 'with' : 'without'} renumbering`, async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const disable = `node -e 'const db = new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db");
      db.prepare("UPDATE clients_table SET enabled = 0 WHERE id = ?").run(${scenario.peer.id});'`;
    const original = await scenario.arm(phase, disable);
    const other = await api.create('Remaining peer');
    const enabled = await api.json(other);
    if (renumber) {
      await scenario.stageNetwork();
    }
    expect(await generation(app)).toEqual(original);
    expect((await app.peers()).sort()).toEqual(
      [scenario.peer.publicKey, enabled.publicKey].sort()
    );
    await scenario.expectRejected({ ready: false });
    expect((await api.json(scenario.client)).enabled).toBe(false);
    await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);

    await api.post(iface + '/restart');
    const current = await generation(app);
    expect(current.namespace).toBe(original.namespace);
    expect(current.linkGroup).not.toBe(original.linkGroup);
    expect(await app.peers()).toEqual([enabled.publicKey]);
    const address = renumber ? '10.91.0.3' : enabled.ipv4Address;
    expect((await api.json(other)).ipv4Address).toBe(address);
    expect(await app.show('allowed-ips')).toContain(address + '/32');
    expect(await scenario.savedAddress()).toBe(
      renumber ? '10.91.0.2' : '10.8.0.42'
    );
    expect((await request.get('/api/health')).status()).toBe(204);
    expect(await app.read('/tmp/runs')).toBe('ran');
  });
}

test('repairs two malformed saved endpoints across separate client saves', async ({
  app,
  request,
  api: { create, json, post },
}) => {
  const first = await create('First site');
  const second = await create('Second site');
  const savedEndpoints = async () =>
    JSON.parse(
      await app.execServer([
        'node',
        '-e',
        `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db', { readOnly: true });
         const rows = db.prepare('SELECT server_endpoint FROM clients_table ORDER BY id').all();
         console.log(JSON.stringify(rows.map(row => row.server_endpoint)));`,
      ])
    );
  await app.stopProcess('TERM');
  await app.execServer([
    'node',
    '-e',
    `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
     db.prepare('UPDATE clients_table SET server_endpoint = ?').run('missing-port');`,
  ]);
  await app.startProcess();
  await expectRestartRequired(json, true);
  const repaired = await json(first);
  await post(first, { ...repaired, serverEndpoint: null });
  expect(await savedEndpoints()).toEqual([null, 'missing-port']);
  const remaining = await json(second);
  expect((await json(iface)).restartReason).toContain(
    `client ${remaining.id} has an invalid endpoint`
  );
  expect(await app.execServer(['wg', 'show', 'interfaces'])).toBe('');
  expect((await request.get('/api/health')).status()).toBe(503);
  await post(second, { ...remaining, serverEndpoint: null });
  expect(await savedEndpoints()).toEqual([null, null]);
  await expectRestartRequired(json, false);
  expect((await request.get('/api/health')).status()).toBe(204);
  expect((await app.peers()).sort()).toEqual(
    [repaired.publicKey, remaining.publicKey].sort()
  );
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
  const original = await generation(app);
  const deferred = await request.post(iface + '/restart', { headers });
  expect(deferred.status()).toBe(409);
  expect((await deferred.json()).message).toContain('routing rule priorities');

  const reason = (await json(iface)).routingRestartReason;
  expect(reason).toContain('routing rule priorities');
  expect(reason).not.toContain('tunnel is down');
  // PostDown could have freed the priority. Its failure to do so
  // restores table 100 and arms a fresh generation's shutdown hooks.
  const restored = await generation(app);
  expect(restored.namespace).toBe(original.namespace);
  expect(restored.linkGroup).not.toBe(original.linkGroup);
  expect(await app.shell('ip -4 route show table 100 default')).toContain(
    'default dev wg0'
  );
  expect((await request.get('/api/health')).status()).toBe(204);

  const restoredLog = [
    'PostUp 100 100 100',
    'PreDown 100 100 auto',
    'PostDown 100 100 auto',
    'PostUp 100 100 auto',
  ];
  const tables = () => app.read('/tmp/tables');
  expect(await tables()).toBe(restoredLog.join('\n'));
  await app.stopProcess('KILL');
  expect(await tables()).toBe(restoredLog.join('\n'));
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
  const recoveredLog = [
    ...restoredLog,
    'PreDown 100 100 auto',
    'PostDown 100 100 auto',
  ];
  expect(await tables()).toBe(recoveredLog.join('\n'));
  await app.shell('ip -4 rule del ' + hostRule);
  await post(iface + '/restart');
  expect((await json(iface)).restartRequired).toBe(false);
  expect(await tables()).toBe(
    [...recoveredLog, 'PostUp auto auto auto'].join('\n')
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
      const next = current.gateway?.tag;
      return (
        current.phase === 'ready' &&
        typeof next === 'string' &&
        next.length > 0 &&
        next !== tag
      );
    })
    .toBe(true);
  expect(await mangle()).not.toContain(tag);
  expect(await rules()).toMatch(/not .*fwmark/);
  expect(await rules()).toContain('lookup 741');
  expect((await rules()).match(/not .*fwmark/g)).toHaveLength(1);
  expect(JSON.parse(await readRecord()).gateway.tag).not.toBe(tag);
});

test('refreshes the restart notice when a boot hook fails after page load', async ({
  app,
  page,
  api: { post },
}) => {
  await post('/api/admin/hooks', {
    preUp: '',
    postUp:
      'touch /tmp/boot-hook; while ! test -f /tmp/release-hook; do sleep 0.1; done; false',
    preDown: '',
    postDown: '',
  });
  await app.stopProcess('TERM');
  await app.startProcess();
  const notice = page
    .getByRole('status')
    .filter({ hasText: 'Restart required' });
  const port = page.getByLabel('Port', { exact: true });
  try {
    await expect(async () => {
      await app.execServer(['test', '-f', '/tmp/boot-hook']);
    }).toPass({ timeout: 10_000 });
    await admin(page.request, app.url);
    await goto(page, '/admin/interface');
    await expect(notice).toHaveText('Restart required');
    await port.fill('51830');
  } finally {
    await app.execServer(['touch', '/tmp/release-hook']);
  }
  await expect(notice).toContainText('PostUp failed for wg0');
  await expect(port).toHaveValue('51830');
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
    let session: Awaited<ReturnType<typeof admin>> | undefined;
    await expect(async () => {
      session ??= await admin(api, origin);
      expect(await session.json(iface)).toMatchObject({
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

test('recreates an unmarked kernel tunnel on the configured name', async ({
  app,
  request,
}) => {
  const link = await app.execServer(['ip', '-details', 'link', 'show', 'wg0']);
  test.skip(link.includes('tun type tun'), 'Requires kernel WireGuard');
  const publicKey = await app.serverPublicKey();
  await app.stopProcess('TERM');
  await app.execServer(['test', '!', '-e', record]);
  await app.execServer(['ip', 'link', 'add', 'wg0', 'type', 'wireguard']);
  const previous = await app.read('/sys/class/net/wg0/ifindex');
  await app.startProcess();
  await expect(async () => {
    expect((await request.get('/api/health')).status()).toBe(204);
    expect(await app.serverPublicKey()).toBe(publicKey);
    expect(await app.read('/sys/class/net/wg0/ifindex')).not.toBe(previous);
    expect(JSON.parse(await app.read(record)).phase).toBe('ready');
  }).toPass({ timeout: 15_000 });
});

for (const driver of ['kernel', 'userspace'] as const) {
  test(`preserves a separately managed ${driver} WireGuard interface until its owner stops it`, async ({
    app,
    request,
    api: { headers, json, post },
  }) => {
    if (driver === 'kernel') {
      const link = await app.execServer([
        'ip',
        '-details',
        'link',
        'show',
        'wg0',
      ]);
      test.skip(link.includes('tun type tun'), 'Requires kernel WireGuard');
    }
    const publicKey = await app.serverPublicKey();
    await app.stopProcess('TERM');
    await app.execServer(['test', '!', '-e', record]);
    if (driver === 'kernel') {
      await app.execServer([
        'ip',
        'link',
        'add',
        'wg0',
        'group',
        '42',
        'type',
        'wireguard',
      ]);
    } else {
      await app.execServer(['wireguard-go', 'wg0']);
    }
    await app.shell('wg genkey | wg set wg0 private-key /dev/stdin');
    await app.execServer(['ip', 'link', 'set', 'wg0', 'up']);
    const foreignKey = await app.serverPublicKey();
    expect(foreignKey).not.toBe(publicKey);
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
    // A manual restart must respect a different generation or daemon.
    const result = await request.post(iface + '/restart', { headers });
    expect(result.status()).toBe(409);
    expect((await result.json()).message).toContain(
      'not the expected VPN tunnel'
    );
    expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(previous);
    expect(await app.serverPublicKey()).toBe(foreignKey);
    await app.execServer(['test', '!', '-e', record]);

    await app.execServer(['ip', 'link', 'del', 'dev', 'wg0']);
    // wireguard-go owns the public socket until its shutdown completes.
    await expect(async () => {
      await app.execServer(['test', '!', '-e', '/var/run/wireguard/wg0.sock']);
    }).toPass({ timeout: 15_000 });
    await post(iface + '/restart');
    await expect(async () => {
      expect((await request.get('/api/health')).status()).toBe(204);
      expect(await app.serverPublicKey()).toBe(publicKey);
      expect(await app.read('/sys/class/net/wg0/ifindex')).not.toBe(previous);
      expect(JSON.parse(await app.read(record)).phase).toBe('ready');
    }).toPass({ timeout: 15_000 });
  });
}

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

for (const phase of ['PreUp', 'PostUp', 'PreDown', 'PostDown'] as const) {
  test(`resumes after a kill during ${phase} without replaying down hooks`, async ({
    app,
    request,
    api,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const effects = '/etc/wireguard/hook-effects';
    const pause =
      "if test -e /tmp/pause; then rm /tmp/pause; sh -c 'echo $$ >/tmp/paused-hook; exec sleep 60'; :; fi";
    const command = (name: string) =>
      `echo ${name} >> ${effects}; ${name === phase ? pause : ''}`;
    await api.post('/api/admin/hooks', {
      preUp: command('PreUp'),
      postUp: command('PostUp'),
      preDown: command('PreDown'),
      postDown: command('PostDown'),
    });
    if (phase.endsWith('Down')) {
      await api.post(iface + '/restart');
    }
    const original = await scenario.expectPreviousNetwork();
    await scenario.stageNetwork();
    await app.execServer(['touch', '/tmp/pause']);
    const cutover = api.post(iface + '/restart').catch(() => {});
    await liveHookPid(app, '/tmp/paused-hook');
    expect((await request.get('/api/health', { timeout: 5000 })).status()).toBe(
      503
    );
    expect(await scenario.savedAddress()).toBe('10.8.0.42');
    const interrupted = JSON.parse(await app.read(record));
    expect(interrupted.phase).toBe(phase);
    if (phase === 'PreDown') {
      expect(await scenario.expectPreviousNetwork()).toEqual(original);
    } else if (phase === 'PostDown') {
      expect(await app.execServer(['wg', 'show', 'interfaces'])).toBe('');
    } else if (phase === 'PostUp') {
      expect((await scenario.expectProposedNetwork()).linkGroup).not.toBe(
        original.linkGroup
      );
    } else {
      expect(await app.peers()).toEqual([]);
    }

    const complete = 'PreUp\nPostUp\nPreDown\nPostDown';
    const expected =
      phase === 'PreUp'
        ? 'PreUp'
        : phase === 'PostUp'
          ? 'PreUp\nPostUp'
          : complete;
    // The first recovery finishes pending cleanup. A second process must
    // preserve that inspection hold and leave the manual allocation intact.
    for (const signal of ['KILL', 'TERM'] as const) {
      await app.stopProcess(signal);
      if (signal === 'KILL') {
        await cutover;
      }
      await app.startProcess();
      await expect(async () => {
        expect(await api.json(iface)).toMatchObject({
          restartRequired: true,
          restartReason: expect.stringContaining(phase),
        });
      }).toPass({ timeout: 10_000 });
      expect(JSON.parse(await app.read(record))).toMatchObject({
        phase: 'held',
        linkGroup: interrupted.linkGroup,
        index: interrupted.index,
        namespace: interrupted.namespace,
      });
      expect((await request.get('/api/health')).status()).toBe(503);
      expect(await scenario.savedAddress()).toBe('10.8.0.42');
      expect(await app.read(effects)).toBe(expected);
      expect(await app.execServer(['wg', 'show', 'interfaces'])).toBe('');
    }
    await app.shell('! kill -0 "$(cat /tmp/paused-hook)" 2>/dev/null');
    await api.post(iface + '/restart');
    expect((await request.get('/api/health')).status()).toBe(204);
    expect(await scenario.savedAddress()).toBe('10.91.0.2');
    const replacement = await scenario.expectProposedNetwork();
    expect(replacement.linkGroup).not.toBe(interrupted.linkGroup);
    expect(replacement.namespace).toBe(original.namespace);
    await app.stopProcess('TERM');
    expect(await app.read(effects)).toBe(expected + '\n' + complete);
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
