import type { Saved } from './tunnelSettings';

import type { InterfaceType } from '#db/repositories/interface/types';

export function stagedSettings({
  port,
  device,
  ipv4Cidr,
  ipv6Cidr,
}: InterfaceType) {
  return { port, device, ipv4Cidr, ipv6Cidr };
}

// Keep the serving pools and port with the last usable settings. A live
// save can refresh the hooks without activating a staged network.
type Serving = {
  network: ReturnType<typeof stagedSettings>;
  settings: Pick<Saved, 'network' | 'hooks'>;
};

export type TunnelState =
  | { phase: 'starting' | 'repair' | 'held'; current?: never }
  | {
      phase: 'serving' | 'retained' | 'restored' | 'sync' | 'recovery';
      current: Serving;
    };

export function serving(saved: Saved, phase: 'serving' | 'sync'): TunnelState {
  return {
    phase,
    current: {
      network: stagedSettings(saved.network),
      settings: { network: saved.network, hooks: saved.hooks },
    },
  };
}

export function requiresStart(state: TunnelState) {
  return !state.current || state.phase === 'recovery';
}

// A retained or restored generation needs an explicit restart for staged
// settings. Recovery may still need the old settings to enforce revocations.
export function automaticWork(state: TunnelState) {
  switch (state.phase) {
    case 'starting':
    case 'recovery':
      return 'start';
    case 'sync':
      return 'sync';
    case 'serving':
    case 'retained':
    case 'restored':
    case 'repair':
    case 'held':
      return 'none';
  }
}

export function failedTransition(state: TunnelState, error: unknown) {
  const cause = error instanceof Error ? error : undefined;
  const held = cause && 'status' in cause && cause.status === 503;
  const routing =
    cause && 'routingRestart' in cause && cause.routingRestart === true;
  const sync = cause && 'syncRequired' in cause && cause.syncRequired === true;
  const outcome =
    cause && 'restartOutcome' in cause ? cause.restartOutcome : undefined;
  let next = state;
  if (held) {
    next = { phase: 'held' };
  } else if (state.current) {
    if (sync && state.phase !== 'recovery') {
      next = { phase: 'sync', current: state.current };
    } else if (outcome === 'recovery') {
      next = { phase: 'recovery', current: state.current };
    } else if (
      state.phase !== 'sync' &&
      (outcome === 'restored' || outcome === 'retained')
    ) {
      // A rejected restart cannot confirm a previously pending live sync.
      next = { phase: outcome, current: state.current };
    }
  }
  return {
    state: next,
    routing: !!routing && !held,
    message: cause?.message ?? String(error),
  };
}
