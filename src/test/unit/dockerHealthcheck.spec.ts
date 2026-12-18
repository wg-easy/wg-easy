import { execFile } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp, rm } from 'node:fs/promises';
import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

import { expect, onTestFinished, test } from 'vitest';

const run = promisify(execFile);
const script = fileURLToPath(
  new URL('../../../docker/healthcheck.mjs', import.meta.url)
);

function probe(env: NodeJS.ProcessEnv) {
  // Both Docker images kill a probe that outlives this deadline.
  return run(process.execPath, [script], { env, timeout: 5000 });
}

async function tempDir() {
  // A long TMPDIR can exceed sockaddr_un.sun_path on macOS and Linux.
  const dir = await mkdtemp('/tmp/wg-health-');
  onTestFinished(() => rm(dir, { recursive: true, force: true }));
  return dir;
}

async function listen(
  server: ReturnType<typeof createServer>,
  socketPath?: string
) {
  onTestFinished(() => server[Symbol.asyncDispose]());
  server.listen(
    socketPath ? { path: socketPath } : { port: 0, host: '127.0.0.1' }
  );
  await once(server, 'listening');
}

test('probes the Nitro TCP listener and mounted route, requiring a 204', async () => {
  let status = 204;
  const paths: (string | undefined)[] = [];
  const server = createServer((request, response) => {
    paths.push(request.url);
    if (request.url === '/healthy') {
      response.writeHead(204).end();
      return;
    }
    if (status === 302) {
      response.setHeader('Location', '/healthy');
    }
    response.writeHead(status).end();
  });
  await listen(server);
  const env = {
    HOST: '192.0.2.1',
    PORT: '1',
    NITRO_HOST: '0.0.0.0',
    NITRO_PORT: String((server.address() as AddressInfo).port),
    NUXT_APP_BASE_URL: '/other',
    NITRO_APP_BASE_URL: '/vpn/admin/',
  };
  await probe(env);
  for (status of [200, 302, 503]) {
    await expect(probe(env)).rejects.toMatchObject({ code: 1 });
  }
  expect(paths).toEqual(Array(4).fill('/vpn/admin/api/health'));
});

test(
  'times out a listener that never replies',
  { timeout: 10_000 },
  async () => {
    const paths: (string | undefined)[] = [];
    const server = createServer((request) => {
      paths.push(request.url);
    });
    await listen(server);
    const started = performance.now();
    await expect(
      probe({
        HOST: '127.0.0.1',
        PORT: String((server.address() as AddressInfo).port),
      })
    ).rejects.toMatchObject({ code: 1, killed: false });
    expect(paths).toEqual(['/api/health']);
    expect(performance.now() - started).toBeGreaterThanOrEqual(3800);
  }
);

test('uses the HTTP Unix socket and Nuxt base path', async () => {
  const socketPath = join(await tempDir(), 'ui.sock');
  const server = createServer((request, response) => {
    response.writeHead(request.url === '/vpn/api/health' ? 204 : 404).end();
  });
  await listen(server, socketPath);
  await probe({
    NITRO_UNIX_SOCKET: socketPath,
    NITRO_PORT: '1',
    NUXT_APP_BASE_URL: '/vpn',
  });
});
