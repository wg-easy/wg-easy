import { type App, expect, test } from './fixtures';
import { restartScenario } from './restartScenario';

async function supportsS4(app: App) {
  const [link] = JSON.parse(await app.shell('ip -d -j link show wg0'));
  if (link.linkinfo?.info_kind !== 'amneziawg') {
    return true;
  }
  // Check a separate kernel link. Older netlink versions ignore S4.
  const supported = await app.shell(`
    ip link add dev awg-probe type amneziawg
    trap 'ip link del awg-probe' EXIT
    awg set awg-probe s4 64 || true
    awg showconf awg-probe
  `);
  return /^S4 = 64$/m.test(supported);
}

async function requireS4(app: App) {
  test.skip(
    !(await supportsS4(app)),
    'The installed kernel driver lacks S4 support'
  );
}

test.describe('AmneziaWG padding', () => {
  test.use({ backend: 'awg', ipv6: true });

  test('revokes a peer while S4 and its MTU wait for Restart Interface', async ({
    app,
    api,
    request,
  }) => {
    await requireS4(app);
    const iface = '/api/admin/interface';
    const client = await api.create('Retired laptop');
    expect(await app.peers()).toEqual([(await api.json(client)).publicKey]);
    const mtu = () => app.read('/sys/class/net/wg0/mtu');
    const padding = () => app.shell("awg showconf wg0 | sed -n '/^S4 = /p'");
    const original = await mtu();

    await api.post(iface, { ...(await api.json(iface)), s4: 64, mtu: 1300 });
    expect(await api.json(iface)).toMatchObject({
      restartRequired: true,
      restartReason: expect.stringContaining('AmneziaWG'),
    });
    expect(await api.download(client)).toContain('S4 = 64');

    await api.post(client + '/disable');
    expect(await app.peers()).toEqual([]);
    expect(await mtu()).toBe(original);
    expect(await padding()).not.toContain('S4 = 64');

    await api.post(iface + '/restart');
    expect((await api.json(iface)).restartRequired).toBe(false);
    expect(await padding()).toBe('S4 = 64');
    expect(await mtu()).toBe('1300');
    expect(await app.peers()).toEqual([]);
    expect((await request.get('/api/health')).status()).toBe(204);
  });

  for (const phase of ['preDown', 'postDown'] as const) {
    test(`rechecks the proposed port's MTU after ${phase}`, async ({
      app,
      request,
      api,
    }) => {
      const iface = '/api/admin/interface';
      await requireS4(app);
      const response = await request.post(iface, {
        headers: api.headers,
        data: { ...(await api.json(iface)), mtu: null, s4: 64 },
      });
      expect(response.ok()).toBe(true);
      const scenario = await restartScenario(app, api, request);
      const endpoint = '198.51.100.77';
      await api.post(scenario.client, {
        ...(await api.json(scenario.client)),
        serverEndpoint: endpoint + ':51821',
      });
      await app.shell('ip rule add pref 100 ipproto udp sport 51901 table 600');
      const route = `ip route replace ${endpoint}/32 dev eth0 table 600 mtu`;
      const original = await scenario.stage(phase, route + ' 1360');

      async function expectTransport(mtu: number) {
        const device = await app.execServer(['awg', 'showconf', 'wg0']);
        expect(device.split('\n').filter((s) => s.startsWith('S4 = '))).toEqual(
          ['S4 = 64']
        );
        expect(await app.show('endpoints')).toBe(
          scenario.peer.publicKey + '\t' + endpoint + ':51821'
        );
        expect(await app.read('/sys/class/net/wg0/mtu')).toBe(String(mtu));
      }

      async function observe() {
        await expectTransport(1376);
        expect(
          await app.shell(
            `ip route get ${endpoint} ipproto udp sport 51901 dport 51821`
          )
        ).toContain('mtu 1360');
        return scenario.expectPreviousNetwork();
      }
      await expectTransport(1376);
      const previous = await scenario.expectRejectedTwice(
        phase,
        original,
        observe
      );

      await app.shell(route + ' 1450');
      await api.post(iface + '/restart');
      await scenario.expectReplacement(previous);
      await expectTransport(1326);
    });
  }

  test('rejects S4 on an older AmneziaWG kernel driver', async ({
    app,
    request,
    api,
  }) => {
    test.skip(await supportsS4(app), 'The installed driver supports S4');
    const iface = '/api/admin/interface';
    const before = await api.json(iface);
    const response = await request.post(iface, {
      headers: api.headers,
      data: { ...before, mtu: null, s4: 64 },
    });
    expect(response.status()).toBe(422);
    expect((await response.json()).message).toContain(
      'S3 and S4 require AmneziaWG 2.0 or newer'
    );
    expect((await api.json(iface)).s4).toBe(before.s4);
  });

  test('keeps the serving profile when padding exceeds the path MTU', async ({
    app,
    request,
    api: { create, download, json, headers },
  }) => {
    const iface = '/api/admin/interface';
    await requireS4(app);
    const before = await json(iface);
    const peer = await create('Padding witness');
    const profile = await download(peer);
    await app.connectClient(profile);
    await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(true);
    const index = await app.read('/sys/class/net/wg0/ifindex');
    const mtu = await app.read('/sys/class/net/wg0/mtu');

    const response = await request.post(iface, {
      headers,
      data: { ...before, mtu: null, s4: 200 },
    });
    expect(response.status()).toBe(422);
    expect((await response.json()).message).toContain('below the IPv6 minimum');
    expect(await json(iface)).toMatchObject({ s4: before.s4, mtu: before.mtu });
    expect(await download(peer)).toBe(profile);
    expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(index);
    expect(await app.read('/sys/class/net/wg0/mtu')).toBe(mtu);
    expect(await app.pingFromClient('10.8.0.1')).toBe(true);
  });
});

test.describe('dual-stack MTU', () => {
  test.use({ ipv6: true });

  test('keeps the IPv6 gateway reachable with explicit and automatic MTUs', async ({
    app,
    request,
    api: { post, json, headers, create, download },
  }) => {
    const iface = '/api/admin/interface';
    const settings = await json(iface);
    const peer = await create('Dual-stack peer');
    await app.connectClient(await download(peer));
    const ping = () => app.pingFromClient('fdcc:ad94:bacf:61a4::cafe:1');
    await expect.poll(ping).toBe(true);
    const rejected = await request.post(iface, {
      headers,
      data: { ...settings, mtu: 1200 },
    });
    expect(rejected.status()).toBe(400);
    expect((await json(iface)).mtu).toBe(settings.mtu);

    const links = JSON.parse(
      await app.execClient(['ip', '-4', '-j', 'address', 'show', 'dev', 'eth0'])
    );
    await app.execServer([
      'ip',
      'route',
      'add',
      links[0].addr_info[0].local + '/32',
      'dev',
      'eth0',
      'mtu',
      '1320',
    ]);
    await post(iface, { ...settings, mtu: null });
    expect(await app.read('/sys/class/net/wg0/mtu')).toBe('1280');
    expect(await ping()).toBe(true);
    await post(iface, { ...settings, mtu: 1420 });
    expect(await ping()).toBe(true);
  });
});

test('invalid interface settings preserve filtered traffic', async ({
  app,
  request,
  api: { post, json, headers, create, download },
}) => {
  const iface = '/api/admin/interface';
  await post(iface, { ...(await json(iface)), firewallEnabled: true });
  const settings = await json(iface);
  const peer = await create('Filtered peer');
  await app.connectClient(await download(peer));
  const ping = () => app.pingFromClient('10.8.0.1');
  await expect.poll(ping).toBe(true);
  for (const invalid of [{ mtu: 1400.5 }, { routingTable: '08' }]) {
    const rejected = await request.post(iface, {
      headers,
      data: { ...settings, ...invalid },
    });
    expect(rejected.status()).toBe(400);
    expect(await json(iface)).toMatchObject({
      mtu: settings.mtu,
      routingTable: settings.routingTable,
    });
    expect(await ping()).toBe(true);
  }

  await post(iface, { ...settings, mtu: 1400 });
  expect(await app.read('/sys/class/net/wg0/mtu')).toBe('1400');
});

for (const backend of ['wg', 'awg'] as const) {
  test.describe(backend, () => {
    // Set the bridge and veth MTU before the API connection negotiates its MSS.
    test.use({ backend, networkMtu: 1480 });
    test('saving the server MTU tunes the connected tunnel in place', async ({
      app,
      api: { post, json, create, download },
    }) => {
      await post('/api/admin/hooks', {
        preUp: 'echo preUp >> /tmp/mtu-hooks',
        postUp: 'echo postUp >> /tmp/mtu-hooks',
        preDown: 'echo preDown >> /tmp/mtu-hooks',
        postDown: 'echo postDown >> /tmp/mtu-hooks',
      });
      await post('/api/admin/interface/restart');
      const hooks = () => app.read('/tmp/mtu-hooks');
      const before = await hooks();
      expect(before).toContain('preUp\npostUp');
      const url = '/api/admin/interface';
      const settings = await json(url);
      const saveMtu = (mtu: number | null) => post(url, { ...settings, mtu });
      const link = (field: string) => app.read('/sys/class/net/wg0/' + field);
      await saveMtu(null);
      expect(await link('mtu')).toBe('1400');

      const witness = await create('MTU witness');
      await app.connectClient(await download(witness));
      await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(true);

      const otherUrl = await create('Other endpoint');
      const otherPeer = {
        ...(await json(otherUrl)),
        serverEndpoint: '192.0.2.1:51820',
      };
      await post(otherUrl, otherPeer);

      // Only the route used by the tunnel socket carries the smaller path MTU.
      const mark = '51820';
      await app.execServer([backend, 'set', 'wg0', 'fwmark', mark]);
      const addresses = JSON.parse(
        await app.execClient([
          'ip',
          '-4',
          '-j',
          'address',
          'show',
          'dev',
          'eth0',
        ])
      );
      const endpoint = addresses[0].addr_info[0].local;
      await app.execServer([
        'ip',
        'route',
        'add',
        endpoint + '/32',
        'dev',
        'eth0',
        'table',
        mark,
        'mtu',
        '1390',
      ]);
      await app.execServer([
        'ip',
        'rule',
        'add',
        'ipproto',
        'udp',
        'sport',
        String(settings.port),
        'dport',
        await app.execClient([backend, 'show', 'wg0', 'listen-port']),
        'fwmark',
        mark,
        'table',
        mark,
      ]);
      const index = await link('ifindex');
      const [traffic] = await Promise.all([
        app.execClient([
          'sh',
          '-c',
          'ping -I wg0 -c 25 -i 0.2 10.8.0.1 | tee /tmp/mtu-ping',
        ]),
        (async () => {
          await expect
            .poll(() =>
              app.execClient([
                'sh',
                '-c',
                'grep "bytes from" /tmp/mtu-ping 2>/dev/null || true',
              ])
            )
            .toContain('bytes from');
          await saveMtu(1340);
          expect(await link('mtu')).toBe('1340');
          await saveMtu(null);
          expect(await link('mtu')).toBe('1330');
        })(),
      ]);
      expect(traffic).toContain(', 0% packet loss');
      expect(await link('ifindex')).toBe(index);
      expect(await hooks()).toBe(before);
      expect(
        await app.execServer([
          'sed',
          '-n',
          '/^MTU/p',
          '/etc/wireguard/wg0.conf',
        ])
      ).toBe('');

      await app.execServer([
        'ip',
        'route',
        'del',
        endpoint + '/32',
        'table',
        mark,
      ]);
      await post(otherUrl, { ...otherPeer, name: 'Renamed peer' });
      expect(await link('mtu')).toBe('1330');
      await saveMtu(1200);
      expect(await link('mtu')).toBe('1200');
    });
  });
}
