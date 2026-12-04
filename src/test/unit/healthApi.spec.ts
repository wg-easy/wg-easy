import { expect, test } from 'vitest';

import { requestEvent } from '../helpers/request';
import { vpnFixture } from '../helpers/vpn';

import health from '#server/api/health.get';
import { start } from '#server/features/vpn/lifecycle';

test('health reports readiness throughout database and tunnel startup', async () => {
  async function expectStatus(status: number) {
    const response = await health(requestEvent('http://localhost/api/health'));
    expect(response.status).toBe(status);
    expect(response.headers.get('Cache-Control')).toBe('no-store');
  }

  await expectStatus(503);
  const { manager } = await vpnFixture();
  await expectStatus(503);
  await start();
  manager.ready.mockResolvedValueOnce(false);
  await expectStatus(503);
  await expectStatus(204);
});
