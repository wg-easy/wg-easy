import { vi } from 'vitest';

import * as ipc from '#server/features/vpn/tunnelManager';

export function outcome(
  overrides: Partial<ipc.LifecycleOutcome> = {}
): ipc.LifecycleOutcome {
  return {
    operation: 'prepare',
    generation: 'retained',
    ready: true,
    accessConfirmed: true,
    syncPending: false,
    restartRequired: true,
    inspectionHold: false,
    next: 'routes',
    ...overrides,
  };
}

export const recovered = {
  result: true,
  outcome: outcome({
    operation: 'recover',
    generation: 'absent',
    ready: false,
    next: 'recover',
  }),
} as const;

export function pendingSync(
  confirmed: boolean,
  message = 'Peer sync pending',
  operation: 'apply' | 'access' = 'apply'
) {
  return Object.assign(new Error(message), {
    outcome: outcome({
      operation,
      accessConfirmed: confirmed,
      restartRequired: false,
      syncPending: true,
      next: 'sync',
    }),
  });
}

export function accessAfterTeardown(
  next: 'recover' | 'rebuild',
  syncPending = next === 'rebuild'
) {
  return {
    result: true,
    outcome: outcome({
      operation: 'access',
      generation: 'absent',
      ready: false,
      syncPending,
      next,
    }),
  } as const;
}

export function mockTunnelManager() {
  type Manager = ReturnType<typeof ipc.startTunnelManager>;
  const manager = {
    exited: new Promise<Error | undefined>(() => {}),
    ready: vi.fn<Manager['ready']>().mockResolvedValue(true),
    peerStats: vi.fn<Manager['peerStats']>().mockResolvedValue([]),
    ping: vi.fn<Manager['ping']>().mockResolvedValue('pong'),
    reconcileAccess: vi.fn<Manager['reconcileAccess']>().mockResolvedValue({
      result: true,
      outcome: outcome({ operation: 'access' }),
    }),
    saveHeldConfig: vi.fn<Manager['saveHeldConfig']>().mockResolvedValue(true),
    recover: vi.fn<Manager['recover']>().mockResolvedValue(recovered),
    startedPlan: vi.fn<Manager['startedPlan']>().mockResolvedValue(null),
    startTunnel: vi
      .fn<Manager['startTunnel']>()
      .mockImplementation(async (settings) => ({
        outcome: outcome({
          operation: settings.ticket ? 'activate' : 'start',
          generation: 'started',
          restartRequired: false,
        }),
        addressPlan: settings.addressPlan,
        name: 'wg0',
        kind: settings.kind,
        owned: true,
        up: true,
        mtu: 1420,
        index: 1,
      })),
    applyTunnel: vi.fn<Manager['applyTunnel']>().mockResolvedValue({
      outcome: outcome({ operation: 'apply', restartRequired: false }),
    }),
    recoverServing: vi.fn<Manager['recoverServing']>().mockResolvedValue({
      outcome: outcome({ operation: 'rebuild', generation: 'restored' }),
    }),
    maintainRoutes: vi.fn<Manager['maintainRoutes']>().mockResolvedValue(true),
    prepareReplacement: vi
      .fn<Manager['prepareReplacement']>()
      .mockResolvedValue('warm'),
    checkStart: vi.fn<Manager['checkStart']>().mockResolvedValue('cold'),
    check: vi.fn<Manager['check']>().mockResolvedValue(true),
    close: vi.fn<Manager['close']>().mockResolvedValue(undefined),
  };
  vi.spyOn(ipc, 'startTunnelManager').mockReturnValue(manager);
  return manager;
}
