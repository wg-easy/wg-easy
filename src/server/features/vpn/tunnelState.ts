import type { TerminalOutcome } from './tunnelManager';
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
      syncPending: boolean;
      restartRequired: boolean;
    };

// A report names the snapshot the manager actually accepted. A staged live
// save can refresh the template cache without changing the serving pools.
export function afterOutcome(
  previous: TunnelState,
  { ready, restartRequired, stagedOnly, next, terminal }: TerminalOutcome,
  candidate?: Saved
): TunnelState {
  const { state, network } = terminal;
  switch (state) {
    case 'repair':
    case 'held':
    case 'starting':
      return { phase: state };
    case 'unpublished':
      return { phase: 'starting' };
  }
  const settings =
    state === 'previous' ? previous.current?.settings : candidate;
  const active =
    network ?? (state !== 'published' && previous.current?.network);
  if (!active || !settings) {
    // An interrupted session cannot substitute saved fields for a missing
    // serving baseline or use a proposal as evidence of publication.
    return { phase: 'starting' };
  }
  return {
    phase: 'serving',
    ready,
    syncPending: next === 'sync',
    // A guarded link can resume on the next live sync. Keep independent
    // restart requirements, including a completed PreDown hook.
    restartRequired:
      (!ready && next !== 'sync') || (restartRequired && !stagedOnly),
    current: {
      network: active,
      settings: { network: settings.network, hooks: settings.hooks },
    },
  };
}
