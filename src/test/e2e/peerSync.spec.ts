import { expect, test } from './fixtures';
import { generation, restartScenario } from './restartScenario';

for (const backend of ['wg', 'awg'] as const) {
  test.describe(backend, () => {
    test.use({ backend });
    test('syncs peers without the server quick script while an existing client sends traffic', async ({
      api: { create, download, json, post },
      app,
    }) => {
      const witness = await create('Connected client');
      await app.connectClient(await download(witness));
      await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(true);
      const ifindex = () => app.read('/sys/class/net/wg0/ifindex');
      const original = await ifindex();

      const traffic = app.execClient([
        'ping',
        '-c',
        '25',
        '-i',
        '0.2',
        '-I',
        'wg0',
        '10.8.0.1',
      ]);
      const site = await create('Another client');
      const peer = await json(site);
      const subnet = '192.0.2.0/24';
      await post(site, { ...peer, serverAllowedIps: [subnet] });
      expect(
        await app.execServer(['ip', 'route', 'show', 'exact', subnet])
      ).toContain('dev wg0');
      expect(await app.show('fwmark')).toBe('off');
      expect(await app.show('allowed-ips')).toContain('10.8.0.3/32');
      await app.execServer([backend, 'set', 'wg0', 'fwmark', '0xca6d']);
      await create('Third client');
      expect(await app.show('fwmark')).toBe('0xca6d');
      expect(await app.show('allowed-ips')).toContain('10.8.0.4/32');
      expect(await ifindex()).toBe(original);
      expect(await traffic).toContain(', 0% packet loss');
      const saved = await app.read('/etc/wireguard/wg0.conf');
      for (const field of [
        'Address = 10.8.0.1/24',
        'PostUp =',
        'AllowedIPs = 10.8.0.4/32',
      ]) {
        expect(saved).toContain(field);
      }
    });
  });
}

for (const {
  serverEndpoint,
  serverAllowedIps,
  message,
  validSites,
  dnsFailure,
} of [
  {
    serverEndpoint: 'missing-port',
    serverAllowedIps: [],
    message: 'invalid endpoint',
    validSites: [],
    dnsFailure: false,
  },
  {
    serverEndpoint: 'missing-port',
    serverAllowedIps: ['192.0.2.0/24', 'invalid-prefix'],
    message: 'invalid allowed IP',
    validSites: ['192.0.2.0/24'],
    dnsFailure: false,
  },
  {
    serverEndpoint: 'unresolvable.invalid:51820',
    serverAllowedIps: [],
    message: 'resolve endpoint',
    validSites: [],
    dnsFailure: true,
  },
] as const) {
  test(`revokes a peer and updates the export after a peer error (${message})`, async ({
    request,
    api: { headers, create, download, json, post },
    app,
  }) => {
    const broken = await create('Needs correction');
    const saved = await json(broken);
    const witness = await create('Stays connected');
    const revoke = await create('Disable');
    await app.connectClient(await download(witness));
    await app.connectClient(await download(revoke), 2);
    for (const i of [1, 2]) {
      await expect.poll(() => app.pingFromClient('10.8.0.1', i)).toBe(true);
    }
    const ifindex = await app.read('/sys/class/net/wg0/ifindex');

    const syncReason = async () =>
      (await json('/api/admin/interface')).syncReason;
    let pending;
    if (dnsFailure) {
      // Only a live save resolves DNS. Withdrawal must retain its failure.
      const failed = await request.post(broken, {
        headers,
        data: { ...saved, serverEndpoint },
      });
      expect(failed.status()).toBe(500);
      pending = await syncReason();
      expect(pending).toContain(message);
    } else {
      // Simulate malformed legacy data that the current API rejects.
      await app.sqlite(
        `db.prepare('UPDATE clients_table SET server_endpoint = ?, server_allowed_ips = ? WHERE id = ?').run(...process.argv.slice(1));`,
        serverEndpoint,
        JSON.stringify(serverAllowedIps),
        String(saved.id)
      );
    }
    const result = await request.post(revoke + '/disable', { headers });
    expect(await result.json()).toMatchObject({ success: true });
    expect(result.ok()).toBe(true);
    expect((await json(revoke)).enabled).toBe(false);
    const connected = await json(witness);
    const expectedKeys = [saved.publicKey, connected.publicKey].sort();
    expect((await app.peers()).sort()).toEqual(expectedKeys);
    expect(await app.pingFromClient('10.8.0.1', 2)).toBe(false);
    expect(await app.pingFromClient('10.8.0.1')).toBe(true);
    expect(await app.read('/sys/class/net/wg0/ifindex')).toBe(ifindex);
    expect(await json(broken)).toMatchObject({
      serverEndpoint,
      serverAllowedIps,
    });
    const allowed = [saved.ipv4Address + '/32', ...validSites];
    const file = await app.read('/etc/wireguard/wg0.conf');
    expect(file.match(/^(PublicKey|Endpoint|AllowedIPs) = .*$/gm)).toEqual([
      'PublicKey = ' + saved.publicKey,
      'AllowedIPs = ' + allowed.join(', '),
      ...(dnsFailure ? ['Endpoint = ' + serverEndpoint] : []),
      'PublicKey = ' + connected.publicKey,
      'AllowedIPs = ' + connected.ipv4Address + '/32',
    ]);
    const peer = (await app.show('allowed-ips'))
      .split('\n')
      .find((line) => line.startsWith(saved.publicKey));
    const prefixes = peer?.split(/[\s,]+/).slice(1);
    expect(prefixes?.sort()).toEqual(allowed.sort());
    expect(await syncReason()).toEqual(
      pending ?? expect.stringContaining(message)
    );

    await post(broken, saved);
    expect(await syncReason()).toBeUndefined();
    expect((await app.peers()).sort()).toEqual(expectedKeys);
  });
}

for (const backend of ['wg', 'awg'] as const) {
  test.describe(`${backend} access`, () => {
    test.use({ backend, ipv6: true });
    test('confirms a rotated peer removal when PreDown blocks the export', async ({
      api,
      app,
      request,
    }) => {
      const scenario = await restartScenario(app, api, request);
      const block =
        'cd /etc/wireguard && mv wg0.conf saved.conf && mkdir wg0.conf';
      const original = await scenario.arm('preDown', block);
      const iface = '/api/admin/interface';
      const release = () =>
        app.shell(
          'cd /etc/wireguard && rmdir wg0.conf && mv saved.conf wg0.conf'
        );
      await app.shell(block);
      await expect(
        api.post(scenario.client + '/rotateKeyPair')
      ).rejects.toThrow();
      const rotated = (await api.json(scenario.client)).publicKey;
      expect(rotated).not.toBe(scenario.peer.publicKey);
      expect(await app.peers()).toEqual([rotated]);
      expect((await api.json(iface)).syncReason).toContain('wg0.conf');
      await release();
      await scenario.stageNetwork();
      await scenario.expectRejected({ ready: false });
      expect(await generation(app)).toEqual(original);
      expect(await app.peers()).toEqual([rotated]);
      await api.post(scenario.client + '/disable');
      expect((await api.json(scenario.client)).enabled).toBe(false);
      expect((await api.json(iface)).syncReason).toContain('wg0.conf');
      expect(await generation(app)).toEqual(original);
      expect(await app.peers()).toEqual([]);
      expect(await scenario.allocation()).toEqual({
        address: '10.8.0.42',
        publications: 0,
      });
      expect((await request.get('/api/health')).status()).toBe(503);
      await release();
      await api.post(iface + '/restart');
      await scenario.expectReplacement(original, 'disabled');
    });
  });
}

test.describe('partial rotation', () => {
  test.use({ ipv6: true });

  test('a disable after a partial rotation survives restart rejection and the next down hook', async ({
    api,
    app,
    request,
  }) => {
    const scenario = await restartScenario(app, api, request);
    const original = await scenario.stage(
      'postDown',
      'cp "$CONFIG_FILE" /tmp/serving.conf'
    );
    const witness = await api.create('Unresolvable endpoint');
    const other = await api.json(witness);
    const iface = '/api/admin/interface';
    const invalid = await request.post(witness, {
      headers: api.headers,
      data: { ...other, serverEndpoint: 'unavailable.invalid:51820' },
    });
    expect(invalid.status()).toBe(500);
    const rotation = await request.post(scenario.client + '/rotateKeyPair', {
      headers: api.headers,
    });
    expect(rotation.status()).toBe(500);
    const rotated = (await api.json(scenario.client)).publicKey;
    expect(rotated).not.toBe(scenario.peer.publicKey);
    expect((await app.peers()).sort()).toEqual(
      [rotated, other.publicKey].sort()
    );
    await expect(api.post(iface + '/restart')).rejects.toThrow();
    expect(await generation(app)).toEqual(original);
    expect(await scenario.savedAddress()).toBe('10.8.0.42');

    await api.post(scenario.client + '/disable');
    expect(
      await app.sqlite(
        `console.log(db.prepare("SELECT enabled FROM clients_table WHERE id=?").get(${scenario.peer.id}).enabled)`
      )
    ).toBe('0');
    expect(await generation(app)).toEqual(original);
    expect(await app.peers()).toEqual([other.publicKey]);
    expect((await api.json(iface)).syncReason).toContain('resolve endpoint');
    // Repair the row directly so a successful live save cannot rewrite the
    // shutdown snapshot between the partial update and PostDown.
    await app.sqlite(
      `db.prepare("UPDATE clients_table SET server_endpoint=NULL WHERE id=?").run(${other.id})`
    );
    await api.post(iface + '/restart');
    const captured = await app.read('/tmp/serving.conf');
    expect(captured.match(/^PublicKey = .+$/gm)).toEqual([
      'PublicKey = ' + other.publicKey,
    ]);
    expect(captured).toContain('AllowedIPs = ' + other.ipv4Address + '/32');
    expect(await app.read('/tmp/runs')).toBe('ran');
    expect((await generation(app)).linkGroup).not.toBe(original.linkGroup);
    expect(await app.peers()).toEqual([other.publicKey]);
    expect(await scenario.savedAddress()).toBe('10.91.0.2');
    expect(await app.show('allowed-ips')).toContain('10.91.0.3/32');
  });
});

test('disable, deletion and expiry revoke running peers despite a failing endpoint lookup', async ({
  request,
  api: { headers, create, download, json, post },
  app,
}) => {
  test.slow();
  const disable = await create('Disable');
  const remove = await create('Delete');
  const expire = await create('Expire');
  const broken = await create('Unresolvable endpoint');
  const iface = '/api/admin/interface';
  const filtering = await json(iface);
  await post(iface, { ...filtering, firewallEnabled: true });
  const peers = [disable, remove, expire, broken];
  for (const [index, url] of peers.entries()) {
    await app.connectClient(await download(url), index + 1);
    await expect
      .poll(() => app.pingFromClient('10.8.0.1', index + 1))
      .toBe(true);
  }
  const network = await json('/api/admin/interface');
  await post('/api/admin/interface/cidr', {
    ipv4Cidr: '10.90.0.0/24',
    ipv6Cidr: network.ipv6Cidr,
  });
  expect(await app.pingFromClient('10.8.0.1', 4)).toBe(true);
  const expiring = await json(expire);
  const saved = await request.post(expire, {
    headers,
    data: { ...expiring, expiresAt: new Date(Date.now() + 5000).toISOString() },
  });
  expect(saved.ok()).toBe(true);
  const enabled = await json(broken);
  const failed = await request.post(broken, {
    headers,
    data: { ...enabled, serverEndpoint: 'unresolvable.invalid:51820' },
  });
  expect(failed.status()).toBe(500);
  expect(await app.peers()).toHaveLength(4);
  expect(await app.pingFromClient('10.8.0.1', 1)).toBe(true);
  // A changed kernel assignment cannot inherit another saved peer's permission.
  await app.execServer([
    'wg',
    'set',
    'wg0',
    'peer',
    enabled.publicKey,
    'allowed-ips',
    '10.8.0.5/32,10.8.0.2/32',
  ]);
  const restricted = await json(remove);
  expect(
    (
      await request.post(remove, {
        headers,
        data: {
          ...restricted,
          firewallIps: ['192.0.2.1/32'],
        },
      })
    ).status()
  ).toBe(500);
  // Go repairs the misplaced AllowedIP even though the endpoint lookup fails.
  const assignments = (await app.show('allowed-ips')).split('\n');
  const original = (await json(disable)).publicKey;
  expect(assignments.find((line) => line.startsWith(original))).toContain(
    '10.8.0.2/32'
  );
  expect(
    assignments.find((line) => line.startsWith(enabled.publicKey))
  ).not.toContain('10.8.0.2/32');
  expect(await app.pingFromClient('10.8.0.1', 2)).toBe(false);
  expect(await app.pingFromClient('10.8.0.1', 4)).toBe(true);
  expect((await request.post(disable + '/disable', { headers })).ok()).toBe(
    true
  );
  expect(await app.pingFromClient('10.8.0.1', 1)).toBe(false);
  expect((await request.delete(remove, { headers })).ok()).toBe(true);
  expect((await json(iface)).syncReason).toContain('resolve endpoint');
  expect(await app.pingFromClient('10.8.0.1', 2)).toBe(false);
  // A peer update can revoke access before maintenance persists the expiry.
  await expect(async () => {
    expect((await json(expire)).enabled).toBe(false);
    expect(await app.peers()).toEqual([enabled.publicKey]);
  }).toPass({ timeout: 75_000, intervals: [1000] });
  expect(await app.pingFromClient('10.8.0.1', 3)).toBe(false);
  expect(await app.pingFromClient('10.8.0.1', 4)).toBe(true);
});

test('maintenance retries the latest peer settings while a route conflict is pending', async ({
  app,
  request,
  api: { headers, json, post, create, download },
}) => {
  test.slow();
  const witness = await create('Witness');
  await app.connectClient(await download(witness));
  await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(true);
  const handshakes = () => app.show('latest-handshakes');
  const witnessKey = (await json(witness)).publicKey;
  const handshake = async () =>
    (await handshakes())
      .split('\n')
      .find((line) => line.startsWith(witnessKey));
  const original = await handshake();
  const revoked = await create('Revoked site');
  const revokedRoute = '198.51.100.0/24';
  const route = (...args: string[]) => app.execServer(['ip', 'route', ...args]);
  await post(revoked, {
    ...(await json(revoked)),
    serverAllowedIps: [revokedRoute],
  });
  expect(await route('show', 'exact', revokedRoute)).toContain('dev wg0');
  const other = await create('Conflicting site');
  const conflict = '192.0.2.0/24';
  await route('add', conflict, 'dev', 'lo');
  expect(
    (
      await request.post(other, {
        headers,
        data: { ...(await json(other)), serverAllowedIps: [conflict] },
      })
    ).status()
  ).toBe(409);
  expect((await request.post(revoked + '/disable', { headers })).ok()).toBe(
    true
  );
  expect((await json('/api/admin/interface')).syncReason).toContain(conflict);
  const revokedKey = (await json(revoked)).publicKey;
  expect(await app.peers()).not.toContain(revokedKey);
  await route('del', conflict, 'dev', 'lo');
  await expect
    .poll(() => route('show', 'exact', conflict), {
      timeout: 75000,
      intervals: [1000],
    })
    .toContain('dev wg0');
  const otherKey = (await json(other)).publicKey;
  const owner = (await app.show('allowed-ips'))
    .split('\n')
    .find((line) => line.split(/\s+/)[0] === otherKey);
  expect(owner?.split(/[\s,]+/)).toContain(conflict);
  expect(await route('show', 'exact', revokedRoute)).toBe('');
  expect(await app.peers()).not.toContain(revokedKey);
  expect(await app.pingFromClient('10.8.0.1')).toBe(true);
  expect(await handshake()).toBe(original);
});
