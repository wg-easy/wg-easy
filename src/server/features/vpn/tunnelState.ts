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
  | { phase: 'starting' | 'repair' | 'held'; current?: never }
  | {
      phase: 'serving';
      current: Serving;
      ready: boolean;
      restartRequired: boolean;
    };

export function serving(
  saved: Saved,
  {
    ready,
    restartRequired,
  }: Pick<LifecycleOutcome, 'ready' | 'restartRequired'>
): TunnelState {
  return {
    phase: 'serving',
    ready,
    restartRequired,
    current: {
      network: stagedSettings(saved.network),
      settings: { network: saved.network, hooks: saved.hooks },
    },
  };
}

export function afterOutcome(
  state: TunnelState,
  outcome: LifecycleOutcome
): TunnelState {
  if (outcome.inspectionHold) {
    return { phase: 'held' };
  }
  if (!state.current) {
    return state;
  }
  // Staging a CIDR is a SQLite-only edit. Keep its notice tied to the
  // saved fields, even if they change again before another sync.
  return {
    ...state,
    ready: outcome.ready,
    restartRequired:
      !outcome.ready || (outcome.restartRequired && !outcome.stagedOnly),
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
