import { expect, test } from './fixtures';

const iface = '/api/admin/interface';
const manualAddress = '10.8.0.42';
const newAddress = '10.91.0.2';

test.describe('IPv4-only startup', () => {
  test.use({ keepNamespace: true, ipv6: false });

  test('defers its only pool until PostUp provides a route to a remembered peer', async ({
    app,
    api: { create, json, post },
  }) => {
    const saved = await json(iface);
    const client = await create('Roaming peer');
    const peer = await json(client);
    await post(client, { ...peer, ipv4Address: manualAddress });
    await post(iface, { ...saved, mtu: 1400 });
    const endpoint = '10.91.0.99';
    await post('/api/admin/hooks', {
      preUp: '',
      postUp: `pool=$(ip -4 -o address show dev %i to 10.91.0.0/24) && test -z "$pool" && ip route replace ${endpoint}/32 dev eth0`,
      preDown: '',
      postDown: '',
    });
    await post(iface + '/cidr', {
      ipv4Cidr: '10.91.0.0/24',
      ipv6Cidr: saved.ipv6Cidr,
    });
    await app.execServer([
      'wg',
      'set',
      'wg0',
      'peer',
      peer.publicKey,
      'endpoint',
      endpoint + ':51820',
    ]);
    await app.stopProcess('TERM');
    await app.startProcess();
    await expect(async () => {
      expect((await json(iface)).restartRequired).toBe(false);
    }).toPass({ timeout: 10_000 });
    expect((await json(client)).ipv4Address).toBe(newAddress);
    expect(await app.show('allowed-ips')).toContain(newAddress + '/32');
    expect(await app.shell('ip route get ' + endpoint)).toContain('dev eth0');
    expect(await app.shell('ip route get 10.91.0.42')).toContain('dev wg0');
  });
});

for (const [prerequisite, binary] of [
  ['IPv6 filter restore tool', 'ip6tables-restore'],
  ['IPv6 raw PREROUTING table for PostUp', 'ip6tables'],
  ['AmneziaWG userspace driver', 'amneziawg-go'],
] as const) {
  test.describe(prerequisite, () => {
    const filtering = binary !== 'amneziawg-go';
    const postUpGuard = binary === 'ip6tables';
    test.use({
      keepNamespace: true,
      ipv6: true,
      backend: filtering ? 'wg' : 'awg',
    });

    test('preserves a manual address across failed cold startup and applies the staged subnet after repair', async ({
      app,
      request,
      api: { create, json, post },
    }) => {
      if (!filtering) {
        const link = await app.execServer([
          'ip',
          '-details',
          'link',
          'show',
          'wg0',
        ]);
        test.skip(
          !link.includes('tun type tun'),
          'Requires the userspace AmneziaWG driver'
        );
      }
      const settings = await json(iface);
      await post(iface, { ...settings, firewallEnabled: filtering });
      const client = await create('Manually addressed peer');
      const peer = await json(client);
      await post(client, { ...peer, ipv4Address: manualAddress });
      const savedAddress = () =>
        app.execServer([
          'node',
          '-e',
          `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db', { readOnly: true });
         console.log(db.prepare('SELECT ipv4_address FROM clients_table WHERE id = ?').get(Number(process.argv[1])).ipv4_address);`,
          String(peer.id),
        ]);
      const guarded =
        'ip6tables -C FORWARD -i %i -m comment --comment "wg-easy rebuild %i" -j DROP';
      await post('/api/admin/hooks', {
        preUp: [
          'touch /tmp/cold-pre-up-entered',
          'ip link show dev %i >/dev/null',
          ...(filtering ? [guarded] : []),
          'touch /tmp/cold-pre-up',
        ].join(' && '),
        postUp: postUpGuard ? 'true' : '',
        preDown: '',
        postDown: '',
      });
      await post(iface + '/cidr', {
        ipv4Cidr: '10.91.0.0/24',
        ipv6Cidr: settings.ipv6Cidr,
      });
      await app.stopProcess('TERM');
      expect(await savedAddress()).toBe(manualAddress);
      await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);

      const path = await app.shell(`command -v ${binary}`);
      const backup = '/tmp/' + binary;
      await app.execServer(['mv', path, backup]);
      if (postUpGuard) {
        // Keep filter reads working and make only the raw table unavailable.
        await app.shell(`cat > "${path}" <<'EOF'
#!/bin/sh
case " $* " in *" -t raw "*) echo 'raw table unavailable' >&2; exit 1 ;; esac
exec /tmp/ip6tables "$@"
EOF
chmod +x "${path}"`);
      }
      await app.startProcess();
      await expect(async () => {
        expect(await json(iface)).toMatchObject({
          restartRequired: true,
          restartReason: expect.stringMatching(
            postUpGuard ? /raw/ : new RegExp(binary, 'i')
          ),
        });
      }).toPass({ timeout: 15_000 });
      expect((await request.get('/api/health')).status()).toBe(503);
      async function expectBlocked() {
        await app.execServer(['test', '!', '-e', '/tmp/cold-pre-up-entered']);
        expect(await savedAddress()).toBe(manualAddress);
      }
      await expectBlocked();
      await expect(post(iface + '/restart')).rejects.toThrow();
      await expectBlocked();

      await app.execServer(['mv', '-f', backup, path]);
      await post(iface + '/restart');
      expect((await json(iface)).restartRequired).toBe(false);
      expect(await savedAddress()).toBe(newAddress);
      await app.execServer(['test', '-f', '/tmp/cold-pre-up']);
      expect(await app.show('allowed-ips')).toContain(newAddress + '/32');
      expect(await app.peers()).toEqual([peer.publicKey]);
    });
  });
}
