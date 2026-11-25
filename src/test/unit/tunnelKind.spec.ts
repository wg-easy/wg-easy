import { afterEach, beforeEach, expect, test, vi } from 'vitest';

const spawnSync = vi.hoisted(() => vi.fn());
vi.mock('node:child_process', () => ({ spawnSync }));

beforeEach(() => {
  vi.clearAllMocks();
  vi.resetModules();
  vi.stubEnv('PORT', '51821');
  vi.stubEnv('EXPERIMENTAL_AWG', 'true');
  vi.stubEnv('OVERRIDE_AUTO_AWG', undefined);
});
afterEach(() => vi.unstubAllEnvs());

async function kind() {
  return (await import('#server/utils/config')).WG_ENV.WG_KIND;
}

test.each([
  ['false', 'awg', 'wireguard'],
  ['true', 'AWG', 'amneziawg'],
  ['true', 'WG', 'wireguard'],
])(
  'respects the experimental flag %s and override %s',
  async (flag, override, expected) => {
    vi.stubEnv('EXPERIMENTAL_AWG', flag);
    vi.stubEnv('OVERRIDE_AUTO_AWG', override);
    expect(await kind()).toBe(expected);
    expect(spawnSync).not.toHaveBeenCalled();
  }
);

test.each(['amneziawg', 'wireguard'])(
  'uses the detected kind %s',
  async (detected) => {
    spawnSync.mockReturnValue({ status: 0, stdout: detected + '\n' });
    expect(await kind()).toBe(detected);
    expect(spawnSync).toHaveBeenCalledExactlyOnceWith(
      'tunnel-manager',
      ['--detect-kind'],
      {
        encoding: 'utf8',
      }
    );
  }
);

test.each([
  { status: null, stdout: null },
  { status: 1, stdout: 'amneziawg\n' },
  { status: 0, stdout: 'unexpected\n' },
])('falls back to WireGuard for an unsuccessful probe %j', async (result) => {
  spawnSync.mockReturnValue(result);
  expect(await kind()).toBe('wireguard');
});
