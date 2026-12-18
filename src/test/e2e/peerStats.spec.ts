import { expect, test } from './fixtures';
import { clientCard, login } from './helpers';

test('starts a new traffic sample when returning from the client editor', async ({
  api,
  page,
}) => {
  const name = 'Traffic client';
  await api.create(name);
  const list = await api.json('/api/client');
  const peer = list.clients[0];
  Object.assign(peer, { transferRx: 100, transferTx: 200 });
  const initial = structuredClone(list);
  const nextPoll = Promise.withResolvers<undefined>();
  const checked = Promise.withResolvers<undefined>();
  let samples = 0;
  await page.route(/\/api\/client\?/, async (route) => {
    if (route.request().headers()['x-wg-sample'] !== 'return') {
      await route.fulfill({ json: initial });
      return;
    }
    // Serve the navigation baseline and next sample exactly once each.
    const sample = samples++;
    if (sample === 1) {
      await nextPoll.promise;
    } else if (sample > 1) {
      await checked.promise;
    }
    await route.fulfill({ json: list });
  });
  await page.clock.setFixedTime(new Date('2030-01-01T00:00:00Z'));
  await login(page);
  const card = clientCard(page, name);
  await expect(card.getByText('100 B', { exact: true })).toBeVisible();
  await card.getByRole('link', { name, exact: true }).click();
  await expect(page.getByLabel('Name', { exact: true })).toHaveValue(name);
  await page.clock.setFixedTime(new Date('2030-01-01T00:05:00Z'));
  // A delayed poll from the previous page has no return marker.
  await page.setExtraHTTPHeaders({ 'x-wg-sample': 'return' });
  Object.assign(peer, { transferRx: 900, transferTx: 800 });
  try {
    await page.getByRole('main').getByRole('link', { name: 'Clients' }).click();
    await expect(card.getByText('900 B', { exact: true })).toBeVisible();
    const rates = card.getByText(/ B\/s/);
    await expect(rates).toHaveText(['0 B/s', '0 B/s']);

    Object.assign(peer, { transferRx: 901, transferTx: 870 });
    await page.clock.setFixedTime(new Date('2030-01-01T00:05:02Z'));
    nextPoll.resolve(undefined);
    await expect(rates).toHaveText(['35 B/s', '0.5 B/s']);
  } finally {
    nextPoll.resolve(undefined);
    checked.resolve(undefined);
  }
});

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
