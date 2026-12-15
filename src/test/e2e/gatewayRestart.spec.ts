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
      await api.post(scenario.client, {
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
  await api.post(scenario.client, { ...peer, serverAllowedIps: ['0.0.0.0/0'] });
  const connmark = '/usr/lib/xtables/libxt_connmark.so';
  const original = await scenario.arm(
    'preDown',
    `mv ${connmark} /tmp/connmark.so`
  );
  await api.post(scenario.client, { ...peer, serverAllowedIps: [] });
  await scenario.stageNetwork();
  await scenario.expectRejected({ ready: false });
  expect(await scenario.expectPreviousNetwork()).toEqual(original);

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

  await app.shell(`mv /tmp/connmark.so ${connmark}`);
  await api.post(iface + '/restart');
  await scenario.expectReplacement(original);
});
