import type { TerminalOutcome } from './tunnelManager';
import { activeClients, type Saved } from './tunnelSettings';

import type { InterfaceType } from '#db/repositories/interface/types';
import { WG_ENV } from '#server/utils/config';

export const pendingRemoval = 'Change saved. Live access removal is pending.';

type Network = NonNullable<TerminalOutcome['terminal']['network']>;
type Serving = {
  network: Network;
  settings: Pick<Saved, 'network' | 'hooks'>;
};

const fields = ['port', 'device', 'ipv4Cidr', 'ipv6Cidr'] as const;

function changes(active: Network, saved: Partial<Network>) {
  return fields.filter(
    (field) => saved[field] !== undefined && active[field] !== saved[field]
  );
}

// A gateway handoff within one family and table is a live change.
function gatewayProposal({ clients, network }: Saved) {
  const routes = activeClients(clients, Date.now()).flatMap(
    (client) => client.serverAllowedIps
  );
  const ipv4 = routes.some((ip) => ip.endsWith('/0') && !ip.includes(':'));
  const ipv6 =
    !WG_ENV.DISABLE_IPV6 &&
    routes.some((ip) => ip.endsWith('/0') && ip.includes(':'));
  return `${network.routingTable}/${ipv4}/${ipv6}`;
}

// A staged live save can refresh the template cache without changing the
// serving pools. Never substitute saved settings for a missing baseline.
function serving(
  previous: Serving | undefined,
  { state, network }: TerminalOutcome['terminal'],
  candidate?: Saved
): Serving | undefined {
  if (state === 'previous') {
    return previous;
  }
  if ((state === 'published' || state === 'updated') && network && candidate) {
    return {
      network,
      settings: { network: candidate.network, hooks: candidate.hooks },
    };
  }
}

// Keep diagnostics with the work they describe. A rejected proposal can
// temporarily take precedence over a failure on the serving network.
export class TunnelState {
  phase: 'starting' | 'repair' | 'held' | 'serving' = 'starting';
  current?: Serving;
  ready = false;
  private outcome?: TerminalOutcome;
  private startupFailure?: string;
  private rejection?: {
    kind: Exclude<
      TerminalOutcome['terminal']['rejection'],
      'serving' | undefined
    >;
    settings: Network;
    gateway?: string;
    message: string;
  };
  private routingFailure?: string;
  private syncFailure?: string;
  private interruption?: string;
  private routeMaintenanceError?: string;

  committed(saved: Saved | { network: Partial<Network> }, problems?: string[]) {
    if (
      this.rejection &&
      (changes(this.rejection.settings, saved.network).length ||
        (this.rejection.kind === 'routing' &&
          'clients' in saved &&
          this.rejection.gateway !== gatewayProposal(saved)))
    ) {
      this.rejection = undefined;
    }
    if (problems && this.phase !== 'held') {
      this.startupFailure = problems.join('. ');
    }
  }

  disconnected(error?: Error) {
    this.phase = 'starting';
    this.current = undefined;
    this.ready = false;
    this.outcome = undefined;
    this.startupFailure = error?.message ?? 'Tunnel manager exited';
    this.rejection = this.routingFailure = undefined;
  }

  interrupted(step: 'exchange' | 'record', error: Error) {
    if (step === 'exchange') {
      this.ready = false;
    }
    this.interruption = error.message;
  }

  accept(
    outcome: TerminalOutcome,
    candidate: Saved | undefined,
    error?: Error
  ) {
    const { terminal, restartCause } = outcome;
    const { scope, state, rejection, pendingRoutes } = terminal;
    const held = this.phase === 'held';
    this.current = serving(this.current, terminal, candidate);
    this.phase = this.current
      ? 'serving'
      : state === 'repair' || state === 'held'
        ? state
        : 'starting';
    this.ready = !!this.current && outcome.ready;
    this.outcome = outcome;
    this.interruption = undefined;
    // Neither inspection nor saved-data repair retries the old live update.
    // Pending withdrawals are tracked separately and still need verification.
    if (state === 'held' || state === 'repair') {
      this.syncFailure = this.routeMaintenanceError = undefined;
    }
    if (scope === 'idle') {
      return;
    }
    if (scope === 'routes') {
      this.routeMaintenanceError = error?.message;
      return;
    }
    if (state === 'held') {
      // A retry can add an access error without changing the inspection hold.
      if (!held || scope !== 'access') {
        this.startupFailure = error?.message;
      }
      this.rejection = this.routingFailure = undefined;
      return;
    }
    if (state === 'published') {
      this.startupFailure = this.rejection = this.routingFailure = undefined;
    }
    if (error && scope === 'startup') {
      if (rejection && rejection !== 'serving' && candidate) {
        this.rejection = {
          kind: rejection,
          settings: candidate.network,
          gateway:
            rejection === 'routing' ? gatewayProposal(candidate) : undefined,
          message: error.message,
        };
      } else {
        this.rejection = this.routingFailure = undefined;
        this.startupFailure = error.message;
      }
      return;
    }
    if (scope === 'live' || scope === 'access') {
      if (candidate) {
        this.committed(candidate);
      }
      const { pending = [] } = terminal;
      if (error && restartCause === 'routing') {
        this.routingFailure = error.message;
      } else if (state === 'updated' || !pending.includes('routing')) {
        this.routingFailure = undefined;
      }
      if (
        this.rejection &&
        this.rejection.kind !== 'network' &&
        !pending.includes(this.rejection.kind)
      ) {
        this.rejection = undefined;
      }
    }
    if (error || pendingRoutes) {
      this.syncFailure = error?.message ?? pendingRoutes;
    } else if (
      (state === 'updated' || state === 'published') &&
      !outcome.syncPending
    ) {
      this.syncFailure = undefined;
      this.routeMaintenanceError = undefined;
    }
  }

  static status(
    saved: InterfaceType,
    state?: TunnelState,
    removalPending = false
  ) {
    const pendingFields = state?.current
      ? changes(state.current.network, saved)
      : [];
    const outcome = state?.outcome;
    const rejection = state?.rejection;
    const proposal =
      rejection && !changes(rejection.settings, saved).length
        ? rejection
        : undefined;
    const routingRestartReason =
      state?.routingFailure ??
      (proposal?.kind === 'routing' ? proposal.message : undefined);
    const restartReason =
      routingRestartReason ??
      proposal?.message ??
      state?.startupFailure ??
      outcome?.terminal.restartReason;
    const syncReason = state?.syncFailure ?? state?.interruption;
    return {
      pendingFields,
      restartRequired:
        !!restartReason ||
        pendingFields.length > 0 ||
        (!!state && !state.current) ||
        (!!outcome?.restartRequired && !outcome.stagedOnly),
      restartReason,
      routingRestartReason,
      syncPending: !!state?.current && outcome?.next === 'sync',
      syncReason: removalPending
        ? [pendingRemoval, syncReason].filter(Boolean).join(' ')
        : (syncReason ?? state?.routeMaintenanceError),
    };
  }
}
