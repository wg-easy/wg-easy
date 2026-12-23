import { expect, test, vi } from 'vitest';

import { testKey } from '../helpers/wireguardKeys';
import { vpnDatabaseFixture } from '../helpers/database';

import { generateClientConfig } from '#server/features/vpn/configuration';
import { download } from '#server/features/vpn/provisioning';
import { roles } from '#shared/utils/permissions';
import { ClientUpdateSchema } from '#shared/contracts/client';
import { HooksUpdateSchema } from '#shared/contracts/hooks';
import { UserConfigUpdateSchema } from '#shared/contracts/userConfig';
import {
  readSettings,
  tunnelSettings,
} from '#server/features/vpn/tunnelSettings';

vi.mock('#server/utils/config', () => ({
  WG_ENV: { WG_INTERFACE: 'wg0', WG_KIND: 'wireguard', DISABLE_IPV6: false },
}));

async function fixture() {
  const { store } = await vpnDatabaseFixture();
  return {
    network: await store.interfaces.get(),
    defaults: await store.userConfigs.get(),
    client: (await store.clients.get(1))!,
  };
}

test('preserves invalid saved hook bytes for correction and refuses a partial client profile', async () => {
  const { store } = await vpnDatabaseFixture();
  const command = 'echo café\0echo next';
  await store.hooks.update({ postUp: command });
  await store.clients.update(1, { postDown: command });
  expect((await store.hooks.get()).postUp).toBe(command);
  const client = (await store.clients.get(1))!;
  expect(client.postDown).toBe(command);
  expect((await store.clients.getPublic(1))?.postDown).toBe(command);
  const network = await store.interfaces.get();
  const defaults = await store.userConfigs.get();
  expect(() => generateClientConfig(network, defaults, client)).toThrow(
    /PostDown/
  );
  await expect(download({ id: 1, role: roles.ADMIN }, 1)).rejects.toMatchObject(
    {
      status: 422,
      message: 'PostDown contains a NUL byte',
    }
  );
  for (const field of [
    HooksUpdateSchema.shape.postUp,
    ClientUpdateSchema.shape.postDown,
  ]) {
    expect(field.safeParse(command).success).toBe(false);
    expect(field.safeParse('echo café\r\necho next').success).toBe(true);
  }
});

test('clients and defaults accept whole keepalive seconds from 0 to 65535', () => {
  for (const field of [
    ClientUpdateSchema.shape.persistentKeepalive,
    UserConfigUpdateSchema.shape.defaultPersistentKeepalive,
  ]) {
    for (const value of [0, 1, 65535]) {
      expect(field.parse(value)).toBe(value);
    }
    for (const value of [-1, 0.1, 1.5, 65536]) {
      expect(field.safeParse(value).success).toBe(false);
    }
  }
});

test('sends one copy of each enabled client with its routing and firewall settings', async () => {
  const { store } = await vpnDatabaseFixture();
  await store.interfaces.update({ firewallEnabled: true });
  await store.userConfigs.update({ defaultAllowedIps: ['0.0.0.0/0'] });
  await store.clients.update(1, {
    allowedIps: ['10.0.0.0/8'],
    firewallIps: ['10.8.0.1:443/tcp'],
    serverAllowedIps: ['192.0.2.0/24', '2001:db8::/64'],
    serverEndpoint: 'peer.example.com:51820',
  });
  const client = (await store.clients.get(1))!;
  await store.clients.insert({
    ...client,
    id: 2,
    enabled: false,
    publicKey: 'disabled',
    ipv4Address: '10.8.0.3',
    ipv6Address: 'fd00::3',
  });
  const saved = await store.transaction(readSettings);
  const snapshot = tunnelSettings(saved, {
    kind: 'wireguard',
    enableIpv6: false,
    uiPort: '51821',
  });
  expect(snapshot.clients).toEqual([
    {
      id: client.id,
      name: client.name,
      publicKey: client.publicKey,
      preSharedKey: client.preSharedKey,
      serverEndpoint: 'peer.example.com:51820',
      ipv4Address: '10.8.0.2',
      ipv6Address: client.ipv6Address,
      serverAllowedIps: ['192.0.2.0/24', '2001:db8::/64'],
      allowedIps: ['10.0.0.0/8'],
      firewallIps: ['10.8.0.1:443/tcp'],
    },
  ]);
  expect(snapshot.firewall).toEqual({
    enabled: true,
    defaultAllowedIps: ['0.0.0.0/0'],
  });
  expect(snapshot).not.toHaveProperty('peers');
});

test('passes saved server AWG settings to the Go manager', async () => {
  const { store } = await vpnDatabaseFixture();
  const key = testKey(42);
  await store.interfaces.update({
    s1: 12,
    s2: 13,
    s3: 14,
    s4: 15,
    h1: null,
    h2: null,
    h3: null,
    h4: '400-410',
    headerProtectionKey: key,
    contentPaddingAddition: '1-8',
    randomTrailers: false,
  });
  const saved = await store.transaction(readSettings);
  const settings = tunnelSettings(saved, {
    kind: 'amneziawg',
    enableIpv6: true,
    uiPort: '51821',
  }).device.amnezia;
  expect(settings).toMatchObject({
    Jc: saved.network.jC,
    S3: 14,
    H4: '400-410',
    I5: null,
    HeaderProtectionKey: key,
    ContentPaddingAddition: '1-8',
    RandomTrailers: false,
  });
  expect(settings).not.toHaveProperty('privateKey');
});

test.each([false, true])(
  'renders client downloads with Amnezia=%s',
  async (amnezia) => {
    const { network, defaults, client } = await fixture();
    const configured = {
      ...network,
      h1: '5',
      headerProtectionKey: 'header-key',
      maxHandshakeAttempts: '9',
      randomTrailers: true,
      disableCookies: false,
    };
    const download = generateClientConfig(
      configured,
      defaults,
      { ...client, rekeyTimeout: '4-8', disableCookies: true },
      { amnezia }
    );
    if (amnezia) {
      expect(download).toContain('S1 = 128');
      expect(download).toContain('H1 = 5');
      expect(download).toContain('HeaderProtectionKey = header-key');
      expect(download).toContain('RandomTrailers = on');
      expect(download).not.toMatch(/^Jc =|^MaxHandshakeAttempts =/m);
      expect(download).toContain('RekeyTimeout = 4-8');
      expect(download).toContain('DisableCookies = on');
    } else {
      expect(download).not.toMatch(
        /^Jc =|^S1 =|^H1 =|^RandomTrailers =|^HeaderProtectionKey =/m
      );
    }
  }
);

test('formats IPv4-only client hooks and defaults', async () => {
  const { network, defaults, client } = await fixture();
  const config = generateClientConfig(
    network,
    {
      ...defaults,
      host: '2001:db8::1',
      defaultDns: ['1.1.1.1'],
      defaultAllowedIps: ['0.0.0.0/0'],
    },
    { ...client, preUp: 'echo one\necho two' },
    { enableIpv6: false }
  );
  expect(config).toBe(`[Interface]
PrivateKey = private
Address = 10.8.0.2/32
DNS = 1.1.1.1
PreUp = echo one echo two

[Peer]
PublicKey = ${network.publicKey}
AllowedIPs = 0.0.0.0/0
PersistentKeepalive = 0
Endpoint = [2001:db8::1]:${defaults.port}`);
  expect(
    generateClientConfig(network, defaults, { ...client, dns: [] })
  ).not.toMatch(/^DNS =/m);
});
