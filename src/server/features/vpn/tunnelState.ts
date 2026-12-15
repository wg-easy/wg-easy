import { lifecycleOutcome, type LifecycleOutcome } from './tunnelManager';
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
  | { phase: 'starting' | 'repair' | 'held'; current?: never; next?: never }
  | {
      phase: 'serving';
      current: Serving;
      next: LifecycleOutcome['next'];
      restartRequired: boolean;
    };

export function serving(
  saved: Saved,
  { next, restartRequired }: Pick<LifecycleOutcome, 'next' | 'restartRequired'>
): TunnelState {
  return {
    phase: 'serving',
    next,
    restartRequired,
    current: {
      network: stagedSettings(saved.network),
      settings: { network: saved.network, hooks: saved.hooks },
    },
  };
}

export function requiresStart(state: TunnelState) {
  return !state.current || state.next === 'recover';
}

// Saved-data repair and unfinished address publication are application gates.
// Once a generation is managed, Go selects the work that may run against it.
export function automaticWork(state: TunnelState) {
  return state.next ?? (state.phase === 'starting' ? 'recover' : 'hold');
}

export function afterOutcome(
  state: TunnelState,
  outcome: LifecycleOutcome
): TunnelState {
  if (outcome.next === 'hold') {
    return { phase: 'held' };
  }
  if (!state.current) {
    return state;
  }
  // Staging a CIDR is a SQLite-only edit. Keep its notice tied to the
  // saved fields, even if they change again before another sync.
  return {
    ...state,
    next: outcome.next,
    restartRequired: outcome.restartRequired && !outcome.stagedOnly,
  };
}

export function errorOutcome(error: unknown) {
  return error instanceof Error && 'outcome' in error
    ? lifecycleOutcome.safeParse(error.outcome).data
    : undefined;
}

export function failedTransition(state: TunnelState, error: unknown) {
  const outcome = errorOutcome(error);
  if (outcome) {
    state = afterOutcome(state, outcome);
  }
  return {
    state,
    outcome,
    routing: outcome?.restartCause === 'routing' && state.phase !== 'held',
    message: error instanceof Error ? error.message : String(error),
  };
}
