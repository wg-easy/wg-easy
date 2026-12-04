import { execFile } from 'node:child_process';
import { X509Certificate } from 'node:crypto';
import { once } from 'node:events';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { createServer } from 'node:http';
import { createServer as createTlsServer } from 'node:https';
import type { AddressInfo } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

import { expect, onTestFinished, test } from 'vitest';

const run = promisify(execFile);
const script = fileURLToPath(
  new URL('../../../docker/healthcheck.mjs', import.meta.url)
);

function probe(env: NodeJS.ProcessEnv) {
  return run(process.execPath, [script], { env, timeout: 6000 });
}

async function tempDir() {
  const dir = await mkdtemp(join(tmpdir(), 'wg-health-'));
  onTestFinished(() => rm(dir, { recursive: true, force: true }));
  return dir;
}

async function listen(
  server: ReturnType<typeof createServer> | ReturnType<typeof createTlsServer>,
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
    const server = createServer(() => {});
    await listen(server);
    await expect(
      probe({
        HOST: '127.0.0.1',
        PORT: String((server.address() as AddressInfo).port),
      })
    ).rejects.toMatchObject({ code: 1, killed: false });
  }
);

test('uses the Unix socket, Nuxt base path, and plain HTTP with only a certificate', async () => {
  const socketPath = join(await tempDir(), 'ui.sock');
  const server = createServer((request, response) => {
    response.writeHead(request.url === '/vpn/api/health' ? 204 : 404).end();
  });
  await listen(server, socketPath);
  await probe({
    NITRO_UNIX_SOCKET: socketPath,
    NITRO_PORT: '1',
    NUXT_APP_BASE_URL: '/vpn',
    NITRO_SSL_CERT: 'unused without a key',
  });
});

async function certificate(name: 'issued' | 'self-signed') {
  const key = await readFile(
    new URL(`../fixtures/healthcheck-${name}.pem`, import.meta.url),
    'utf8'
  );
  return { cert: new X509Certificate(key).toString(), key };
}

test('verifies the configured HTTPS certificate over TCP and Unix sockets', async () => {
  const selfSigned = await certificate('self-signed');
  const issued = await certificate('issued');
  const server = (identity: typeof issued) =>
    createTlsServer(identity, (request, response) => {
      response.writeHead(request.url === '/api/health' ? 204 : 404).end();
    });
  const tcp = server(issued);
  const sni: (string | false | null)[] = [];
  tcp.on('secureConnection', (socket) => sni.push(socket.servername));
  await listen(tcp);
  const env = {
    HOST: 'localhost',
    PORT: String((tcp.address() as AddressInfo).port),
    NITRO_SSL_CERT: issued.cert,
    NITRO_SSL_KEY: issued.key,
  };
  await probe(env);
  expect(sni).toEqual(['localhost']);
  // The issuer can authenticate this peer's chain, but is a different server certificate.
  await expect(
    probe({
      ...env,
      NITRO_SSL_CERT: selfSigned.cert,
      NITRO_SSL_KEY: selfSigned.key,
      NODE_TLS_REJECT_UNAUTHORIZED: '0',
    })
  ).rejects.toMatchObject({ code: 1 });

  const socketPath = join(await tempDir(), 'ui.sock');
  await listen(server(selfSigned), socketPath);
  await probe({
    NITRO_UNIX_SOCKET: socketPath,
    NITRO_SSL_CERT: selfSigned.cert,
    NITRO_SSL_KEY: selfSigned.key,
  });
});
