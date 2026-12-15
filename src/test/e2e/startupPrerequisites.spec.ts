import { profileAddresses } from '../helpers/lifecycleModel';

import { expect, test } from './fixtures';
import { expectGateways, generation, restartScenario } from './restartScenario';

const iface = '/api/admin/interface';

test.use({ keepNamespace: true });

test.describe('public export', () => {
  test.use({ ipv6: true });

  test('retains the original link when PreDown blocks the export before PreUp', async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const target = '/etc/wireguard/wg0.conf';
    const original = await scenario.stage(
      'preDown',
      `mv ${target} /etc/wireguard/saved.conf && mkdir ${target}`
    );
    await api.post('/api/admin/hooks', {
      preUp: 'echo ran >> /tmp/pre-up',
      postUp: '',
      preDown: '',
      postDown: '',
    });
    for (let attempt = 0; attempt < 2; attempt++) {
      await scenario.expectRejected({ ready: false });
      expect(await scenario.expectPreviousNetwork()).toEqual(original);
      await app.execServer(['test', '-d', target]);
      await app.execServer(['test', '!', '-e', '/tmp/pre-up']);
    }
    await app.execServer(['rmdir', target]);
    await api.post(iface + '/restart');
    await scenario.expectReplacement(original);
    expect(await app.read('/tmp/pre-up')).toBe('ran');
    expect(await app.read(target)).toContain('10.91.0.2/32');
  });
});

test.describe('IPv6 disabled by default on new interfaces', () => {
  test.use({ ipv6: false, disableNewIPv6: true });

  test('preserves the manual address on a dual-stack cold start and retries IPv4-only', async ({
    app,
    api,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const original = await scenario.arm('postDown', 'true');
    await scenario.stageNetwork();
    // Automatic MTU expands the entire PreUp template to an empty command.
    await api.post(iface, { ...(await api.json(iface)), mtu: null });
    await api.post('/api/admin/hooks', {
      preUp: '{{mtu}}',
      postUp: 'echo ran >> /tmp/post-up',
      preDown: '',
      postDown: '',
    });
    await app.stopProcess('TERM');
    await app.startProcess(false);
    await expect(async () => {
      expect((await api.json(iface)).restartReason).toContain('disable_ipv6');
    }).toPass({ timeout: 15_000 });
    for (let attempt = 0; attempt < 2; attempt++) {
      await scenario.expectRejected({ ready: false });
      await app.execServer(['test', '!', '-e', '/sys/class/net/wg0']);
      await app.execServer(['test', '!', '-e', '/tmp/post-up']);
    }

    await app.stopProcess('TERM');
    await app.startProcess(true);
    await expect(async () => {
      expect((await request.get('/api/health')).status()).toBe(204);
    }).toPass({ timeout: 15_000 });
    const current = await generation(app);
    expect(current.namespace).toBe(original.namespace);
    expect(current.linkGroup).not.toBe(original.linkGroup);
    expect(await app.read('/tmp/runs')).toBe('ran');
    expect(await app.read('/tmp/post-up')).toBe('ran');
    await expectGateways(app, ['10.91.0.1/24']);
    expect(await scenario.allocation()).toEqual({
      address: '10.91.0.2',
      publications: 1,
    });
    expect(profileAddresses(await api.download(scenario.client))).toEqual([
      'Address = 10.91.0.2/32',
    ]);
    expect(await app.peers()).toEqual([scenario.peer.publicKey]);
    expect((await app.show('allowed-ips')).split(/\s+/)).toEqual([
      scenario.peer.publicKey,
      '10.91.0.2/32',
    ]);
    expect(await app.show('listen-port')).toBe('51901');
  });
});
