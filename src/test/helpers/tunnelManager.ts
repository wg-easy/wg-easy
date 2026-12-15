import { onTestFinished, vi } from 'vitest';

import { simulatedManager } from './simulatedManager';

import { getDatabase } from '#db';
import * as ipc from '#server/features/vpn/tunnelManager';

type Answer<K extends string> = Extract<
  ipc.DataResponse,
  Record<K, unknown>
>[K];
type Begin = Exclude<ipc.Command, { resume: unknown }>;

// Observe the application's data at its actual IPC boundary. Only Go issues
// requests, tracks pending attempts and chooses the next lifecycle operation.
export async function recordManager() {
  const host = await simulatedManager();
  // The SQL fixture installs real iptables shell commands. These tests run
  // on a simulated device and opt in to harmless hooks where needed.
  await getDatabase().hooks.update({
    preUp: '',
    postUp: '',
    preDown: '',
    postDown: '',
  });
  const sent = vi.fn<(command: ipc.Command) => void>();
  const begin = vi.fn<(command: Begin) => void>();
  const cold = vi.fn<(value: Answer<'cold'> & { name: string }) => void>();
  const replacement =
    vi.fn<(value: Answer<'replacement'> & { name: string }) => void>();
  const serving =
    vi.fn<(value: Answer<'serving'> & { name: string }) => void>();
  const grants = vi.fn<(value: Answer<'grants'> & { name: string }) => void>();
  const check = vi.fn<ipc.Manager['check']>().mockResolvedValue(true);
  const peerStats = vi.fn<ipc.Manager['peerStats']>().mockResolvedValue([]);
  const ready = vi.fn<ipc.Manager['ready']>();
  const close = vi.fn<ipc.Manager['close']>();
  // Boundary tests can delay or corrupt a real reply before the caller
  // sees it, without scripting the worker's subsequent decisions.
  const reply =
    vi.fn<
      (response: ipc.ReconcileReply, command: ipc.Command) => Promise<void>
    >();
  const servingReply = vi.fn<(response: ipc.ReconcileReply) => Promise<void>>();
  const start = ipc.startTunnelManager;
  const launch = vi
    .spyOn(ipc, 'startTunnelManager')
    .mockImplementation((executable) => {
      const child = start(executable);
      ready.mockImplementation(child.ready);
      close.mockImplementation(child.close);
      return {
        ...child,
        check,
        peerStats,
        ready,
        close,
        async reconcile(name, command) {
          sent(command);
          if ('resume' in command) {
            const data = command.resume;
            if ('cold' in data) {
              cold({ name, ...data.cold });
            }
            if ('replacement' in data) {
              replacement({ name, ...data.replacement });
            }
            if ('serving' in data) {
              serving({ name, ...data.serving });
            }
            if ('grants' in data) {
              grants({ name, ...data.grants });
            }
          } else {
            begin(command);
          }
          const response = await child.reconcile(name, command);
          if ('resume' in command && 'serving' in command.resume) {
            await servingReply(response);
          }
          await reply(response, command);
          return response;
        },
      };
    });
  onTestFinished(() => launch.mockRestore());
  return {
    ...host,
    sent,
    begin,
    cold,
    replacement,
    serving,
    grants,
    check,
    peerStats,
    ready,
    close,
    reply,
    servingReply,
  };
}
