import { beforeEach, expect, test, vi } from 'vitest';

import { requestEvent } from '../helpers/request';

import setupMiddleware from '#server/middleware/setup';
import { status } from '#server/features/setup';

vi.mock('#server/features/setup', () => ({ status: vi.fn() }));
const app = vi.hoisted(() => ({ baseURL: '/' }));
vi.mock('nuxt/server', async (importOriginal) => ({
  ...(await importOriginal<typeof import('nuxt/server')>()),
  useRuntimeConfig: () => ({ app }),
}));

beforeEach(() => {
  app.baseURL = '/';
});

test.each(['/api/auth/methods', '/_i18n/en/messages.json'])(
  'passes %s through without reading setup state',
  async (path) => {
    vi.mocked(status).mockClear();
    await setupMiddleware(requestEvent(`https://vpn.example${path}`));
    expect(status).not.toHaveBeenCalled();
  }
);

test('uses the mounted path for setup exemptions and redirects', async () => {
  app.baseURL = '/admin/vpn/';
  vi.mocked(status).mockClear().mockResolvedValue({ step: 1, done: false });
  const visit = async (path: string) => {
    const event = requestEvent(`https://vpn.example${path}`);
    await setupMiddleware(event);
    return event.res.headers.get('location');
  };
  expect(await visit('/admin/vpn/api/health')).toBeNull();
  expect(await visit('/admin/vpn/_i18n/en/messages.json')).toBeNull();
  expect(status).not.toHaveBeenCalled();

  expect(await visit('/admin/vpn/setup/2')).toBeNull();
  for (const path of [
    '/admin/vpn/api-page',
    '/admin/vpn-extra/api/health',
    '/admin/vpn/page/api/health',
  ]) {
    expect(await visit(path)).toBe('/admin/vpn/setup/1');
  }
  app.baseURL = '/setup/2';
  expect(await visit('/setup/2')).toBe('/setup/2/setup/1');
});

test.each([
  ['/', 1, '/setup/1'],
  ['/setup/2', 1, null],
  ['/setup/migrate', 1, '/setup/1'],
  ['/metrics/json', 3, '/setup/3'],
  ['/setup/2', 3, '/setup/3'],
  ['/login/2fa', 3, null],
  ['/setup/migrate', 3, null],
  ['/setup/1', 0, '/'],
  ['/', 0, null],
] as const)(
  'visiting %s at step %i sends Location %s',
  async (path, step, location) => {
    vi.mocked(status).mockResolvedValue({ step, done: step === 0 });
    const event = requestEvent(`https://vpn.example${path}`);
    await setupMiddleware(event);
    expect(event.res.headers.get('location')).toBe(location);
  }
);
