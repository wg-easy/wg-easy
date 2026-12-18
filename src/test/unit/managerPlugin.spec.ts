import { expect, test, vi } from 'vitest';

const { connect, release, stop } = vi.hoisted(() => ({
  connect: vi.fn(),
  release: vi.fn(),
  stop: vi.fn(),
}));

vi.mock('nitropack/runtime', () => ({
  defineNitroPlugin: (plugin: unknown) => plugin,
}));
vi.mock('nitropack/runtime/internal/shutdown', () => ({
  getGracefulShutdownConfig: () => ({ disabled: true }),
}));
vi.mock('#server/utils/config', () => ({
  RELEASE: 'test',
  OLD_ENV: {},
  WG_ENV: { WG_INTERFACE: 'wg0', WG_KIND: 'wireguard' },
  WG_INITIAL_ENV: {},
  resolveTunnelKind: async () => 'wireguard',
}));
vi.mock('#server/utils/serverLock', () => ({
  lockServerVolume: () => release,
}));
vi.mock('#db/sqlite', () => ({ connect }));
vi.mock('#server/features/vpn/lifecycle', () => ({ stop }));
vi.mock('#server/features/setup', () => ({}));

test('failed SQLite startup reports the migration error once and leaves a safe close hook', async () => {
  const { default: plugin } = await import('#server/plugins/manager');
  const migration = new Error('Migration failed');
  const hook = vi.fn();
  connect.mockRejectedValueOnce(migration);
  const app = { hooks: { hook } } as unknown as Parameters<typeof plugin>[0];
  await expect(plugin(app)).rejects.toBe(migration);
  expect(hook).toHaveBeenCalledWith('close', expect.any(Function));
  await expect(hook.mock.lastCall![1]()).resolves.toBeUndefined();
  expect(release).toHaveBeenCalledOnce();
  expect(stop).not.toHaveBeenCalled();
});
