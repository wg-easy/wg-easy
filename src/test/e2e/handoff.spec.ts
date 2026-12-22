import { admin, expect, test } from './fixtures';
import { generation, restartScenario } from './restartScenario';

const iface = '/api/admin/interface';
const dir = '/etc/wireguard/.wg-easy';
const phases = '/etc/wireguard/handoff.log';
const marker = dir + '/failed-post-up';
const record = dir + '/wg0.json';
const journal = dir + '/go-hooks-wg0';
const tools = ['iptables', 'ip6tables'];

test.use({ ipv6: true, keepNamespace: true });

test('preserves both unmarked development filters until their owner removes each one', async ({
  app,
  api,
  request,
}) => {
  await api.post(iface, { ...(await api.json(iface)), firewallEnabled: true });
  const scenario = await restartScenario(app, api, request);
  await scenario.stageNetwork();
  await app.stopProcess('TERM');
  const tables = () => app.shell('iptables -S && ip6tables -S');
  for (const tool of tools) {
    await app.shell(`
      ${tool} -N WG_CLIENTS_wg0
      ${tool} -A INPUT -i wg0 -j WG_CLIENTS_wg0
      ${tool} -A FORWARD -i wg0 -j WG_CLIENTS_wg0
      ${tool} -A WG_CLIENTS_wg0 -j DROP
    `);
  }
  for (const tool of tools) {
    const before = await tables();
    if (tool === 'iptables') {
      await app.startProcess();
      await expect(async () => {
        expect((await request.get('/api/health')).status()).toBe(503);
      }).toPass({ timeout: 10000 });
    } else {
      const result = await request.post(iface + '/restart', {
        headers: api.headers,
      });
      expect(result.ok()).toBe(false);
    }
    const status = await api.json(iface);
    expect(status.restartReason).toContain(
      tool + ' filter chain WG_CLIENTS_wg0'
    );
    expect(status.restartReason).toContain('INPUT and FORWARD');
    expect(await tables()).toBe(before);
    expect(await scenario.savedAddress()).toBe('10.8.0.42');
    await app.shell('test ! -e /sys/class/net/wg0');
    // Only the test that installed these rules can vouch for their owner.
    await app.shell(`${tool}-restore --noflush <<'EOF'
*filter
-D INPUT -i wg0 -j WG_CLIENTS_wg0
-D FORWARD -i wg0 -j WG_CLIENTS_wg0
-F WG_CLIENTS_wg0
-X WG_CLIENTS_wg0
COMMIT
EOF`);
  }
  await api.post(iface + '/restart');
  expect(await scenario.savedAddress()).toBe('10.91.0.2');
  await scenario.expectProposedNetwork();
  expect((await request.get('/api/health')).status()).toBe(204);
  for (const tool of tools) {
    expect(await app.execServer([tool, '-S'])).toMatch(
      /-A WG_OWNER_[0-9a-f]{16} -j WG_CLIENTS_wg0/
    );
  }
});

test.describe('native TypeScript', () => {
  test.skip(
    !process.env.E2E_NATIVE_IMAGE,
    'Requires the native 0acec790 image'
  );
  test.use({ native: true });

  const hooks = {
    preUp: '',
    postUp: 'echo up >> ' + phases,
    preDown: '',
    postDown: 'echo down >> ' + phases + ' && test ! -f /etc/wireguard/fail',
  };

  test.beforeEach(async ({ app, api }) => {
    test.skip(
      (await app.shell('ip -details link show wg0')).includes('tun type tun'),
      'The native handoff checks a surviving kernel interface'
    );
    await api.post(iface, {
      ...(await api.json(iface)),
      firewallEnabled: true,
    });
    await api.post('/api/admin/hooks', hooks);
    await api.post(iface + '/restart');
  });

  test('upgrades a stopped native volume and restores its backup after clean teardown', async ({
    app,
    api,
    request,
  }) => {
    test.slow();
    const { client, peer, savedAddress } = await restartScenario(
      app,
      api,
      request
    );
    const profile = await api.download(client);
    expect(profile.includes('10.8.0.42/32')).toBe(true);
    const namespace = await app.shell('readlink /proc/self/ns/net');
    const checkActive = async (count: number) => {
      expect(await app.shell('readlink /proc/self/ns/net')).toBe(namespace);
      for (const tool of tools) {
        expect(await app.execServer([tool, '-S'])).toContain('WG_CLIENTS_wg0');
      }
      expect(await savedAddress()).toBe('10.8.0.42');
      expect(await app.peers()).toEqual([peer.publicKey]);
      expect(await app.show('allowed-ips')).toContain('10.8.0.42/32');
      expect((await api.download(client)) === profile).toBe(true);
      expect(await api.json('/api/admin/hooks')).toMatchObject(hooks);
      expect(await app.read(phases)).toBe('up\ndown\n'.repeat(count) + 'up');
    };
    const clean = async (count: number) => {
      await app.shell(
        `test ! -e /sys/class/net/wg0 && test ! -e ${record} && test ! -e ${journal} && test ! -s ${marker}`
      );
      for (const tool of tools) {
        expect(await app.execServer([tool, '-S'])).not.toContain(
          'WG_CLIENTS_wg0'
        );
      }
      expect(await app.read(phases)).toBe('up\ndown\n'.repeat(count).trim());
    };
    await checkActive(0);
    await app.stopNative('TERM');
    await clean(1);
    await app.shell('cp -a /etc/wireguard /tmp/native-backup');

    await app.startProcess();
    await expect(async () => {
      expect((await request.get('/api/health')).status()).toBe(204);
    }).toPass({ timeout: 10000 });
    await admin(request, app.url);
    await generation(app);
    await app.shell(`test ! -s ${marker}`);
    await checkActive(1);
    await app.stopProcess('TERM');
    await clean(2);

    // The test volume and its hook log must both return to the stopped snapshot.
    await app.shell(`
      mkdir /tmp/stopped-go
      mv /etc/wireguard/* /etc/wireguard/.[!.]* /tmp/stopped-go/
      cp -a /tmp/native-backup/. /etc/wireguard/
      test ! -e ${dir}/go-link-owner
    `);
    await clean(1);
    await app.startNative();
    await admin(request, app.url);
    await checkActive(1);
    await app.stopNative('TERM');
    await clean(2);
  });

  test('leaves interrupted native cleanup to the native manager and holds a failed hook for inspection', async ({
    app,
    api,
    request,
  }) => {
    test.slow();
    const { client, peer, savedAddress, stageNetwork } = await restartScenario(
      app,
      api,
      request
    );
    const profile = await api.download(client);
    const live = async () => ({
      record: await app.read(record),
      index: await app.read('/sys/class/net/wg0/ifindex'),
      grants: await app.show('allowed-ips'),
      filter: await app.shell('iptables -S && ip6tables -S'),
      phases: await app.read(phases),
    });
    const serving = await live();
    const blocked = async (reason: string) => {
      await app.startProcess();
      await expect(async () => {
        expect((await request.get('/api/health')).status()).toBe(503);
      }).toPass({ timeout: 10000 });
      await admin(request, app.url);
      expect((await api.json(iface)).restartReason).toContain(reason);
      expect(await savedAddress()).toBe('10.8.0.42');
      expect((await api.download(client)) === profile).toBe(true);
    };
    await app.stopNative('KILL');
    await blocked('unfinished Node tunnel teardown');
    expect(await live()).toEqual(serving);
    const retry = await request.post(iface + '/restart', {
      headers: api.headers,
    });
    expect(retry.ok()).toBe(false);
    expect((await api.json(iface)).restartReason).toContain(
      'unfinished Node tunnel teardown'
    );
    expect(await live()).toEqual(serving);
    expect(await savedAddress()).toBe('10.8.0.42');
    await app.stopProcess('TERM');
    await app.startNative();
    // The surviving kernel link can pass the native health check before PostUp.
    await expect.poll(() => app.read(phases)).toBe('up\ndown\nup');
    await admin(request, app.url);

    await stageNetwork();
    await app.shell('touch /etc/wireguard/fail');
    await app.stopNative('TERM');
    await app.shell(`test ! -e ${record}`);
    const hold = await app.read(marker);
    expect(JSON.parse(hold).failedDownHook).toBe('PostDown');
    await blocked('hook failure marker');
    expect(await app.read(marker)).toBe(hold);
    await app.shell('test ! -e /sys/class/net/wg0');
    await app.shell('rm /etc/wireguard/fail');
    await api.post(iface + '/restart');
    await generation(app);
    await app.shell(`test ! -e ${marker}`);
    expect((await request.get('/api/health')).status()).toBe(204);
    expect(await savedAddress()).toBe('10.91.0.2');
    expect(
      (await api.download(client)) ===
        profile.replace('10.8.0.42/32', '10.91.0.2/32')
    ).toBe(true);
    expect(await app.peers()).toEqual([peer.publicKey]);
    expect(await app.show('allowed-ips')).toContain('10.91.0.2/32');
    expect(await app.read(phases)).toBe('up\ndown\nup\ndown\nup');
    await app.stopProcess('TERM');
    await app.shell(`test ! -s ${marker}`);
  });
});
