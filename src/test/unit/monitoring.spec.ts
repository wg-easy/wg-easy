import { expect, test, vi } from 'vitest';

import { testKey } from '../helpers/wireguardKeys';
import { vpnFixture } from '../helpers/vpn';
import { resetCryptoMocks } from '../helpers/crypto';
import { requestEvent } from '../helpers/request';

import { start, stop, tunnelReady } from '#server/features/vpn/lifecycle';
import jsonMetrics from '#server/routes/metrics/json.get';
import prometheusMetrics from '#server/routes/metrics/prometheus.get';

async function fixture() {
  const result = await vpnFixture();
  await start();
  resetCryptoMocks();
  await result.store.general.update({
    metricsJson: true,
    metricsPrometheus: true,
    metricsPassword: null,
  });
  return result;
}

test('uses the same counts and peer status for both monitoring formats', async () => {
  const { store, manager } = await fixture();
  const now = 1_800_000_000_000;
  vi.spyOn(Date, 'now').mockReturnValue(now);
  await store.clients.update(1, {
    name: 'home\\office\n"peer"',
    enabled: false,
  });
  await store.clients.insert({
    ...(await store.clients.get(1))!,
    id: 2,
    name: 'Offline',
    enabled: true,
    publicKey: 'offline',
    ipv4Address: '10.8.0.3',
    ipv6Address: 'fd00::3',
  });
  await store.clients.insert({
    ...(await store.clients.get(2))!,
    id: 3,
    name: 'Online',
    publicKey: testKey(33),
    ipv4Address: '10.8.0.4',
    ipv6Address: 'fd00::4',
  });
  const online = {
    publicKey: testKey(33),
    endpoint: '192.0.2.3:50003',
    latestHandshakeAt: new Date(now - 12_000),
    transferRx: 56,
    transferTx: 78,
  };
  const peer = {
    publicKey: testKey(31),
    endpoint: '192.0.2.1:50000',
    latestHandshakeAt: new Date(now - 30_000),
    transferRx: 12,
    transferTx: 34,
  };
  manager.peerStats.mockResolvedValue([
    peer,
    online,
    { ...peer, publicKey: 'unknown', transferTx: 999 },
  ]);

  const json = await jsonMetrics(requestEvent('http://localhost/metrics/json'));
  expect(json).toMatchObject({
    wireguard_configured_peers: 3,
    wireguard_enabled_peers: 2,
    wireguard_connected_peers: 2,
    wireguard_stats_available: 1,
  });
  expect(
    json.clients.find(
      (client) => client.enabled && client.publicKey === online.publicKey
    )
  ).toMatchObject(online);
  expect(
    json.clients.find((client) => client.publicKey === testKey(31))
  ).toMatchObject({
    transferRx: 12,
    transferTx: 34,
    endpoint: '192.0.2.1:50000',
  });
  expect(
    json.clients.find((client) => client.publicKey === 'offline')
  ).toMatchObject({
    latestHandshakeAt: null,
    transferRx: null,
    transferTx: null,
    endpoint: null,
  });
  for (const client of json.clients) {
    expect(client).not.toHaveProperty('privateKey');
    expect(client).not.toHaveProperty('preSharedKey');
  }
  const event = requestEvent('http://localhost/metrics/prometheus');
  const text = await prometheusMetrics(event);
  expect(event.res.headers.get('content-type')).toBe('text/plain');
  expect(text).toContain('wireguard_configured_peers{interface="wg0"} 3');
  expect(text).toContain('wireguard_enabled_peers{interface="wg0"} 2');
  expect(text).toContain('wireguard_connected_peers{interface="wg0"} 2');
  expect(text).toContain('wireguard_stats_available{interface="wg0"} 1');
  expect(text).toMatch(/wireguard_sent_bytes\{[^\n]+name="Online"\} 78/);
  expect(text).toMatch(/wireguard_received_bytes\{[^\n]+name="Online"\} 56/);
  expect(text).toMatch(
    /wireguard_latest_handshake_seconds\{[^\n]+name="Online"\} 12/
  );
  expect(text).toContain(
    'wireguard_peer_endpoint_info{interface="wg0",name="Online",endpoint="192.0.2.3:50003"} 1'
  );
  expect(text).toContain(String.raw`name="home\\office\n\"peer\""`);
  expect(text).toMatch(/wireguard_sent_bytes\{[^\n]+\} 34/);
  expect(text).toMatch(/wireguard_received_bytes\{[^\n]+\} 12/);
  expect(text).toMatch(/wireguard_latest_handshake_seconds\{[^\n]+\} 30/);
  expect(text).toMatch(
    /wireguard_latest_handshake_seconds\{[^\n]+name="Offline"\} 0/
  );
  expect(text).toContain('Seconds since the last handshake');
  expect(text).not.toContain('999');
  expect(text).not.toContain('secret');
  expect(manager.peerStats).toHaveBeenNthCalledWith(1, 'wg0');
  expect(manager.peerStats).toHaveBeenNthCalledWith(2, 'wg0');
});

test('renders empty monitoring output without inventing peers', async () => {
  const { store } = await fixture();
  await store.clients.deleteMany([1]);
  expect(
    await jsonMetrics(requestEvent('http://localhost/metrics/json'))
  ).toEqual({
    wireguard_configured_peers: 0,
    wireguard_enabled_peers: 0,
    wireguard_connected_peers: 0,
    wireguard_stats_available: 1,
    clients: [],
  });
  const text = await prometheusMetrics(
    requestEvent('http://localhost/metrics/prometheus')
  );
  expect(text).toContain('wireguard_configured_peers{interface="wg0"} 0');
  expect(text).not.toMatch(/^wireguard_sent_bytes\{/m);
});

test('a late readiness reply cannot mark a stopped manager healthy', async () => {
  const { manager } = await fixture();
  const reply = Promise.withResolvers<boolean>();
  manager.ready.mockReturnValueOnce(reply.promise);
  const ready = tunnelReady();
  expect(manager.ready).toHaveBeenCalledWith('wg0');
  const stopped = stop();
  reply.resolve(true);
  expect(await ready).toBe(false);
  await stopped;
});

test.each(['failed read', 'absent manager'])(
  'keeps saved metrics available (%s)',
  async (failure) => {
    const { manager } = await fixture();
    if (failure === 'absent manager') {
      await stop();
    } else {
      manager.peerStats.mockRejectedValue(new Error('no device'));
    }
    const json = await jsonMetrics(
      requestEvent('http://localhost/metrics/json')
    );
    expect(json).toMatchObject({
      wireguard_configured_peers: 1,
      wireguard_enabled_peers: 1,
      wireguard_connected_peers: null,
      wireguard_stats_available: 0,
      clients: [
        {
          name: 'Client',
          transferRx: null,
          transferTx: null,
          latestHandshakeAt: null,
          endpoint: null,
        },
      ],
    });
    const text = await prometheusMetrics(
      requestEvent('http://localhost/metrics/prometheus')
    );
    expect(text).toContain('wireguard_configured_peers{interface="wg0"} 1');
    expect(text).toContain('wireguard_enabled_peers{interface="wg0"} 1');
    expect(text).toContain('wireguard_stats_available{interface="wg0"} 0');
    expect(text).not.toMatch(
      /^wireguard_(connected|sent|received|latest|peer)_/m
    );
  }
);

test.each([
  ['json', jsonMetrics],
  ['prometheus', prometheusMetrics],
] as const)(
  'authorizes %s before reading host state',
  async (format, handler) => {
    const { store, manager } = await fixture();
    await store.general.update({ metricsPassword: 'hash:secret' });
    await expect(
      handler(requestEvent(`http://localhost/metrics/${format}`))
    ).rejects.toMatchObject({ status: 401 });
    expect(manager.peerStats).not.toHaveBeenCalled();
    await handler(
      requestEvent(`http://localhost/metrics/${format}`, {
        headers: { authorization: 'Bearer secret' },
      })
    );
    expect(manager.peerStats).toHaveBeenCalledOnce();
  }
);
