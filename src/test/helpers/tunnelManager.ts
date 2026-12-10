import { vi } from 'vitest';

import * as ipc from '#server/features/vpn/tunnelManager';

export function mockTunnelManager() {
  type Manager = ReturnType<typeof ipc.startTunnelManager>;
  const manager = {
    exited: new Promise<Error | undefined>(() => {}),
    ready: vi.fn<Manager['ready']>().mockResolvedValue(true),
    peerStats: vi.fn<Manager['peerStats']>().mockResolvedValue([]),
    ping: vi.fn<Manager['ping']>().mockResolvedValue('pong'),
    reconcileAccess: vi
      .fn<Manager['reconcileAccess']>()
      .mockResolvedValue(true),
    saveHeldConfig: vi.fn<Manager['saveHeldConfig']>().mockResolvedValue(true),
    recover: vi.fn<Manager['recover']>().mockResolvedValue(true),
    startTunnel: vi.fn<Manager['startTunnel']>().mockResolvedValue({
      name: 'wg0',
      kind: 'wireguard',
      owned: true,
      up: true,
      mtu: 1420,
      index: 1,
    }),
    applyTunnel: vi.fn<Manager['applyTunnel']>().mockResolvedValue(true),
    maintainRoutes: vi.fn<Manager['maintainRoutes']>().mockResolvedValue(true),
    prepareRestart: vi.fn<Manager['prepareRestart']>().mockResolvedValue({}),
    checkStart: vi.fn<Manager['checkStart']>().mockResolvedValue(true),
    check: vi.fn<Manager['check']>().mockResolvedValue(true),
    close: vi.fn<Manager['close']>().mockResolvedValue(undefined),
  };
  vi.spyOn(ipc, 'startTunnelManager').mockReturnValue(manager);
  return manager;
}
