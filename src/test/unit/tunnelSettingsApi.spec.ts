import { readFileSync } from 'node:fs';

import { expect, onTestFinished, test, vi } from 'vitest';

import { requestEvent } from '../helpers/request';
import { vpnFixture } from '../helpers/vpn';

import updateInterface from '#server/api/admin/interface/index.post';
import updateDefaults from '#server/api/admin/userconfig.post';
import updateClient from '#server/api/client/[clientId]/index.post';
import { create } from '#server/features/vpn/clients';
import { interfaceStatus, start } from '#server/features/vpn/lifecycle';
import { download } from '#server/features/vpn/provisioning';
import {
  clientsWithSiteRoutes,
  peerAccessSettings,
  readSettings,
} from '#server/features/vpn/tunnelSettings';
import { WG_ENV } from '#server/utils/config';
import { clientUpdateSchemas } from '#shared/contracts/client';
import { dualStackInterfaceUpdateSchemas } from '#shared/contracts/interface';
import { userConfigUpdateSchemas } from '#shared/contracts/userConfig';
import { zeroWireGuardKey } from '#shared/utils/wireguard';

const { getCurrentUser } = vi.hoisted(() => ({ getCurrentUser: vi.fn() }));
vi.mock('node:fs', { spy: true });
vi.mock('#server/features/identity/session', () => ({ getCurrentUser }));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));

function post(path: string, body: unknown) {
  const event = requestEvent(`http://localhost/api/${path}`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(body),
  });
  event.context.params = { clientId: '1' };
  return event;
}

async function settingsFixture(kind: typeof WG_ENV.WG_KIND) {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  WG_ENV.WG_KIND = kind;
  WG_ENV.DISABLE_IPV6 = false;
  const { store } = await vpnFixture();
  await store.userConfigs.update({ host: 'vpn.example' });
  await start();
  return store;
}

test('restores commented AmneziaWG signatures and preserves them through form edits and client exports', async () => {
  const admin = { id: 1, role: 1 };
  getCurrentUser.mockResolvedValue(admin);
  WG_ENV.WG_KIND = 'amneziawg';
  const { store, manager } = await vpnFixture();
  const i1 = '  <c>  # <dz 2> # legacy counter';
  const i2 = '<r 3># <r 400>';
  const i3 = '<t> # <unknown>';
  await store.interfaces.update({ i1, i2, i3 });
  await store.clients.update(1, { i4: i1 });
  await store.userConfigs.update({ host: 'vpn.example', defaultI5: i3 });

  await start();
  const expected = {
    I1: '<c>',
    I2: '<r 3>',
    I3: '<t>',
    packetFormats: {
      I1: ['kernel', 'legacy15', 'legacy20'],
      I2: ['kernel', 'modern', 'legacy15', 'legacy20'],
      I3: ['kernel', 'modern', 'legacy15', 'legacy20'],
    },
  };
  expect(manager.startTunnel.mock.lastCall?.[0].device.amnezia).toMatchObject(
    expected
  );
  const network = await store.interfaces.get();
  await updateInterface(post('admin/interface', { ...network, mtu: 1400 }));
  expect(await store.interfaces.get()).toMatchObject({ i1, i2, i3, mtu: 1400 });
  expect(manager.check.mock.lastCall?.[1].device?.amnezia).toMatchObject(
    expected
  );
  expect(manager.applyTunnel.mock.lastCall?.[0].device.amnezia).toMatchObject(
    expected
  );

  const client = await store.clients.getPublic(1);
  await updateClient(post('client/1', { ...client, name: 'Renamed' }));
  const defaults = await store.userConfigs.get();
  await updateDefaults(post('admin/userconfig', { ...defaults, port: 52000 }));
  expect((await download(admin, 1)).contents.split('\n')).toContain(
    `I4 = ${i1}`
  );
  const id = await create(admin, { name: 'New client', expiresAt: null });
  expect((await download(admin, id)).contents.split('\n')).toContain(
    `I5 = ${i3}`
  );
});

test('restores tagless saved AmneziaWG signatures as empty slots and preserves them through unrelated edits', async () => {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  WG_ENV.WG_KIND = 'amneziawg';
  const { store, manager } = await vpnFixture();
  const saved = { i1: '0', i2: ' off # <t>', i3: '<t>', i4: 'disabled' };
  await store.interfaces.update(saved);

  await start();
  const expected = {
    I1: null,
    I2: null,
    I3: '<t>',
    I4: null,
    packetFormats: { I3: ['kernel', 'modern', 'legacy15', 'legacy20'] },
  };
  expect(manager.startTunnel.mock.lastCall?.[0].device.amnezia).toMatchObject(
    expected
  );
  const form = await store.interfaces.get();
  await updateInterface(post('admin/interface', { ...form, mtu: 1400 }));
  expect(manager.applyTunnel.mock.lastCall?.[0].device.amnezia).toMatchObject(
    expected
  );
  expect(await store.interfaces.get()).toMatchObject({ ...saved, mtu: 1400 });
  for (const i1 of ['off', 'off <unknown>', 'off\n<t>']) {
    await expect(
      updateInterface(post('admin/interface', { ...form, i1 }))
    ).rejects.toMatchObject({ status: 400 });
  }
});

test('preserves a saved all-zero AmneziaWG header key until the administrator replaces it', async () => {
  const admin = { id: 1, role: 1 };
  getCurrentUser.mockResolvedValue(admin);
  WG_ENV.WG_KIND = 'amneziawg';
  const { store, manager } = await vpnFixture();
  await store.userConfigs.update({ host: 'vpn.example' });
  await store.interfaces.update({
    headerProtectionKey: zeroWireGuardKey,
    s1: 12,
    s2: 12,
    s3: 12,
    s4: 12,
  });
  await start();
  expect(
    manager.startTunnel.mock.lastCall?.[0].device.amnezia?.HeaderProtectionKey
  ).toBe(zeroWireGuardKey);
  expect((await download(admin, 1)).contents.split('\n')).toContain(
    `HeaderProtectionKey = ${zeroWireGuardKey}`
  );

  const form = await store.interfaces.get();
  await expect(
    updateInterface(post('admin/interface', { ...form, s4: 11 }))
  ).rejects.toMatchObject({ status: 400 });
  await updateInterface(post('admin/interface', { ...form, mtu: 1400 }));
  expect(
    manager.applyTunnel.mock.lastCall?.[0].device.amnezia?.HeaderProtectionKey
  ).toBe(zeroWireGuardKey);
  await updateInterface(
    post('admin/interface', { ...form, headerProtectionKey: null })
  );
  await expect(
    updateInterface(post('admin/interface', form))
  ).rejects.toMatchObject({
    status: 400,
    message: 'validation.interface.headerProtectionZeroKey',
  });
  expect((await store.interfaces.get()).headerProtectionKey).toBeNull();
});

test('repairs invalid active packet content without changing an adjacent commented signature', async () => {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  WG_ENV.WG_KIND = 'amneziawg';
  const { store, manager } = await vpnFixture();
  const i1 = '<t> # <unknown>';
  await store.interfaces.update({ i1, i2: '<unknown> # <t>' });
  vi.spyOn(console, 'error').mockImplementation(() => {});
  await start();
  expect(manager.startTunnel).not.toHaveBeenCalled();
  const network = await store.interfaces.get();
  expect(interfaceStatus(network).restartReason).toContain('I2');
  await expect(
    updateInterface(
      post('admin/interface', { ...network, i2: '<r 1> # note\n<t>' })
    )
  ).rejects.toMatchObject({ status: 400 });
  await updateInterface(post('admin/interface', { ...network, i2: '<r 1>' }));
  expect(manager.startTunnel.mock.lastCall?.[0].device.amnezia).toMatchObject({
    I1: '<t>',
    I2: '<r 1>',
  });
  expect((await store.interfaces.get()).i1).toBe(i1);
});

test('a stale client form cannot undo a newer repair and the owner check runs first', async () => {
  const store = await settingsFixture('wireguard');
  await store.clients.update(1, { jMin: 20, jMax: null });
  const form = { ...(await store.clients.getPublic(1)), name: 'Stale edit' };
  await updateClient(post('client/1', { ...form, name: 'Repaired', jMax: 30 }));
  getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
  await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
    status: 403,
  });
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
    status: 400,
    message: 'validation.junkSizeBounds',
  });
  expect(await store.clients.getPublic(1)).toMatchObject({
    name: 'Repaired',
    jMax: 30,
  });
});

test.each([true, false])(
  'restores saved wg site route syntax with IPv6 disabled=%s',
  async (disableIpv6) => {
    const previous = WG_ENV.DISABLE_IPV6;
    WG_ENV.DISABLE_IPV6 = disableIpv6;
    onTestFinished(() => {
      WG_ENV.DISABLE_IPV6 = previous;
    });
    const { store, manager } = await vpnFixture();
    const ipv4 = ['192.0.2.0/24', '198.51.100.0/24'];
    const ipv6 = '2001:db8::/64';
    const rows = ['192.0.2.0 / 24', '+198.51.100.0/024, + 2001:db 8::/0 64'];
    const expected = disableIpv6 ? ipv4 : [...ipv4, ipv6];
    const signed = [
      ...rows,
      '+203.0.113.1/24, -203.0.113.0/024, -10.8.0.2',
      '-198.51.100.27/25, -203.0.113.99/24, +203.0.113.0/24, -203.0.113.42/24',
    ];
    await store.clients.update(1, { serverAllowedIps: signed });
    await store.interfaces.update({ firewallEnabled: true });
    await start();
    expect(
      manager.startTunnel.mock.lastCall?.[0].clients[0]?.serverAllowedIps
    ).toEqual(expected);
    expect(manager.check).toHaveBeenLastCalledWith('wg0', {
      replyFamilies: disableIpv6 ? ['IPv4'] : ['IPv4', 'IPv6'],
    });

    const accessBeforeEdit = peerAccessSettings(await readSettings(store), {
      kind: 'wireguard',
      enableIpv6: !disableIpv6,
      uiPort: '51821',
    });
    expect(accessBeforeEdit.settings.clients[0]).toMatchObject({
      serverAllowedIps: expected,
      withdrawnHosts: ['10.8.0.2/32'],
    });
    manager.check.mockClear();
    const form = (await store.clients.getPublic(1))!;
    getCurrentUser.mockResolvedValue({ id: 1, role: 2 });
    await updateClient(post('client/1', { ...form, name: 'Renamed' }));
    expect(manager.check).not.toHaveBeenCalled();
    expect(
      manager.applyTunnel.mock.lastCall?.[0].clients[0]?.serverAllowedIps
    ).toEqual(expected);
    expect((await store.clients.get(1))?.serverAllowedIps).toEqual(signed);
    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    for (const edit of [
      '192.0.2.0 /24',
      '198.51.100.0/024',
      '+203.0.113.0/24',
      '-198.51.100.0/24',
      `${ipv6}, ${ipv4[0]}`,
    ]) {
      await expect(
        updateClient(post('client/1', { ...form, serverAllowedIps: [edit] }))
      ).rejects.toMatchObject({ status: 400 });
    }

    const invalid = [
      `${ipv4[0]},\n${ipv6}`,
      '203.0.113.0 / 24, malformed',
      '192.0.2.0 / 033',
      '2001:db8:: / 0129',
      '192.0.2.0 / 0x18',
      '++192.0.2.0/24',
      '192.0.2.0\u00a0/24',
    ];
    await store.clients.update(1, { serverAllowedIps: [...rows, ...invalid] });
    const access = peerAccessSettings(await readSettings(store), {
      kind: 'wireguard',
      enableIpv6: !disableIpv6,
      uiPort: '51821',
    });
    expect(access.settings.clients[0]?.serverAllowedIps).toEqual(expected);
    expect(access.exportFields[1]?.invalidSites).toEqual(invalid);

    const subtraction = [...rows, '-198.51.100.0/24', 'bad'];
    await store.clients.update(1, { serverAllowedIps: subtraction });
    const withheld = peerAccessSettings(await readSettings(store), {
      kind: 'wireguard',
      enableIpv6: !disableIpv6,
      uiPort: '51821',
    });
    expect(withheld.settings.clients[0]?.serverAllowedIps).toEqual([]);
    expect(withheld.exportFields[1]?.invalidSites).toEqual([
      subtraction.join(', '),
    ]);
  }
);

test('a later signed route cannot restore a displaced owner or a withdrawn assigned host', () => {
  const clients = [
    {
      expiresAt: null,
      ipv4Address: '10.8.0.2',
      ipv6Address: 'fd08::2',
      serverAllowedIps: ['192.0.2.0/24', '198.51.100.0/24', '10.8.0.3'],
    },
    {
      expiresAt: '2026-01-01',
      ipv4Address: '10.8.0.3',
      ipv6Address: 'fd08::3',
      serverAllowedIps: [
        '+192.0.2.1/24, -192.0.2.0/24',
        '-198.51.100.0/24',
        '-10.8.0.3/32',
        '-fd08:0::3, +fd08::3/128',
      ],
    },
  ];
  const [first, second] = clientsWithSiteRoutes(clients, true);
  expect(first?.serverAllowedIps).toEqual(['198.51.100.0/24']);
  expect(second).toMatchObject({
    serverAllowedIps: ['fd08::3/128'],
    withdrawnHosts: ['10.8.0.3/32'],
  });
  expect(
    clientsWithSiteRoutes(clients, true, true)[0]?.serverAllowedIps
  ).toEqual(clients[0]?.serverAllowedIps);
});

test.each([
  ['wireguard', 'vpn_peer:51820 # office', false],
  ['amneziawg', 'vpn_peer:51820 # office', false],
  ['wireguard', 'vpn_peer:0 # passive peer', true],
  ['amneziawg', '[2001:db8::1]: 000 # passive peer', true],
] as const)(
  '%s preserves the effective endpoint %s and routes from a commented 15.5 peer',
  async (kind, endpoint, passive) => {
    WG_ENV.WG_KIND = kind;
    WG_ENV.DISABLE_IPV6 = false;
    const { store, manager } = await vpnFixture();
    const active = ['192.0.2.0/24', '198.51.100.0/24'];
    const routes = [active.join(', ') + ' # office', '::/0'];
    await store.clients.update(1, {
      serverAllowedIps: routes,
      serverEndpoint: endpoint,
    });
    await store.interfaces.update({ firewallEnabled: true });
    await start();
    const peer = {
      serverAllowedIps: active,
      serverEndpoint: passive ? null : endpoint,
      ...(passive && { exportEndpoint: endpoint }),
    };
    expect(manager.startTunnel.mock.lastCall?.[0].clients[0]).toMatchObject(
      peer
    );
    expect(manager.check).toHaveBeenLastCalledWith('wg0', {
      replyFamilies: ['IPv4'],
    });
    const access = peerAccessSettings(await readSettings(store), {
      kind,
      enableIpv6: true,
      uiPort: '51821',
    });
    expect(access.settings.clients[0]).toMatchObject(peer);
    expect(access.exportFields).toEqual({});

    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    const form = (await store.clients.getPublic(1))!;
    await updateClient(post('client/1', { ...form, name: 'Renamed' }));
    expect(manager.applyTunnel.mock.lastCall?.[0].clients[0]).toMatchObject(
      peer
    );
    expect(await store.clients.get(1)).toMatchObject({
      serverAllowedIps: routes,
      serverEndpoint: endpoint,
    });
    for (const edit of [
      { serverAllowedIps: ['203.0.113.0/24 # new'] },
      { serverEndpoint: 'vpn.example:51820 # new' },
      { serverEndpoint: 'vpn.example:0' },
    ]) {
      await expect(
        updateClient(post('client/1', { ...form, ...edit }))
      ).rejects.toMatchObject({ status: 400 });
    }

    const malformed = active[0] + ', # office';
    await store.clients.update(1, { serverAllowedIps: [malformed, '::/0'] });
    const rejected = peerAccessSettings(await readSettings(store), {
      kind,
      enableIpv6: true,
      uiPort: '51821',
    });
    expect(rejected.settings.clients[0]?.serverAllowedIps).toEqual([]);
    expect(rejected.exportFields[1]?.invalidSites).toEqual([malformed]);
  }
);

test.each([true, false])(
  'handles saved scoped site routes with IPv6 disabled=%s',
  async (disableIpv6) => {
    const previous = WG_ENV.DISABLE_IPV6;
    WG_ENV.DISABLE_IPV6 = disableIpv6;
    onTestFinished(() => {
      WG_ENV.DISABLE_IPV6 = previous;
    });
    WG_ENV.WG_KIND = 'wireguard';
    const { store, manager } = await vpnFixture();
    const ipv4 = '192.0.2.0/24';
    const ipv6 = '2001:db8::/64';
    const legacy = [ipv4, ipv6, 'fe80::1%eth0', 'fe80::2%eth0/64'];
    await store.clients.update(1, { serverAllowedIps: legacy });
    vi.spyOn(console, 'error').mockImplementation(() => {});
    await start();
    const form = (await store.clients.getPublic(1))!;
    if (disableIpv6) {
      expect(
        manager.startTunnel.mock.lastCall?.[0].clients[0]?.serverAllowedIps
      ).toEqual([ipv4]);
      getCurrentUser.mockResolvedValue({ id: 1, role: 2 });
      await updateClient(post('client/1', { ...form, name: 'Renamed' }));
      expect(
        manager.applyTunnel.mock.lastCall?.[0].clients[0]?.serverAllowedIps
      ).toEqual([ipv4]);
      expect((await store.clients.get(1))?.serverAllowedIps).toEqual(legacy);
    } else {
      expect(manager.startTunnel).not.toHaveBeenCalled();
      expect(
        interfaceStatus(await store.interfaces.get()).restartReason
      ).toContain('invalid allowed IP');
    }

    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    for (const invalid of ['fe80::3%eth0', '192.0.2.1:443']) {
      await expect(
        updateClient(post('client/1', { ...form, serverAllowedIps: [invalid] }))
      ).rejects.toMatchObject({ status: 400 });
    }
    const invalidIpv4 = ['192.0.2.1:443'];
    await store.clients.update(1, { serverAllowedIps: invalidIpv4 });
    await expect(
      updateClient(post('client/1', { ...form, serverAllowedIps: invalidIpv4 }))
    ).rejects.toMatchObject({ status: 400 });
    await updateClient(
      post('client/1', { ...form, serverAllowedIps: [ipv4, ipv6] })
    );
    expect(
      manager.startTunnel.mock.lastCall?.[0].clients[0]?.serverAllowedIps
    ).toEqual(disableIpv6 ? [ipv4] : [ipv4, ipv6]);
    await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
      status: 400,
    });
  }
);

test.each([true, false])(
  'restores saved xtables destination arguments with IPv6 disabled=%s',
  async (disableIpv6) => {
    const previous = WG_ENV.DISABLE_IPV6;
    WG_ENV.DISABLE_IPV6 = disableIpv6;
    onTestFinished(() => {
      WG_ENV.DISABLE_IPV6 = previous;
    });
    const { store, manager } = await vpnFixture();
    const hosts = vi
      .mocked(readFileSync)
      .mockReturnValue(
        '192.0.2.15 files.internal\n192.0.2.25 files.internal\n::1 files.internal\n'
      );
    onTestFinished(() => {
      hosts.mockReset();
    });
    const ipv4 = [
      '192.0.2.0/24',
      '198.51.100.1',
      '203.0.113.1',
      '192.0.2.10:443/tcp',
      '0.0.0.0/1',
      '198.51.100.0/24:53/udp',
      '192.0.2.0/24',
      '192.0.2.15:443/tcp',
      '192.0.2.25:443/tcp',
      '192.0.2.15/24',
      '192.0.2.25/24',
    ];
    const ipv6 = [
      '2001:db8::/64',
      '2001:db8:1::1',
      '2001:db8:2::1',
      '[2001:db8:3::/64]:53',
    ];
    const rows = [
      `${ipv4[0]} `,
      `  ${ipv4.slice(1, 3).join(',')}  `,
      ipv4[3]!,
      '0.0.0.0/01',
      '198.51.100.0/030:053/udp',
      '192.0.2.0/255.255.255.0',
      'files.internal:443/tcp',
      'files.internal/255.255.255.0',
      `${ipv6.slice(0, 2).join(',')} `,
      '[2001:db8:2::1]',
      '[2001:db8:3::/0100]:53',
    ];
    const expected = disableIpv6 ? ipv4 : [...ipv4, ...ipv6];
    await store.interfaces.update({ firewallEnabled: true });
    await store.userConfigs.update({
      host: 'vpn.example',
      defaultAllowedIps: rows,
    });
    await store.clients.update(1, { allowedIps: null });
    await start();
    expect(manager.startTunnel.mock.lastCall?.[0]).toMatchObject({
      firewall: { enabled: true, defaultAllowedIps: expected },
      clients: [{ allowedIps: null }],
    });

    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    const defaults = await store.userConfigs.get();
    await updateDefaults(
      post('admin/userconfig', { ...defaults, port: 51900 })
    );
    await expect(
      updateDefaults(
        post('admin/userconfig', {
          ...defaults,
          defaultAllowedIps: ['192.0.2.1 '],
        })
      )
    ).rejects.toMatchObject({ status: 400 });
    await store.clients.update(1, { allowedIps: rows });
    getCurrentUser.mockResolvedValue({ id: 1, role: 2 });
    const form = (await store.clients.getPublic(1))!;
    await updateClient(post('client/1', { ...form, name: 'Renamed' }));
    expect(
      manager.applyTunnel.mock.lastCall?.[0].clients[0]?.allowedIps
    ).toEqual(expected);
    expect((await store.clients.get(1))?.allowedIps).toEqual(rows);
    expect((await store.userConfigs.get()).defaultAllowedIps).toEqual(rows);

    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    await expect(
      updateClient(post('client/1', { ...form, allowedIps: ['192.0.2.1 '] }))
    ).rejects.toMatchObject({ status: 400 });
    const saved = await readSettings(store);
    const client = saved.clients[0]!;
    const options = {
      kind: 'wireguard',
      enableIpv6: !disableIpv6,
      uiPort: '51821',
    } as const;
    for (const invalid of [
      `${ipv4[0]},${ipv6[0]} `,
      `${ipv6[0]},${ipv4[0]} `,
      ipv4.join(', '),
      `${ipv4[0]},invalid `,
      `${ipv4[0]} ${ipv4[1]}`,
      `${ipv4[0]}\t`,
      `${ipv6[0]} \n`,
      `${ipv4[0]}\u00a0`,
      '0.0.0.0/08',
      '192.0.2.0/255.0.255.0',
      'files.internal/255.255.255.256',
      'FILES.INTERNAL',
      '192.0.2.1,missing-host.invalid',
      '192.0.2.10:443/TCP',
      '192.0.2.10:443\n',
      '[2001:db8::1]:65536/udp',
      // These used iptables because the original text before '/' wasn't IPv6.
      ` ${ipv6[0]}`,
      `${ipv6[1]} `,
      `${ipv6[1]},${ipv6[0]}`,
    ]) {
      expect(() =>
        peerAccessSettings(
          { ...saved, clients: [{ ...client, allowedIps: [invalid] }] },
          options
        )
      ).toThrow('invalid allowedIps');
      expect(() =>
        peerAccessSettings(
          {
            ...saved,
            defaultAllowedIps: [invalid],
            clients: [{ ...client, allowedIps: null }],
          },
          options
        )
      ).toThrow('firewall defaults');
    }
  }
);

test.each(['override', 'IPv6-only override', 'client routes', 'defaults'])(
  'uses only IPv4 destinations from saved %s when filtering is enabled',
  async (source) => {
    const previous = WG_ENV.DISABLE_IPV6;
    WG_ENV.DISABLE_IPV6 = true;
    onTestFinished(() => {
      WG_ENV.DISABLE_IPV6 = previous;
    });
    WG_ENV.WG_KIND = 'wireguard';
    const { store, manager } = await vpnFixture();
    const ipv4 = '192.0.2.0/24';
    const ipv4Rule = '198.51.100.0/24:443/TCP';
    const sites = ['fe80::1%eth0', 'fe80::2%eth0/64'];
    const scopedRules = [
      ...sites,
      '[fe80::3%eth0]',
      '[fe80::4%eth0/64]:53/udp',
    ];
    const firewallIps =
      source === 'override'
        ? [ipv4Rule, ...scopedRules]
        : source === 'IPv6-only override'
          ? scopedRules
          : null;
    const allowedIps = source === 'defaults' ? null : [ipv4, ...sites];
    const defaultAllowedIps = ['0.0.0.0/0', ...sites];
    await store.interfaces.update({ firewallEnabled: true });
    await store.userConfigs.update({ host: 'vpn.example', defaultAllowedIps });
    await store.clients.update(1, { firewallIps, allowedIps });
    await start();
    const expected = {
      firewall: { enabled: true, defaultAllowedIps: ['0.0.0.0/0'] },
      clients: [
        source === 'override'
          ? { firewallIps: [ipv4Rule] }
          : source === 'IPv6-only override'
            ? { firewallIps: [], allowedIps: [] }
            : { firewallIps: null, allowedIps: allowedIps ? [ipv4] : null },
      ],
    };
    expect(manager.startTunnel.mock.lastCall?.[0]).toMatchObject(expected);

    getCurrentUser.mockResolvedValue({ id: 1, role: 2 });
    const form = (await store.clients.getPublic(1))!;
    await updateClient(post('client/1', { ...form, name: 'Renamed' }));
    expect(manager.applyTunnel.mock.lastCall?.[0]).toMatchObject(expected);
    expect(await store.clients.get(1)).toMatchObject({
      allowedIps,
      firewallIps,
    });
    expect((await store.userConfigs.get()).defaultAllowedIps).toEqual(
      defaultAllowedIps
    );

    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    await expect(
      updateClient(
        post('client/1', { ...form, firewallIps: ['[fe80::5%eth0]:80'] })
      )
    ).rejects.toMatchObject({ status: 400 });
  }
);

test('repairs an invalid IPv4 firewall rule while retaining inherited scoped defaults', async () => {
  const previous = WG_ENV.DISABLE_IPV6;
  WG_ENV.DISABLE_IPV6 = true;
  onTestFinished(() => {
    WG_ENV.DISABLE_IPV6 = previous;
  });
  WG_ENV.WG_KIND = 'amneziawg';
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ mtu: 1280.5, firewallEnabled: true });
  await store.userConfigs.update({ defaultAllowedIps: ['fe80::1%eth0'] });
  // The IPv4 port is out of range, even alongside a recognized IPv6 rule.
  await store.clients.update(1, {
    firewallIps: ['[fe80::1%eth0]:443', '192.0.2.1:65536/udp'],
    allowedIps: null,
  });
  vi.spyOn(console, 'error').mockImplementation(() => {});
  await start();
  expect(manager.startTunnel).not.toHaveBeenCalled();
  const form = (await store.clients.getPublic(1))!;
  await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
    status: 400,
  });
  await updateClient(post('client/1', { ...form, firewallIps: null }));
  const network = await store.interfaces.get();
  const reason = interfaceStatus(network).restartReason;
  expect(reason).toContain('mtu');
  expect(reason).not.toContain('firewall');
  await updateInterface(post('admin/interface', { ...network, mtu: 1280 }));
  expect(manager.startTunnel.mock.lastCall?.[0].firewall).toEqual({
    enabled: true,
    defaultAllowedIps: [],
  });
  expect((await store.userConfigs.get()).defaultAllowedIps).toEqual([
    'fe80::1%eth0',
  ]);
});

test.each(['wireguard', 'amneziawg'] as const)(
  '%s ignores inactive saved firewall overrides and checks them before enabling filtering',
  async (kind) => {
    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    WG_ENV.WG_KIND = kind;
    const { store, manager } = await vpnFixture();
    const legacy = ['fe80::1%eth0'];
    await store.clients.update(1, { firewallIps: legacy });
    await start();
    expect(manager.startTunnel).toHaveBeenCalledOnce();
    expect(
      manager.startTunnel.mock.lastCall?.[0].clients[0]
    ).not.toHaveProperty('firewallIps');

    const form = (await store.clients.getPublic(1))!;
    getCurrentUser.mockResolvedValue({ id: 1, role: 2 });
    await updateClient(post('client/1', { ...form, name: 'Renamed' }));
    expect(await store.clients.getPublic(1)).toMatchObject({
      name: 'Renamed',
      firewallIps: legacy,
    });

    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    const enable = { ...(await store.interfaces.get()), firewallEnabled: true };
    await expect(
      updateInterface(post('admin/interface', enable))
    ).rejects.toMatchObject({
      status: 422,
      message: expect.stringContaining('firewallIps'),
    });
    expect((await store.interfaces.get()).firewallEnabled).toBe(false);
    await expect(
      updateClient(post('client/1', { ...form, firewallIps: ['fe80::2%eth0'] }))
    ).rejects.toMatchObject({ status: 400 });
    const repaired = ['192.0.2.1:443/tcp'];
    await updateClient(post('client/1', { ...form, firewallIps: repaired }));
    await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
      status: 400,
    });
    await updateInterface(post('admin/interface', enable));
    expect(
      manager.applyTunnel.mock.lastCall?.[0].clients[0]?.firewallIps
    ).toEqual(repaired);
  }
);

test.each(['full', 'common-only'] as const)(
  'WireGuard %s edits preserve dormant AmneziaWG fields from an older database',
  async (form) => {
    const store = await settingsFixture('wireguard');
    const junk = { jMin: 20, jMax: null, i1: 'old signature' };
    await store.interfaces.update(junk);
    await store.clients.update(1, junk);
    await store.userConfigs.update({ defaultJMin: 20, defaultJMax: null });
    const network = await store.interfaces.get();
    const client = (await store.clients.getPublic(1))!;
    const defaults = await store.userConfigs.get();

    const networkForm =
      form === 'full'
        ? network
        : dualStackInterfaceUpdateSchemas.wireguard.parse(network);
    const clientForm =
      form === 'full' ? client : clientUpdateSchemas.wireguard.parse(client);
    const defaultsForm =
      form === 'full'
        ? defaults
        : userConfigUpdateSchemas.wireguard.parse(defaults);
    await updateInterface(
      post('admin/interface', { ...networkForm, port: 52000 })
    );
    await updateClient(post('client/1', { ...clientForm, name: 'Renamed' }));
    await updateDefaults(
      post('admin/userconfig', {
        ...defaultsForm,
        host: 'new.example',
      })
    );

    expect(await store.interfaces.get()).toMatchObject({
      ...junk,
      port: 52000,
    });
    expect(await store.clients.getPublic(1)).toMatchObject({
      ...junk,
      name: 'Renamed',
    });
    expect(await store.userConfigs.get()).toMatchObject({
      defaultJMin: 20,
      defaultJMax: null,
      host: 'new.example',
    });
  }
);

test.each([false, true])(
  'preserves unused saved client routes with filtering enabled=%s',
  async (firewallEnabled) => {
    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    WG_ENV.WG_KIND = 'wireguard';
    const { store, manager } = await vpnFixture();
    const legacy = ['fe80::1%eth0'];
    const firewallIps = firewallEnabled ? ['192.0.2.1:443/tcp'] : null;
    await store.interfaces.update({ firewallEnabled });
    await store.clients.update(1, { allowedIps: legacy, firewallIps });
    await start();
    expect(manager.startTunnel).toHaveBeenCalledOnce();

    const form = (await store.clients.getPublic(1))!;
    getCurrentUser.mockResolvedValue({ id: 1, role: 2 });
    await updateClient(post('client/1', { ...form, name: 'Renamed' }));
    expect(await store.clients.getPublic(1)).toMatchObject({
      name: 'Renamed',
      allowedIps: legacy,
    });

    getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
    const activate = firewallEnabled
      ? updateClient(post('client/1', { ...form, firewallIps: [] }))
      : updateInterface(
          post('admin/interface', {
            ...(await store.interfaces.get()),
            firewallEnabled: true,
          })
        );
    await expect(activate).rejects.toMatchObject({ status: 422 });
    await expect(
      updateClient(post('client/1', { ...form, allowedIps: ['fe80::2%eth0'] }))
    ).rejects.toMatchObject({ status: 400 });
    await updateClient(post('client/1', { ...form, allowedIps: ['::/0'] }));
    await expect(updateClient(post('client/1', form))).rejects.toMatchObject({
      status: 400,
    });
  }
);

test('validates saved defaults when an enabled client inherits them', async () => {
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  WG_ENV.WG_KIND = 'wireguard';
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ firewallEnabled: true });
  const legacy = ['fe80::1%eth0'];
  await store.userConfigs.update({
    host: 'vpn.example',
    defaultAllowedIps: legacy,
  });
  await store.clients.update(1, { allowedIps: [] });
  await start();
  expect(manager.startTunnel).toHaveBeenCalledOnce();
  const defaults = await store.userConfigs.get();
  await updateDefaults(post('admin/userconfig', { ...defaults, port: 51900 }));
  await expect(
    updateDefaults(
      post('admin/userconfig', {
        ...defaults,
        defaultAllowedIps: ['fe80::2%eth0'],
      })
    )
  ).rejects.toMatchObject({ status: 400 });

  const form = (await store.clients.getPublic(1))!;
  await updateClient(
    post('client/1', { ...form, allowedIps: null, enabled: false })
  );
  expect(manager.applyTunnel.mock.lastCall?.[0].clients).toEqual([]);
  await expect(
    updateClient(post('client/1', { ...form, allowedIps: null, enabled: true }))
  ).rejects.toMatchObject({
    status: 422,
    message: expect.stringContaining('firewall defaults'),
  });
  expect((await store.clients.get(1))?.enabled).toBe(false);
  expect(await store.userConfigs.get()).toMatchObject({
    port: 51900,
    defaultAllowedIps: legacy,
  });
});

test.each(['wireguard', 'amneziawg'] as const)(
  '%s validates shared fields and enforces the IPv6 MTU minimum in dual-stack mode',
  async (kind) => {
    const store = await settingsFixture(kind);
    const network = await store.interfaces.get();
    const client = await store.clients.getPublic(1);
    const defaults = await store.userConfigs.get();
    await expect(
      updateInterface(post('admin/interface', { ...network, mtu: 1100 }))
    ).rejects.toMatchObject({ status: 400, message: 'validation.ipv6Mtu' });
    await expect(
      updateClient(post('client/1', { ...client, persistentKeepalive: 1.5 }))
    ).rejects.toMatchObject({ status: 400 });
    await expect(
      updateDefaults(post('admin/userconfig', { ...defaults, port: 0 }))
    ).rejects.toMatchObject({ status: 400 });
    WG_ENV.DISABLE_IPV6 = true;
    await updateInterface(post('admin/interface', { ...network, mtu: 1100 }));
    expect((await store.interfaces.get()).mtu).toBe(1100);
  }
);

test.each(['wireguard', 'amneziawg'] as const)(
  '%s persists valid AmneziaWG preparation and rejects newly invalid edits',
  async (kind) => {
    const store = await settingsFixture(kind);
    const network = await store.interfaces.get();
    const client = await store.clients.getPublic(1);
    const defaults = await store.userConfigs.get();

    function updateJunkSizes(jMax: number | null) {
      const junk = { jMin: 20, jMax };
      return [
        updateInterface(post('admin/interface', { ...network, ...junk })),
        updateClient(post('client/1', { ...client, ...junk })),
        updateDefaults(
          post('admin/userconfig', {
            ...defaults,
            defaultJMin: 20,
            defaultJMax: jMax,
          })
        ),
      ];
    }
    await Promise.all(updateJunkSizes(30));
    await Promise.all(
      updateJunkSizes(null).map((request) =>
        expect(request).rejects.toMatchObject({
          status: 400,
          message: 'validation.junkSizeBounds',
        })
      )
    );
    expect(await store.interfaces.get()).toMatchObject({ jMin: 20, jMax: 30 });
    expect(await store.clients.getPublic(1)).toMatchObject({
      jMin: 20,
      jMax: 30,
    });
    expect(await store.userConfigs.get()).toMatchObject({
      defaultJMin: 20,
      defaultJMax: 30,
    });
  }
);
