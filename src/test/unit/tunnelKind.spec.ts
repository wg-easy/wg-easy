import { afterEach, beforeEach, expect, test, vi } from 'vitest';

const { execFile, runningTunnelKind } = vi.hoisted(() => ({
  execFile: vi.fn(),
  runningTunnelKind: vi.fn(),
}));
vi.mock('node:child_process', () => ({ execFile }));
vi.mock('#server/utils/serverLock', () => ({ runningTunnelKind }));

beforeEach(() => {
  vi.clearAllMocks();
  vi.resetModules();
  vi.stubEnv('PORT', '51821');
  vi.stubEnv('EXPERIMENTAL_AWG', 'true');
  vi.stubEnv('OVERRIDE_AUTO_AWG', undefined);
});
afterEach(() => vi.unstubAllEnvs());

test.each([
  ['false', 'awg', 'wireguard'],
  ['true', 'AWG', 'amneziawg'],
  ['true', 'WG', 'wireguard'],
])(
  'respects the experimental flag %s and override %s',
  async (flag, override, expected) => {
    vi.stubEnv('EXPERIMENTAL_AWG', flag);
    vi.stubEnv('OVERRIDE_AUTO_AWG', override);
    const { resolveTunnelKind, WG_ENV } = await import('#server/utils/config');
    expect(await resolveTunnelKind()).toBe(expected);
    expect(WG_ENV.WG_KIND).toBe(expected);
    expect(execFile).not.toHaveBeenCalled();
  }
);

test('the CLI skips detection on a serving volume', async () => {
  runningTunnelKind.mockReturnValueOnce('amneziawg');
  const { cliTunnelKind } = await import('#server/utils/config');
  expect(await cliTunnelKind('wg1')).toBe('amneziawg');
  expect(runningTunnelKind).toHaveBeenCalledWith('wg1');
  expect(execFile).not.toHaveBeenCalled();
});

test.each([
  [null, 'amneziawg\n', 'amneziawg'],
  [null, 'wireguard\n', 'wireguard'],
  [new Error('timeout'), 'amneziawg\n', 'wireguard'],
  [new Error('missing'), '', 'wireguard'],
  [null, 'unexpected\n', 'wireguard'],
] as const)(
  'selects one protocol after a bounded probe (%s, %j)',
  async (error, output, expected) => {
    const { resolveTunnelKind, WG_ENV } = await import('#server/utils/config');
    const first = resolveTunnelKind();
    const second = resolveTunnelKind();
    expect(() => WG_ENV.WG_KIND).toThrow('not yet resolved');
    expect(execFile).toHaveBeenCalledExactlyOnceWith(
      'tunnel-manager',
      ['--detect-kind'],
      { encoding: 'utf8', timeout: 5000, killSignal: 'SIGKILL' },
      expect.any(Function)
    );
    execFile.mock.lastCall![3](error, output);
    expect(await first).toBe(expected);
    expect(await second).toBe(expected);
    expect(WG_ENV.WG_KIND).toBe(expected);
  }
);
