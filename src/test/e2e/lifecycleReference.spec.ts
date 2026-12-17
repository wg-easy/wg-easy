import { encodeQRCodeTerm } from '../../server/utils/qr';

import { expect, test } from './fixtures';
import { restartScenario } from './restartScenario';

const iface = '/api/admin/interface';

test.use({ ipv6: true, keepNamespace: true });

for (const [backend, phase] of [
  ['wg', 'preDown'],
  ['awg', 'postDown'],
] as const) {
  test.describe(backend, () => {
    test.use({ backend });
    test(`gateway traffic after ${phase} takes the staged port`, async ({
      app,
      api,
      request,
    }) => {
      test.slow();
      await api.post(iface, {
        ...(await api.json(iface)),
        routingTable: '600',
        firewallEnabled: true,
      });
      const a = await restartScenario(app, api, request);
      const b = await api.create('Revoked peer');
      const peer = await api.json(b);
      await api.post(b, { ...peer, ipv4Address: '10.8.0.11' });
      await app.shell(
        '(ip link add wg-holder type wireguard || wireguard-go wg-holder) && ip link set wg-holder up'
      );
      expect(Number.isSafeInteger(peer.id)).toBe(true);
      const db =
        'new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db")';
      const occupy = 'wg set wg-holder listen-port 51901';
      const revoke = `node -e '${db}.exec("UPDATE clients_table SET enabled=0 WHERE id=${peer.id}")'`;
      const original = await a.arm(
        phase,
        phase === 'postDown' ? revoke + ' && ' + occupy : occupy
      );
      await app.execServer([
        'node',
        '-e',
        `${db}.exec(\`
          CREATE TABLE b_assignments (address TEXT);
          CREATE TRIGGER record_b AFTER UPDATE OF ipv4_address ON clients_table
          WHEN NEW.id = ${peer.id}
          BEGIN INSERT INTO b_assignments VALUES (NEW.ipv4_address); END;\`)`,
      ]);
      const checkProfile = async (expected: string) => {
        // Keep private profiles and QR codes out of assertion failures.
        const actual = await api.download(a.client);
        expect(actual === expected, 'gateway profile').toBe(true);
        const qr = await app.volumeCli(['clients:qr', String(a.peer.id)]);
        expect(
          qr.endsWith(encodeQRCodeTerm(actual).trim()),
          'standalone QR'
        ).toBe(true);
        return actual;
      };
      const profileA = await api.download(a.client);
      const profileB = await api.download(b);
      await app.connectClient(profileB);
      await app.connectClient(profileA, 2);
      const ping = (address: string, index: number) =>
        expect.poll(() => app.pingFromClient(address, index)).toBe(true);
      await ping('10.8.0.1', 1);
      await ping('10.8.0.1', 2);
      await a.stageNetwork();
      await api.post(a.client, {
        ...(await api.json(a.client)),
        serverAllowedIps: ['0.0.0.0/0'],
      });
      if (phase === 'preDown') {
        await api.post(b + '/disable');
      }

      const revoked = async (address: string, writes: number) => {
        const row = await app.execServer([
          'node',
          '-e',
          `const db = new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db", { readOnly: true });
          const row = db.prepare(\`SELECT ipv4_address, ipv6_address, enabled,
            (SELECT count(*) FROM b_assignments) AS writes
            FROM clients_table WHERE id=?\`).get(${peer.id});
          console.log(JSON.stringify(row));`,
        ]);
        expect(JSON.parse(row)).toEqual({
          ipv4_address: address,
          ipv6_address: peer.ipv6Address,
          enabled: 0,
          writes,
        });
        const profile = await api.download(b);
        expect(
          profile === profileB.replace('10.8.0.11/32', address + '/32'),
          'disabled profile'
        ).toBe(true);
        return profile;
      };
      let reconnect = phase === 'postDown';
      const serving = await a.expectRejectedTwice(phase, original, async () => {
        await revoked('10.8.0.11', 0);
        await checkProfile(profileA);
        expect((await api.json(iface)).restartReason).toContain('listen port');
        expect(await app.shell('wg show wg-holder listen-port')).toBe('51901');
        // A restored server has lost the old sessions. Both peers must
        // initiate a fresh handshake with their unchanged profiles.
        if (reconnect) {
          for (const index of [1, 2]) {
            await app.execClient([`${backend}-quick`, 'down', 'wg0'], index);
            await app.execClient([`${backend}-quick`, 'up', 'wg0'], index);
          }
          reconnect = false;
        }
        await ping('10.8.0.1', 2);
        await ping('fdcc:ad94:bacf:61a4::cafe:1', 2);
        expect(await app.pingFromClient('10.8.0.1', 1)).toBe(false);
        return a.expectPreviousNetwork();
      });

      await app.shell('wg set wg-holder listen-port 51902');
      await api.post(iface + '/restart');
      await a.expectReplacement(serving, ['0.0.0.0/0']);
      const disabled = await revoked('10.91.0.3', 1);
      expect(await app.shell('ip -4 route show table 600 default')).toContain(
        'default dev wg0'
      );
      const active = await checkProfile(
        profileA.replace('10.8.0.42/32', '10.91.0.2/32')
      );
      // The public endpoint remains independent. The test network has no port forwarder.
      const direct = (profile: string) =>
        profile.replace('vpn.example.test:51820', 'vpn.example.test:51901');
      for (const index of [1, 2]) {
        await app.execClient([`${backend}-quick`, 'down', 'wg0'], index);
      }
      await app.connectClient(direct(disabled));
      await app.connectClient(direct(active), 2);
      await ping('10.91.0.1', 2);
      expect(await app.pingFromClient('10.91.0.1', 1)).toBe(false);
      await ping('fdcc:ad94:bacf:61a4::cafe:1', 2);
      // Only peer A owns this host. The firewall permits routed replies
      // back to a VPN peer, so exercise forwarding from another client.
      const target = '198.51.100.77';
      await app.execClient(
        ['ip', 'address', 'add', target + '/32', 'dev', 'lo'],
        2
      );
      await app.shell(`ip -4 rule add pref 100 to ${target}/32 table 600`);
      expect(await app.shell(`ip -4 route get ${target}`)).toContain('dev wg0');
      const source = await api.create('Gateway probe');
      await app.connectClient(direct(await api.download(source)), 3);
      await ping(target, 3);
    });
  });
}
