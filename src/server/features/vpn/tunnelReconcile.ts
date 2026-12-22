import { createError } from 'nuxt/server';

import {
  terminalOutcome,
  type Command,
  type DataResponse,
  type LifecycleOutcome,
  type Manager,
  type ReconcileReply,
  type TerminalOutcome,
} from './tunnelManager';
import type { PeerAccess } from './peerAccess';

type Request = Exclude<ReconcileReply['result'], true>;
type Answer<K extends string> = Extract<DataResponse, Record<K, unknown>>[K];
type Publication = Pick<
  Extract<Request, { kind: 'publish' }>,
  'token' | 'addressPlan' | 'publishedFingerprint'
>;

// Each callback owns one short SQLite transaction. Only publish can commit
// changes. The worker cannot obtain an address plan from a live or grant read.
export type Snapshots = {
  assertOpen(): void;
  cold(): Promise<Answer<'cold'>>;
  replacement(): Promise<Answer<'replacement'>>;
  serving(kind: 'serving' | 'rebuild'): Promise<Answer<'serving'>>;
  held(): Promise<Answer<'serving'>>;
  grants(): Promise<Answer<'grants'>>;
  fingerprint(): Promise<string>;
  publish(plan: Publication): Promise<'committed' | 'stale'>;
};

const invalidSettings = 'Invalid saved tunnel settings.';

// A validation rejection authorizes a fallback grant read. An unavailable
// SQLite database does not establish that the saved settings need repair.
export class InvalidSnapshot extends Error {
  constructor(cause: unknown) {
    super(invalidSettings, { cause });
  }
}

type Proposal = Pick<
  Answer<'cold'>,
  'kind' | 'fingerprint' | 'publishedFingerprint'
>;

async function answer(
  name: string,
  source: Snapshots,
  proposal: Proposal | undefined,
  request: Request,
  outcome: LifecycleOutcome,
  expected: 'start' | 'activate'
): Promise<DataResponse> {
  const { operation } = outcome;
  if ('request' in request) {
    const link = request;
    const addressPlan = proposal?.publishedFingerprint
      ? proposal.fingerprint
      : undefined;
    const { token } = link.request;
    if (
      operation !== expected ||
      outcome.generation !== 'started' ||
      outcome.inspectionHold ||
      outcome.restorePending ||
      outcome.restartRequired ||
      outcome.next !== (outcome.syncPending ? 'sync' : 'routes') ||
      !outcome.ready ||
      !outcome.accessConfirmed ||
      !proposal ||
      link.addressPlan !== addressPlan ||
      (link.request.kind === 'publish'
        ? operation !== 'activate' || link.request.addressPlan !== addressPlan
        : !!addressPlan) ||
      link.name !== name ||
      link.kind !== proposal.kind ||
      !link.owned ||
      !link.up
    ) {
      throw createError({
        status: 409,
        message: 'Could not verify the newly started tunnel.',
      });
    }
    if (link.request.kind === 'confirm') {
      return { token, operation, snapshot: await source.fingerprint() };
    }
    return {
      token,
      operation,
      publication: {
        addressPlan: link.request.addressPlan,
        status: await source.publish(link.request),
      },
    };
  }
  const { token, kind } = request;
  switch (kind) {
    case 'publish':
      if (
        proposal ||
        operation !== 'recover' ||
        outcome.inspectionHold ||
        outcome.next !== 'recover' ||
        outcome.ready ||
        outcome.accessConfirmed ||
        (outcome.generation !== 'unknown' && outcome.generation !== 'retained')
      ) {
        throw createError({
          status: 409,
          message: 'Could not verify the recovered allocation.',
        });
      }
      return {
        token,
        operation,
        publication: {
          addressPlan: request.addressPlan,
          status: await source.publish(request),
        },
      };
    case 'snapshot':
      return {
        token,
        operation: 'activate',
        snapshot: await source.fingerprint(),
      };
    case 'grants':
      return { token, grants: await source.grants() };
    case 'held':
      return { token, serving: await source.held() };
    case 'serving':
    case 'rebuild':
      return { token, serving: await source.serving(kind) };
    case 'cold':
      return { token, cold: await source.cold() };
    case 'replacement':
      return { token, replacement: await source.replacement() };
  }
}

function failedAnswer(
  request: Request,
  operation: 'start' | 'activate',
  invalid: boolean
): Extract<DataResponse, { failure: string }> {
  if ('request' in request || request.kind === 'publish') {
    const started = 'request' in request;
    return {
      token: started ? request.request.token : request.token,
      operation: started ? operation : 'recover',
      failure: 'Could not confirm the saved client addresses.',
    };
  }
  const { token, kind } = request;
  if (kind === 'snapshot') {
    return {
      token,
      operation: 'activate',
      failure: 'Could not read the saved tunnel snapshot.',
    };
  }
  if (kind === 'grants') {
    return { token, failure: 'Could not read current tunnel grants.' };
  }
  return {
    token,
    invalid,
    failure: invalid
      ? invalidSettings
      : 'Could not read the saved tunnel settings.',
  };
}

type Completion =
  | { outcome: TerminalOutcome; error?: never }
  | { outcome?: TerminalOutcome; error: Error };

// Only this adapter sees a continuation. A missing terminal report means the
// session was interrupted. In particular it cannot prove removal or rollback.
export async function reconcileTunnel(
  manager: Pick<Manager, 'exchange'>,
  name: string,
  command: Exclude<Command, { resume: unknown }>,
  source: Snapshots,
  access: Pick<ReturnType<PeerAccess['begin']>, 'sent'>
): Promise<Completion> {
  let proposal: Proposal | undefined;
  let localFailure: { cause: unknown; message: string } | undefined;
  let next: Command = command;
  try {
    for (;;) {
      const { result, outcome } = await manager.exchange(name, next);
      if (result === true) {
        return { outcome: terminalOutcome.parse(outcome) };
      }
      // A prepared startup must answer the snapshot before activation.
      // Even a negative reply must use our operation, never an untrusted echo.
      const expected =
        'resume' in next && 'snapshot' in next.resume ? 'activate' : 'start';
      let resume: DataResponse;
      try {
        resume = await answer(
          name,
          source,
          proposal,
          result,
          outcome,
          expected
        );
      } catch (error) {
        source.assertOpen();
        const invalid = error instanceof InvalidSnapshot;
        resume = failedAnswer(result, expected, invalid);
        if ('request' in result || !['grants', 'held'].includes(result.kind)) {
          localFailure = {
            cause: invalid ? error.cause : error,
            message: resume.failure,
          };
        }
      }
      source.assertOpen();
      if ('cold' in resume) {
        proposal = resume.cold;
      } else if ('replacement' in resume) {
        proposal = resume.replacement;
      }
      if ('kind' in result && result.kind !== 'held') {
        access.sent(resume);
      }
      next = { intent: command.intent, resume };
    }
  } catch (cause) {
    const outcome =
      cause instanceof Error && 'outcome' in cause
        ? terminalOutcome.safeParse(cause.outcome).data
        : undefined;
    // Keep the validation status, but include any subsequent failure applying
    // fallback grants. A successful restriction adds no diagnostic.
    const error = cause instanceof Error ? cause : new Error(String(cause));
    if (localFailure?.cause instanceof Error) {
      const { cause: local, message } = localFailure;
      if (error.message.startsWith(message + '\n')) {
        local.message += error.message.slice(message.length);
      } else if (!outcome && error.message !== message) {
        local.message += '\n' + error.message;
      }
      return { outcome, error: Object.assign(local, { outcome }) };
    }
    return { outcome, error };
  }
}
