import { describe, expect, onTestFinished, test, vi } from 'vitest';

import { vpnDatabaseFixture } from '../helpers/database';
import { testKey } from '../helpers/wireguardKeys';
import { vpnFixture } from '../helpers/vpn';
import { simulatedManager } from '../helpers/simulatedManager';

import * as settings from '#server/features/vpn/interface';
import * as vpn from '#server/features/vpn/lifecycle';
import { parseRoutingTableId } from '#shared/utils/routingTable';
import * as clients from '#server/features/vpn/clients';
import { download } from '#server/features/vpn/provisioning';
import { InterfaceUpdateSchema } from '#shared/contracts/interface';
import { UserConfigUpdateSchema } from '#shared/contracts/userConfig';
import { WG_ENV } from '#server/utils/config';
import { roles } from '#shared/utils/permissions';

const admin = { id: 1, role: roles.ADMIN };

async function settingsFixture() {
  const fixture = await vpnFixture();
  // Startup normally replaces the migration's uninitialized AWG headers.
  await fixture.store.interfaces.update({
    h1: '5',
    h2: '6',
    h3: '7',
    h4: '8',
  });
  return fixture;
}

describe('interface settings', () => {
  test.each([
    ['IPv4', 'iptables-conntrack'],
    ['IPv6', 'ip6tables-conntrack'],
    ['IPv6', 'before:ip6tables-probe-create'],
  ])(
    'requires %s conntrack before enabling filtering without peers (%s)',
    async (family, fault) => {
      const { store } = await vpnDatabaseFixture();
      const { control, readDevice } = await simulatedManager();
      await store.hooks.update({ postUp: '', postDown: '' });
      await store.clients.update(1, { enabled: false });
      await vpn.start();
      const before = await store.interfaces.get();
      const serving = await readDevice();
      expect(serving.peers).toEqual([]);
      await control('fault', fault);
      const proposal = InterfaceUpdateSchema.parse({
        ...before,
        mtu: 1400,
        firewallEnabled: true,
      });
      await expect(settings.update(admin, proposal)).rejects.toMatchObject({
        status: 422,
        message: expect.stringMatching(
          new RegExp(family + ' conntrack.*' + fault)
        ),
      });
      expect(await store.interfaces.get()).toEqual(before);
      expect(await readDevice()).toEqual(serving);
      expect(await vpn.tunnelReady()).toBe(true);

      await control('fault');
      await settings.update(admin, proposal);
      expect(await store.interfaces.get()).toMatchObject({
        mtu: 1400,
        firewallEnabled: true,
      });
      expect(await readDevice()).toEqual({ ...serving, mtu: 1400 });
      expect(await vpn.tunnelReady()).toBe(true);
    }
  );

  test('enables and starts an IPv4-only filter without IPv6 conntrack and can disable it after IPv4 support is lost', async () => {
    const { store } = await vpnDatabaseFixture();
    const { control, live } = await simulatedManager();
    const previous = WG_ENV.DISABLE_IPV6;
    WG_ENV.DISABLE_IPV6 = true;
    onTestFinished(() => {
      WG_ENV.DISABLE_IPV6 = previous;
    });
    await store.hooks.update({ postUp: '', postDown: '' });
    await control('fault', 'ip6tables-conntrack');
    await vpn.start();
    const before = InterfaceUpdateSchema.parse(await store.interfaces.get());
    await settings.update(admin, { ...before, firewallEnabled: true });
    expect((await store.interfaces.get()).firewallEnabled).toBe(true);
    await vpn.restart();
    expect(await vpn.tunnelReady()).toBe(true);
    expect((await live()).peers).toEqual([`${testKey(31)} 10.8.0.2/32`]);

    await control('fault', 'iptables-conntrack');
    await settings.update(admin, before);
    expect((await store.interfaces.get()).firewallEnabled).toBe(false);
    await vpn.restart();
    expect(await vpn.tunnelReady()).toBe(true);
  });

  test('reports the first failed host check before saving a filtered AmneziaWG site', async () => {
    const { store } = await vpnDatabaseFixture();
    const { control } = await simulatedManager();
    const kind = WG_ENV.WG_KIND;
    WG_ENV.WG_KIND = 'amneziawg';
    onTestFinished(() => {
      WG_ENV.WG_KIND = kind;
    });
    await store.hooks.update({ postUp: '', postDown: '' });
    await store.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
    await vpn.start();
    const before = await settings.get(admin);
    const proposal = InterfaceUpdateSchema.parse({
      ...before,
      firewallEnabled: true,
      i1: '<dz 2>', // Only supported by userspace.
    });
    for (const [fault, error] of [
      ['iptables', 'simulated failure: iptables'],
      ['iptables-conntrack', 'routed reply firewall check failed'],
      ['', 'invalid AmneziaWG packet description'],
    ] as const) {
      await control('fault', fault);
      await expect(settings.update(admin, proposal)).rejects.toThrow(error);
      expect(await settings.get(admin)).toEqual(before);
    }

    await settings.update(admin, { ...proposal, i1: '<c>' });
    expect(await settings.get(admin)).toMatchObject({
      firewallEnabled: true,
      i1: '<c>',
    });
    expect(await vpn.tunnelReady()).toBe(true);
  });

  test('identifies staged settings and clears each one when it matches the running interface', async () => {
    const { store } = await settingsFixture();
    await vpn.start();
    const before = await store.interfaces.get();
    await settings.update(
      admin,
      InterfaceUpdateSchema.parse({ ...before, port: 51830, device: 'lo' })
    );
    await settings.updateCidr(admin, {
      ipv4Cidr: '10.91.0.0/24',
      ipv6Cidr: 'fd91::/64',
    });
    expect((await settings.get(admin)).pendingFields).toEqual([
      'port',
      'device',
      'ipv4Cidr',
      'ipv6Cidr',
    ]);
    await settings.update(admin, InterfaceUpdateSchema.parse(before));
    expect((await settings.get(admin)).pendingFields).toEqual([
      'ipv4Cidr',
      'ipv6Cidr',
    ]);
    await vpn.restart();
    expect(await settings.get(admin)).toMatchObject({
      restartRequired: false,
      pendingFields: [],
    });
  });

  test.each([
    [{ i2: '<c>' }, { I2: '<c>' }, 'I2: invalid AmneziaWG packet description'],
    [{ s4: 200, mtu: null }, { S4: 200 }, 'below the IPv6 minimum'],
    [
      { randomTrailers: true },
      { RandomTrailers: true },
      'requires AmneziaWG 3.1',
    ],
  ] as const)(
    'keeps the saved interface when the backend rejects %j',
    async (change, fields, message) => {
      const { store, manager } = await settingsFixture();
      const kind = WG_ENV.WG_KIND;
      WG_ENV.WG_KIND = 'amneziawg';
      onTestFinished(() => {
        WG_ENV.WG_KIND = kind;
      });
      const before = await store.interfaces.get();
      const profile = await download(admin, 1);
      const data = InterfaceUpdateSchema.parse({ ...before, ...change });
      manager.check.mockRejectedValueOnce(new Error(message));
      await expect(settings.update(admin, data)).rejects.toThrow(message);
      expect(manager.check).toHaveBeenCalledWith(before.name, {
        device: { amnezia: expect.objectContaining(fields) },
        mtu: data.mtu,
        clients: [{ publicKey: testKey(31), serverEndpoint: null }],
      });
      expect(await store.interfaces.get()).toEqual(before);
      expect(await download(admin, 1)).toEqual(profile);
      expect(manager.serving).not.toHaveBeenCalled();
      expect(manager.cold).not.toHaveBeenCalled();
    }
  );

  test('checks the filtered AmneziaWG site in one request and rejects a changed peer', async () => {
    const { store, manager } = await settingsFixture();
    const kind = WG_ENV.WG_KIND;
    WG_ENV.WG_KIND = 'amneziawg';
    onTestFinished(() => {
      WG_ENV.WG_KIND = kind;
    });
    const before = await store.interfaces.get();
    await store.clients.update(1, {
      serverEndpoint: 'first.example:51820',
      serverAllowedIps: ['192.0.2.0/24'],
    });
    const data = InterfaceUpdateSchema.parse({
      ...before,
      mtu: 1400,
      firewallEnabled: true,
    });
    manager.check.mockImplementationOnce(async () => {
      expect(await store.transaction((tx) => tx.interfaces.get())).toEqual(
        before
      );
      await store.clients.update(1, { serverEndpoint: 'localhost:51820' });
      return true;
    });

    await expect(settings.update(admin, data)).rejects.toMatchObject({
      status: 409,
    });
    expect(manager.check).toHaveBeenCalledExactlyOnceWith(before.name, {
      device: { amnezia: expect.any(Object) },
      mtu: 1400,
      clients: [
        { publicKey: testKey(31), serverEndpoint: 'first.example:51820' },
      ],
      filterTables: true,
      disableIpv6: false,
    });
    expect(await store.interfaces.get()).toEqual(before);
    expect(manager.cold).not.toHaveBeenCalled();

    await settings.update(admin, data);
    expect(manager.check.mock.lastCall?.[1].clients?.[0]?.serverEndpoint).toBe(
      'localhost:51820'
    );
    expect(await settings.get(admin)).toMatchObject({
      mtu: 1400,
      firewallEnabled: true,
    });
  });

  test('validates numeric routing tables with the kernel parser before saving', () => {
    const schema = InterfaceUpdateSchema.shape.routingTable;
    for (const [value, id] of [
      ['0', 0],
      ['000', 0],
      ['010', 8],
      ['100', 100],
      ['4294967295', 0xffffffff],
    ] as const) {
      expect(parseRoutingTableId(schema.parse(value))).toBe(id);
    }
    expect(schema.parse('auto')).toBe('auto');
    expect(schema.parse('off')).toBe('off');
    for (const value of ['08', '4294967296', '040000000000', '-1', '1.5']) {
      expect(schema.safeParse(value).success, value).toBe(false);
      expect(parseRoutingTableId(value)).toBeUndefined();
    }
  });

  test.each([{ mtu: 1400.5 }, { routingTable: '08' }])(
    'keeps legacy invalid settings %j available until corrected',
    async (invalid) => {
      const { store, manager } = await settingsFixture();
      await store.clients.deleteMany([1]);
      await store.interfaces.update(invalid);
      vi.spyOn(console, 'error').mockImplementation(() => {});

      await vpn.start();
      await vpn.maintain();
      expect(await settings.get(admin)).toMatchObject({
        ...invalid,
        restartRequired: true,
        restartReason:
          'Correct the saved MTU or routing table in the admin panel.',
      });
      expect(manager.begin).toHaveBeenCalled();
      expect(manager.cold).not.toHaveBeenCalled();

      const saved = await settings.get(admin);
      await settings.update(
        admin,
        InterfaceUpdateSchema.parse({ ...saved, mtu: 1400, routingTable: '10' })
      );
      expect(manager.cold).toHaveBeenCalledOnce();
      expect(await settings.get(admin)).toMatchObject({
        mtu: 1400,
        routingTable: '10',
        restartRequired: false,
        restartReason: undefined,
      });
    }
  );

  test('starts a legacy dual-stack tunnel at the IPv6 minimum MTU', async () => {
    const { store, manager } = await settingsFixture();
    await store.interfaces.update({ mtu: 1200 });
    await vpn.start();
    expect(manager.cold).toHaveBeenCalledWith(
      expect.objectContaining({ mtu: 1280 })
    );
    expect(await settings.get(admin)).toMatchObject({
      mtu: 1200,
      restartRequired: false,
    });
  });

  test('restores traffic after a live MTU failure and retries the MTU', async () => {
    const { store, manager } = await settingsFixture();
    await store.interfaces.update({ firewallEnabled: true });
    await vpn.start();
    await manager.control('fault', 'mtu');
    const data = InterfaceUpdateSchema.parse({
      ...(await store.interfaces.get()),
      mtu: 1400,
    });
    await expect(settings.update(admin, data)).rejects.toThrow(
      'simulated failure: mtu'
    );
    expect(await settings.get(admin)).toMatchObject({
      restartRequired: false,
      restartReason: undefined,
      syncReason: 'simulated failure: mtu',
    });
    await manager.control('fault');
    await vpn.maintain();
    expect((await settings.get(admin)).syncReason).toBeUndefined();
    await vpn.maintain();
    expect(manager.serving).toHaveBeenCalledTimes(2);
    for (const [update] of manager.serving.mock.calls) {
      expect(update).toMatchObject({ mtu: 1400, firewall: { enabled: true } });
    }
    expect(manager.cold).toHaveBeenCalledOnce();
  });

  test('shows a site route deferred during startup until live reconciliation succeeds', async () => {
    const { store, manager } = await settingsFixture();
    await store.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
    await manager.control('fault', 'pending-route');
    await expect(settings.restart(admin)).rejects.toThrow(
      'simulated failure: pending-route'
    );
    expect(await settings.get(admin)).toMatchObject({
      restartRequired: false,
      syncReason: 'simulated failure: pending-route',
    });
    await manager.control('fault');
    await vpn.maintain();
    expect((await settings.get(admin)).syncReason).toBeUndefined();
    expect(manager.cold).toHaveBeenCalledOnce();
    expect(manager.serving).toHaveBeenCalledOnce();
  });

  test('never returns the server private key or removes it from storage', async () => {
    const { store } = await settingsFixture();
    await store.interfaces.update({ privateKey: 'server-secret' });
    const before = await store.interfaces.get();

    expect(await settings.get(admin)).toEqual({
      ...before,
      pendingFields: [],
      restartRequired: false,
      syncPending: false,
      privateKey: undefined,
    });
    expect(await store.interfaces.get()).toEqual(before);
  });

  test('denies non-admin changes before touching saved settings or the host', async () => {
    const { store, manager } = await settingsFixture();
    const network = await store.interfaces.get();
    const hooks = await store.hooks.get();
    const defaults = await store.userConfigs.get();
    const actor = { id: 1, role: roles.CLIENT };

    for (const operation of [
      () =>
        settings.update(
          actor,
          InterfaceUpdateSchema.parse({ ...network, firewallEnabled: true })
        ),
      () =>
        settings.updateCidr(actor, {
          ipv4Cidr: '192.0.2.0/24',
          ipv6Cidr: 'fd00::/64',
        }),
      () => settings.updateHooks(actor, { ...hooks, postUp: 'echo changed' }),
      () =>
        settings.updateDefaults(actor, {
          ...defaults,
          host: 'changed.example.com',
        }),
      () => settings.restart(actor),
    ]) {
      await expect(async () => operation()).rejects.toMatchObject({
        status: 403,
      });
    }

    expect(await store.interfaces.get()).toEqual(network);
    expect(await store.hooks.get()).toEqual(hooks);
    expect(await store.userConfigs.get()).toEqual(defaults);
    expect(manager.check).not.toHaveBeenCalled();

    expect(manager.cold).not.toHaveBeenCalled();
  });

  test.each([false, true])(
    'rejects unavailable firewall tools without saving any changes (IPv6 disabled=%s)',
    async (disableIpv6) => {
      const { store, manager } = await settingsFixture();
      const previous = WG_ENV.DISABLE_IPV6;
      WG_ENV.DISABLE_IPV6 = disableIpv6;
      onTestFinished(() => {
        WG_ENV.DISABLE_IPV6 = previous;
      });
      await store.interfaces.update({ firewallEnabled: false });
      const before = await store.interfaces.get();
      const missingTool = Object.assign(new Error('iptables unavailable'), {
        status: 400,
      });
      manager.check.mockRejectedValueOnce(missingTool);
      const update = () =>
        settings.update(
          admin,
          InterfaceUpdateSchema.parse({
            ...before,
            port: 51830,
            firewallEnabled: true,
          })
        );

      await expect(update()).rejects.toBe(missingTool);
      const exited = new Error('Tunnel manager exited');
      manager.check.mockRejectedValueOnce(exited);
      await expect(update()).rejects.toBe(exited);

      expect(manager.check).toHaveBeenCalledWith('wg0', {
        filterTables: true,
        disableIpv6,
      });
      expect(await store.interfaces.get()).toEqual(before);
    }
  );

  test.each([
    {
      name: 'interface',
      save: async () =>
        settings.update(
          admin,
          InterfaceUpdateSchema.parse({
            ...(await settings.get(admin)),
            mtu: 1400,
          })
        ),
      read: settings.get,
      expected: { mtu: 1400 },
    },
    {
      name: 'hooks',
      save: () =>
        settings.updateHooks(admin, {
          preUp: '',
          postUp: 'echo changed',
          preDown: '',
          postDown: '',
        }),
      read: settings.getHooks,
      expected: { postUp: 'echo changed' },
    },
    {
      name: 'defaults',
      save: async () =>
        settings.updateDefaults(admin, {
          ...(await settings.getDefaults(admin)),
          host: 'changed.example.com',
        }),
      read: settings.getDefaults,
      expected: { host: 'changed.example.com' },
    },
  ])(
    'reports a committed $name edit and the live failure together',
    async ({ save, read, expected }) => {
      const { manager } = await settingsFixture();
      await vpn.start();
      await manager.control('fault', 'read-routes');
      try {
        await expect(save()).rejects.toMatchObject({
          message: expect.stringMatching(/Change saved\..*read-routes/s),
          data: { committed: true },
        });
        expect(await read(admin)).toMatchObject(expected);
      } finally {
        await manager.control('fault');
      }
    }
  );

  test('applies an enabled firewall with the newly saved interface settings', async () => {
    const { store, manager } = await settingsFixture();
    const data = InterfaceUpdateSchema.parse({
      ...(await store.interfaces.get()),
      port: 51830,
      mtu: 1280,
      firewallEnabled: true,
    });

    await settings.update(admin, data);

    expect(await store.interfaces.get()).toMatchObject(data);
    expect(manager.cold.mock.lastCall?.[0]).toMatchObject({
      device: { listenPort: 51830 },
      mtu: 1280,
    });
    expect(manager.cold).toHaveBeenCalledOnce();
    expect(manager.cold.mock.lastCall?.[0].firewall).toMatchObject({
      enabled: true,
    });
  });

  test('allows other transactions through every firewall probe when an interface save starts the tunnel', async () => {
    const { store, manager } = await settingsFixture();
    const before = await store.interfaces.get();
    await store.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
    const probes: { check: unknown; enabled: boolean }[] = [];
    async function observe(check: {
      filterTables?: boolean;
      filtering?: boolean;
    }) {
      const current = await store.transaction(async (tx) => {
        const network = await tx.interfaces.get();
        if (check.filterTables) {
          await tx.oneTimeLinks.save(
            1,
            'profile',
            new Date(Date.now() + 60_000).toISOString()
          );
        } else if (network.firewallEnabled) {
          await tx.oneTimeLinks.delete(1);
        }
        await tx.clients.update(1, {
          dns: ['192.0.2.53'],
          updatedAt: '2026-01-01',
        });
        return network;
      });
      probes.push({ check, enabled: current.firewallEnabled });
    }
    manager.check.mockImplementation(async (_name, check) => {
      await observe(check);
      return true;
    });
    manager.reply.mockImplementation(async (_, command) => {
      if ('resume' in command && 'cold' in command.resume) {
        await observe({ filtering: command.resume.cold.firewall.enabled });
      }
    });

    await settings.update(
      admin,
      InterfaceUpdateSchema.parse({ ...before, firewallEnabled: true })
    );
    expect(probes).toEqual([
      {
        check: {
          filterTables: true,
          disableIpv6: false,
        },
        enabled: false,
      },
      { check: { filtering: true }, enabled: true },
    ]);
    expect(manager.cold).toHaveBeenCalledOnce();
  });

  test('rejects an interface save when a site changes during its probe', async () => {
    const { store, manager } = await settingsFixture();
    const before = await store.interfaces.get();
    await store.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
    await vpn.start();
    manager.check.mockImplementationOnce(async (_name, check) => {
      expect(check).toEqual({ filterTables: true, disableIpv6: false });
      await store.clients.update(1, { serverAllowedIps: ['2001:db8::/64'] });
      return true;
    });
    const data = InterfaceUpdateSchema.parse({
      ...before,
      firewallEnabled: true,
    });

    await expect(settings.update(admin, data)).rejects.toMatchObject({
      status: 409,
    });
    expect(await store.interfaces.get()).toEqual(before);
    expect(manager.serving).not.toHaveBeenCalled();
    await settings.update(admin, data);
    expect(manager.check).toHaveBeenCalledTimes(2);
    expect((await store.interfaces.get()).firewallEnabled).toBe(true);
  });

  test('keeps the saved addresses when a peer changes during a filtered cold start', async () => {
    const { store, manager } = await settingsFixture();
    await store.interfaces.update({
      firewallEnabled: true,
      ipv4Cidr: '10.9.0.1/24',
    });
    await store.clients.update(1, { serverAllowedIps: ['192.0.2.0/24'] });
    manager.reply.mockImplementation(async (_, command) => {
      if ('resume' in command && 'cold' in command.resume) {
        expect(command.resume.cold.firewall.enabled).toBe(true);
        await store.clients.update(1, { enabled: false });
      }
    });
    await expect(settings.restart(admin)).rejects.toMatchObject({
      status: 409,
    });
    expect(await store.clients.get(1)).toMatchObject({
      ipv4Address: '10.8.0.2',
      enabled: false,
    });
    expect(await vpn.tunnelReady()).toBe(false);
    manager.reply.mockReset();
    await settings.restart(admin);
    expect(manager.cold.mock.lastCall?.[0].clients).toEqual([]);
    expect((await store.clients.get(1))?.ipv4Address).toBe('10.9.0.2');
  });

  test('can disable the firewall even when its tools are unavailable', async () => {
    const { store, manager } = await settingsFixture();
    await store.interfaces.update({ firewallEnabled: true });
    manager.check.mockRejectedValue(new Error('iptables unavailable'));

    await settings.update(
      admin,
      InterfaceUpdateSchema.parse({
        ...(await store.interfaces.get()),
        firewallEnabled: false,
      })
    );

    expect((await store.interfaces.get()).firewallEnabled).toBe(false);
    expect(manager.check).not.toHaveBeenCalled();
    expect(manager.cold.mock.lastCall?.[0].firewall).toEqual({
      enabled: false,
    });
  });

  test('applies saved hooks using the current interface values', async () => {
    const { store, manager } = await settingsFixture();
    await store.interfaces.update({ port: 51830 });
    const hooks = {
      preUp: 'echo {{interface}}',
      postUp: 'echo {{port}}',
      preDown: '',
      postDown: 'echo stopped',
    };

    await settings.updateHooks(admin, hooks);

    expect(await settings.getHooks(admin)).toMatchObject(hooks);
    expect(manager.cold.mock.lastCall?.[0]).toMatchObject({
      device: { listenPort: 51830 },
      hooks,
    });
  });

  test('new defaults affect new peers and inherited settings without overwriting existing peer settings', async () => {
    const { store, manager } = await settingsFixture();
    await store.clients.update(1, {
      mtu: 1400,
      persistentKeepalive: 25,
      dns: ['192.0.2.53'],
      allowedIps: ['192.0.2.0/24'],
    });
    await store.interfaces.update({ firewallEnabled: true });
    const existing = await store.clients.get(1);
    const defaults = UserConfigUpdateSchema.parse({
      ...(await store.userConfigs.get()),
      host: 'vpn.example.com',
      port: 51830,
      defaultMtu: 1280,
      defaultPersistentKeepalive: 15,
      defaultDns: ['198.51.100.53'],
      defaultAllowedIps: ['198.51.100.0/24'],
    });

    await settings.updateDefaults(admin, defaults);

    expect(await settings.getDefaults(admin)).toMatchObject(defaults);
    expect(await store.clients.get(1)).toEqual(existing);
    expect(manager.cold.mock.lastCall?.[0].firewall).toMatchObject({
      defaultAllowedIps: defaults.defaultAllowedIps,
    });

    const createdId = await clients.create(admin, {
      name: 'New client',
      expiresAt: null,
    });
    for (const [id, lines] of [
      [
        1,
        [
          'MTU = 1400',
          'PersistentKeepalive = 25',
          'DNS = 192.0.2.53',
          'AllowedIPs = 192.0.2.0/24',
        ],
      ],
      [
        createdId,
        [
          'MTU = 1280',
          'PersistentKeepalive = 15',
          'DNS = 198.51.100.53',
          'AllowedIPs = 198.51.100.0/24',
        ],
      ],
    ] as const) {
      const { contents } = await download(admin, id);
      expect(contents.split('\n')).toEqual(
        expect.arrayContaining([...lines, 'Endpoint = vpn.example.com:51830'])
      );
    }
  });
});

test('checks saved AmneziaWG fields before asking the driver about capabilities', async () => {
  const { store, manager } = await settingsFixture();
  const kind = WG_ENV.WG_KIND;
  WG_ENV.WG_KIND = 'amneziawg';
  onTestFinished(() => {
    WG_ENV.WG_KIND = kind;
  });
  const network = await store.interfaces.get();
  for (const change of [
    { h2: network.h1 },
    { jMin: 30, jMax: 3 },
    { i1: '<c><dz 2>' },
  ]) {
    await expect(
      settings.update(admin, { ...network, ...change })
    ).rejects.toMatchObject({ status: 422 });
  }
  expect(manager.check).not.toHaveBeenCalled();
  expect(manager.cold).not.toHaveBeenCalled();
  expect(await store.interfaces.get()).toEqual(network);
  await settings.update(admin, { ...network, i1: '<c>' });
  expect(
    manager.check.mock.calls[0]?.[1].device?.amnezia?.packetFormats
  ).toEqual({ I1: ['kernel'] });
});
