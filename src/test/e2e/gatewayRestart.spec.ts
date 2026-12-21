import { expect, test } from './fixtures';
import { restartScenario } from './restartScenario';

const iface = '/api/admin/interface';
const extension = '/usr/lib/xtables/libxt_addrtype.so';

test.use({ keepNamespace: true, ipv6: true });

for (const blocker of [
  {
    name: 'automatic priority',
    table: 'auto',
    occupy: 'ip -6 rule add pref 32765 lookup 600',
    free: 'ip -6 rule del pref 32765 lookup 600',
  },
  {
    name: 'numeric default',
    table: '600',
    occupy: 'ip route add default dev lo table 600',
    free: 'ip route del default dev lo table 600',
  },
  {
    name: 'gateway match',
    table: 'auto',
    occupy: `mv ${extension} /tmp/addrtype.so`,
    free: `mv /tmp/addrtype.so ${extension}`,
  },
]) {
  for (const phase of ['preDown', 'postDown'] as const) {
    test(`stages a gateway through a blocked ${blocker.name} in ${phase}`, async ({
      app,
      api,
      request,
    }) => {
      const saved = await api.json(iface);
      await api.post(iface, {
        ...saved,
        firewallEnabled: true,
        routingTable: blocker.table,
      });
      const scenario = await restartScenario(app, api, request);
      const operator = 'FORWARD -i other0 -o other1 -j DROP';
      await app.shell(`iptables -A ${operator} && ip6tables -A ${operator}`);
      if (blocker.table === '600') {
        await app.shell(
          'ip -4 rule add pref 9000 to 192.0.2.42 lookup 600 && ip -6 rule add pref 9000 to 2001:db8::42 lookup 600'
        );
      }
      const original = await scenario.stage(phase, blocker.occupy);
      const sites = ['0.0.0.0/0', '::/0'];
      await scenario.editClient({
        ...(await api.json(scenario.client)),
        serverAllowedIps: sites,
        firewallIps: ['192.0.2.42', '2001:db8::42'],
      });

      async function expectPolicy(active: boolean) {
        for (const [family, tool, source, target] of [
          ['-4', 'iptables', active ? '10.91.0.2' : '10.8.0.42', '192.0.2.42'],
          ['-6', 'ip6tables', scenario.peer.ipv6Address, '2001:db8::42'],
        ]) {
          await app.shell(`${tool} -C ${operator}`);
          await app.shell(`${tool} -C FORWARD -i wg0 -j WG_CLIENTS_wg0`);
          const check = `${tool} -C WG_CLIENTS_wg0`;
          const comment = `client ${scenario.peer.id}: ${scenario.peer.name}`;
          await app.shell(
            `${check} -s ${source} -d ${target} -m comment --comment "${comment}" -j ACCEPT`
          );
          if (active) {
            const pool = family === '-4' ? '10.91.0.0/24' : saved.ipv6Cidr;
            await app.shell(
              `${check} -d ${pool} -o wg0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT`
            );
            expect(await app.shell(`${tool} -S FORWARD`)).not.toContain(
              'wg-easy rebuild wg0'
            );
          } else {
            expect(await app.shell(`${tool} -S WG_CLIENTS_wg0`)).not.toContain(
              '--ctdir REPLY'
            );
          }
          const routes = await app.shell(
            `ip ${family} route show table all exact default dev wg0`
          );
          if (active) {
            expect(routes).toContain('default');
            expect(
              await app.shell(`ip ${family} route get ${target}`)
            ).toContain('dev wg0');
            if (blocker.table === '600') {
              expect(routes).toContain('table 600');
            }
          } else {
            expect(routes).toBe('');
          }
        }
      }

      expect(await scenario.expectPreviousNetwork()).toEqual(original);
      await expectPolicy(false);
      const observe = async () => {
        await expectPolicy(false);
        return scenario.expectPreviousNetwork();
      };
      const previous = await scenario.expectRejectedTwice(
        phase,
        original,
        observe
      );

      await app.shell(blocker.free);
      await api.post(iface + '/restart');
      await scenario.expectReplacement(previous, sites);
      await expectPolicy(true);
    });
  }
}

test('retains the IPv6 gateway when PreDown introduces a competing rule at its priority', async ({
  app,
  api,
  request,
}) => {
  const scenario = await restartScenario(app, api, request);
  const peer = await api.json(scenario.client);
  await api.post(scenario.client, { ...peer, serverAllowedIps: ['::/0'] });
  const other = 'pref 32765 ipproto tcp lookup 600 protocol 242';
  const original = await scenario.arm('preDown', 'ip -6 rule add ' + other);
  const rules = () => app.shell('ip -6 rule show pref 32765');
  const gateway = await rules();
  expect(gateway).toMatch(/not from all fwmark .* lookup/);
  await scenario.editClient({ ...peer, serverAllowedIps: [] });
  await scenario.stageNetwork();
  await scenario.expectRejectedTwice('preDown', original, async () => {
    expect((await api.json(iface)).restartReason).toContain(
      'ambiguous routing rule'
    );
    const competing = (await rules()).split('\n');
    expect(competing).toHaveLength(2);
    expect(competing).toContain(gateway);
    expect(competing).toContainEqual(
      expect.stringMatching(/ipproto tcp lookup 600/)
    );
    return scenario.expectPreviousNetwork();
  });

  await app.shell('ip -6 rule del ' + other);
  expect(await rules()).toBe(gateway);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
  expect(await rules()).toBe('');
});

test('keeps the original gateway until fresh recovery can withdraw its firewall rules', async ({
  app,
  api,
  request,
}) => {
  const kernel = await app.shell('ip -details link show wg0');
  test.skip(
    kernel.includes('tun type tun'),
    'Requires a surviving kernel link'
  );
  const scenario = await restartScenario(app, api, request);
  const peer = await api.json(scenario.client);
  const rules = () => app.shell('ip -4 rule show');
  const routes = () =>
    app.shell('ip -4 route show table all exact default dev wg0');
  const baseline = await rules();
  await api.post(scenario.client, { ...peer, serverAllowedIps: ['0.0.0.0/0'] });
  const connmark = '/usr/lib/xtables/libxt_connmark.so';
  const original = await scenario.arm(
    'preDown',
    `mv ${connmark} /tmp/connmark.so`
  );
  const gateway = { routes: await routes(), rules: await rules() };
  expect(gateway.routes).toContain('default');
  expect(gateway.rules).toMatch(/not from all fwmark .* lookup/);
  expect(gateway.rules).toContain('suppress_prefixlength 0');
  await scenario.editClient({ ...peer, serverAllowedIps: [] });
  await scenario.stageNetwork();
  await scenario.expectRejected({ ready: false });
  expect(await scenario.expectPreviousNetwork()).toEqual(original);
  expect(await routes()).toBe(gateway.routes);
  expect(await rules()).toBe(gateway.rules);

  await app.stopProcess('KILL');
  await app.startProcess();
  await expect(async () => {
    expect((await api.json(iface)).restartReason).toMatch(/connmark/i);
  }).toPass({ timeout: 10000 });
  expect(await scenario.savedAddress()).toBe('10.8.0.42');
  expect((await request.get('/api/health')).status()).toBe(503);
  expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(
    String(original.index)
  );
  expect(Number(await app.read('/sys/class/net/wg0/netdev_group')) >>> 0).toBe(
    original.linkGroup
  );
  expect(Number(await app.read('/sys/class/net/wg0/flags')) & 1).toBe(0);
  expect(await app.peers()).toEqual([scenario.peer.publicKey]);
  expect(await app.read('/tmp/runs')).toBe('ran');
  // Linux drops the link-bound IPv4 route when recovery suspends wg0.
  // The policy rules remain until the manager can finish cleanup.
  expect(await routes()).toBe('');
  expect(await rules()).toBe(gateway.rules);

  await app.shell(`mv /tmp/connmark.so ${connmark}`);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
  expect(await routes()).toBe('');
  expect(await rules()).toBe(baseline);
});

test('rejects a gateway when PostUp removes a verified mark rule', async ({
  app,
  api,
  request,
}) => {
  await api.post(iface, {
    ...(await api.json(iface)),
    firewallEnabled: true,
    routingTable: 'auto',
  });
  const scenario = await restartScenario(app, api, request);
  const original = await scenario.stage('preDown', 'true');
  const sites = ['::/0'];
  await scenario.editClient({
    ...(await api.json(scenario.client)),
    serverAllowedIps: sites,
  });
  const operator = 'PREROUTING -i other0 -j RETURN';
  await app.shell(
    `ip6tables -t mangle -A ${operator} && touch /tmp/remove-rule`
  );
  await api.post('/api/admin/hooks', {
    preUp: '',
    preDown: '',
    postDown: '',
    postUp: `set -e
for tool in iptables ip6tables; do
  for direction in -i -o; do
    "$tool" -C FORWARD "$direction" wg0 -m comment --comment "wg-easy rebuild wg0" -j DROP
  done
  "$tool" -S | grep '^-A WG_OWNER_.* -j WG_CLIENTS_wg0$' >/dev/null
done
if test -f /tmp/remove-rule; then
  ip6tables -t mangle -S PREROUTING 1 | grep -- '--restore-mark' >/dev/null
  ip6tables -t mangle -D PREROUTING 1
fi
echo guarded >> /tmp/guards`,
  });
  for (let attempt = 1; attempt <= 2; attempt++) {
    await scenario.expectRejected({ ready: false });
    expect(await app.read('/tmp/guards')).toBe(
      'guarded\n'.repeat(attempt).trim()
    );
    await app.shell('test ! -e /sys/class/net/wg0');
    await app.shell(`ip6tables -t mangle -C ${operator}`);
    for (const tool of ['iptables', 'ip6tables']) {
      expect(await app.shell(`${tool} -S`)).not.toMatch(
        /WG_OWNER_|WG_CLIENTS_|wg-easy rebuild/
      );
      expect(await app.shell(`${tool} -t raw -S`)).not.toContain('wg-easy-');
    }
    expect(await app.shell('ip6tables -t mangle -S')).not.toContain('wg-easy-');
  }
  await app.execServer(['rm', '/tmp/remove-rule']);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original, sites);
  await app.shell(`ip6tables -t mangle -C ${operator}`);
  expect(await app.shell('ip6tables -t mangle -S PREROUTING 1')).toContain(
    '--restore-mark'
  );
  expect(await app.read('/tmp/guards')).toBe('guarded\nguarded\nguarded');
});
