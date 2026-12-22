import { execFile } from 'node:child_process';
import {
  lstat,
  mkdtemp,
  rm,
  writeFile,
  readFile,
  unlink,
} from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

import { afterAll, beforeAll, expect, onTestFinished, vi } from 'vitest';

import type { Driver } from './lifecycleModel';

import { getDatabaseIfReady } from '#db';
import * as lifecycle from '#server/features/vpn/lifecycle';

// Use the application's normal child process and JSON transport. Only the
// test binary sees a simulated link, WireGuard device and UDP bindings.
let bin: string;
const build = new AbortController();
beforeAll(async () => {
  bin = await mkdtemp(join(tmpdir(), 'wg-bin-'));
  await promisify(execFile)(
    'go',
    [
      'build',
      '-tags=simhost',
      '-o',
      join(bin, 'tunnel-manager'),
      './cmd/simhost',
    ],
    {
      signal: build.signal,
      cwd: fileURLToPath(new URL('../../../tunnel-manager', import.meta.url)),
    }
  );
}, 120_000);

afterAll(async () => {
  build.abort();
  vi.unstubAllEnvs();
  await rm(bin, { recursive: true, force: true });
});

export function ignoreMissing(error: NodeJS.ErrnoException) {
  if (error.code !== 'ENOENT') {
    throw error;
  }
}

export async function simulatedManager(backend = 'kernel') {
  const dir = await mkdtemp(join(tmpdir(), 'wg-host-'));
  if (!process.env.PATH?.startsWith(bin + ':')) {
    vi.stubEnv('PATH', bin + ':' + process.env.PATH);
  }
  vi.stubEnv('WG_TEST_HOST', dir);
  const control = (name: string, value = '') =>
    writeFile(join(dir, name), value);
  onTestFinished(async () => {
    try {
      if (getDatabaseIfReady()) {
        await lifecycle.stop();
      }
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });
  await control('driver', backend);
  await control('executable', 'daemon');
  const readDevice = async (up = true) => {
    const link = JSON.parse(await readFile(join(dir, 'link.json'), 'utf8'));
    expect(link.Up).toBe(up);
    const generation: Driver['original'] = {
      namespace: link.Namespace,
      index: link.Index,
      linkGroup: link.Group,
      protocol: link.Protocol,
    };
    const peers: string[] = [];
    for (const peer of link.Device.Peers ?? []) {
      const key = Buffer.from(peer.PublicKey).toString('base64');
      const prefixes: string[] = [];
      for (const { IP, Mask } of peer.AllowedIPs) {
        const bits = Array.from(Buffer.from(Mask, 'base64'), (byte) =>
          byte.toString(2).padStart(8, '0')
        ).join('');
        expect(bits).toMatch(/^1*0*$/);
        prefixes.push(IP + '/' + bits.replace(/0+$/, '').length);
      }
      peers.push([key, ...prefixes.sort()].join(' '));
    }
    const endpoint = link.Device.Peers?.[0]?.Endpoint;
    return {
      generation,
      peers,
      gateways: (link.Addresses ?? []).sort() as string[],
      port: Number(link.Device.ListenPort),
      mtu: Number(link.MTU),
      ...(link.Protocol === 'amneziawg'
        ? { padding: Number(link.Device.S4) }
        : {}),
      ...(endpoint ? { endpoint: endpoint.IP + ':' + endpoint.Port } : {}),
    };
  };
  const live = async (up = true) => {
    const { generation, peers, port } = await readDevice(up);
    return { generation, peers, port };
  };
  // Only an absent link record establishes absence. An unreadable record
  // or a failed assertion must remain a failed observation.
  const observeDevice = async (up = true) => {
    const present = await lstat(join(dir, 'link.json')).catch(ignoreMissing);
    return present
      ? readDevice(up)
      : { generation: null, port: null, peers: [], gateways: [] };
  };
  async function crashBeforeReply(
    pattern: string,
    trigger: () => Promise<unknown> = () =>
      expect(lifecycle.restart()).rejects.toThrow('Tunnel manager')
  ) {
    await control('crash-before-reply', pattern);
    // The failed request and the child exit can arrive in either order.
    // Wait for both without polling or advancing the reconnect timer.
    const exited = Promise.withResolvers<Error>();
    const log = vi
      .spyOn(console, 'error')
      .mockImplementation((message, error) => {
        if (
          error instanceof Error &&
          String(message).includes('Tunnel manager exited')
        ) {
          exited.resolve(error);
        }
      });
    // Keep a real watchdog for a stuck trigger while reconnect is frozen.
    const deadline = Promise.withResolvers<never>();
    const timer = setTimeout(
      () => deadline.reject(new Error('Crash probe timed out')),
      3000
    );
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      await Promise.race([
        Promise.all([trigger(), exited.promise]),
        deadline.promise,
      ]);
      await expect(
        readFile(join(dir, 'crash-before-reply'))
      ).rejects.toMatchObject({
        code: 'ENOENT',
      });
    } finally {
      vi.useRealTimers();
      clearTimeout(timer);
      log.mockRestore();
    }
  }
  async function interruptStats() {
    // Interrupt a read without EOF cleanup. The kernel link survives.
    await crashBeforeReply('"id":', () =>
      expect(lifecycle.peerStats('wg0')).rejects.toThrow('Tunnel manager')
    );
    if (backend === 'userspace') {
      // Linux closes the last TUN descriptor on daemon exit.
      const { generation } = await readDevice();
      await unlink(join(dir, 'link.json'));
      return generation;
    }
  }
  return {
    dir,
    control,
    live,
    readDevice,
    observeDevice,
    crashBeforeReply,
    interruptStats,
  };
}
