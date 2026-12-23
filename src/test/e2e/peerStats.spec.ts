import { expect, test } from './fixtures';
import { clientCard, login } from './helpers';

test('shows unavailable statistics for a saved peer waiting for endpoint resolution', async ({
  api: { create, headers, json, post },
  page,
  request,
}) => {
  await create('Installed peer');
  const pending = await create('Pending peer');
  await post(pending + '/disable');
  const disabled = await json(pending);
  await post(pending, { ...disabled, serverEndpoint: 'offline.invalid:51820' });
  const enable = await request.post(pending + '/enable', { headers });
  expect(enable.ok()).toBe(false);
  expect(await json(pending)).toMatchObject({
    enabled: true,
    statsAvailable: false,
  });
  const offline = await json('/api/client?status=offline');
  expect(offline.total).toBe(1);
  expect(offline.clients[0].name).toBe('Installed peer');

  await login(page);
  const card = clientCard(page, 'Pending peer');
  await expect(card).toContainText('Live status unavailable');
  await expect(clientCard(page, 'Installed peer')).toContainText('Offline');

  await post(pending, { ...(await json(pending)), serverEndpoint: null });
  await expect(card).toContainText('Offline');
  expect((await json('/api/client?status=offline')).total).toBe(2);
});

for (const backend of ['wg', 'awg'] as const) {
  test.describe(backend, () => {
    test.use({ backend });
    test('reads live peer statistics while a down hook is blocked', async ({
      api: { create, download, json, post },
      app,
      request,
    }) => {
      const url = await create('Stats client');
      const hooks = await json('/api/admin/hooks');
      await post('/api/admin/hooks', {
        ...hooks,
        preDown:
          'touch /tmp/stats-hook; while ! test -f /tmp/release-hook; do sleep 0.1; done; ' +
          hooks.preDown,
      });
      await post('/api/admin/interface/restart');
      await post('/api/admin/general', {
        ...(await json('/api/admin/general')),
        metricsJson: true,
        metricsPrometheus: true,
        metricsPassword: null,
      });
      const { publicKey } = await json(url);
      const before = (await json('/api/client')).clients[0];
      expect(before).toMatchObject({
        publicKey,
        latestHandshakeAt: null,
        endpoint: null,
        transferRx: 0,
        transferTx: 0,
      });
      await app.connectClient(await download(url));
      await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(true);

      const restart = Promise.allSettled([
        post('/api/admin/interface/restart'),
      ]);
      try {
        await expect
          .poll(() =>
            app.shell('test -f /tmp/stats-hook && echo ready || true')
          )
          .toBe('ready');
        const [baseline] = (await json('/api/client?status=online')).clients;
        expect(baseline.publicKey).toBe(publicKey);
        await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(true);
        const list = await request.get('/api/client?status=online', {
          timeout: 5000,
          failOnStatusCode: true,
        });
        const [peer] = (await list.json()).clients;
        expect(peer.publicKey).toBe(publicKey);
        expect(peer.transferRx).toBeGreaterThan(baseline.transferRx);
        expect(peer.transferTx).toBeGreaterThan(baseline.transferTx);
        expect(Date.parse(peer.latestHandshakeAt)).toBeGreaterThan(0);
        expect(peer.endpoint).toBeTruthy();
        expect(await json(url)).toMatchObject({
          publicKey,
          endpoint: peer.endpoint,
          statsAvailable: true,
        });
        const metrics = await json('/metrics/json');
        expect(metrics.wireguard_connected_peers).toBe(1);
        expect(metrics.clients[0]).toMatchObject({
          publicKey,
          endpoint: peer.endpoint,
          latestHandshakeAt: peer.latestHandshakeAt,
        });
        expect(metrics.clients[0].transferRx).toBeGreaterThanOrEqual(
          peer.transferRx
        );
        expect(metrics.clients[0].transferTx).toBeGreaterThanOrEqual(
          peer.transferTx
        );
        const prometheus = await request.get('/metrics/prometheus', {
          failOnStatusCode: true,
        });
        const samples = await prometheus.text();
        const received = /^wireguard_received_bytes\{[^\n]+\} (\d+)$/m.exec(
          samples
        );
        const sent = /^wireguard_sent_bytes\{[^\n]+\} (\d+)$/m.exec(samples);
        expect(Number(received?.[1])).toBeGreaterThanOrEqual(peer.transferRx);
        expect(Number(sent?.[1])).toBeGreaterThanOrEqual(peer.transferTx);
      } finally {
        await app.execServer(['touch', '/tmp/release-hook']);
        await restart.then(([result]) => {
          if (result.status === 'rejected') {
            throw result.reason;
          }
        });
      }
    });
  });
}
