import { execFile, type ExecException } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { unlink, writeFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

import { test as base, type APIRequestContext } from '@playwright/test';

const exec = promisify(execFile);
const composeFile = fileURLToPath(
  new URL('../../../docker-compose.test.yml', import.meta.url)
);

export type App = {
  url: string;
  peers: () => Promise<string[]>;
  publicKey: (privateKey: string) => Promise<string>;
  serverPublicKey: () => Promise<string>;
  restart: () => Promise<string>;
  recreateContainer: () => Promise<string>;
  startProcess: (disableIpv6?: boolean) => Promise<string>;
  startNative: () => Promise<string>;
  stopNative: (signal: 'TERM' | 'KILL') => Promise<string>;
  stopProcess: (signal: 'KILL' | 'TERM') => Promise<void>;
  logs: () => Promise<string>;
  connectClient: (configuration: string, index?: number) => Promise<void>;
  execClient: (args: string[], index?: number) => Promise<string>;
  execServer: (args: string[]) => Promise<string>;
  sqlite: (script: string, ...args: string[]) => Promise<string>;
  volumeCli: (args: string[]) => Promise<string>;
  shell: (script: string) => Promise<string>;
  read: (path: string) => Promise<string>;
  show: (field: string) => Promise<string>;
  pingFromClient: (address: string, index?: number) => Promise<boolean>;
};

export const credentials = {
  username: 'e2e-admin',
  password: 'e2e-only-password-123!',
};

export async function admin(request: APIRequestContext, origin: string) {
  const headers = { Origin: origin };
  const post = (url: string, data?: object) =>
    request.post(url, { headers, data, failOnStatusCode: true });
  const json = async (url: string) =>
    (await request.get(url, { failOnStatusCode: true })).json();
  const create = async (name: string) => {
    const response = await post('/api/client', { name, expiresAt: null });
    return `/api/client/${(await response.json()).clientId}`;
  };
  const download = async (url: string) =>
    (
      await request.get(url + '/configuration', { failOnStatusCode: true })
    ).text();
  await post('/api/auth/password', { ...credentials, remember: false });
  return { headers, post, json, create, download };
}

export const test = base.extend<{
  api: Awaited<ReturnType<typeof admin>>;
  app: App;
  initialized: boolean;
  keepNamespace: boolean;
  native: boolean;
  networkMtu: number;
  strictReversePath: boolean;
  ipv6: boolean;
  disableNewIPv6: boolean;
  backend: 'wg' | 'awg';
  interfaceName: string;
}>({
  strictReversePath: [false, { option: true }],
  keepNamespace: [false, { option: true }],
  native: [false, { option: true }],
  networkMtu: [1500, { option: true }],
  initialized: [true, { option: true }],
  ipv6: [false, { option: true }],
  disableNewIPv6: [false, { option: true }],
  backend: ['wg', { option: true }],
  interfaceName: ['wg0', { option: true }],
  app: [
    async (
      {
        initialized,
        ipv6,
        disableNewIPv6,
        backend,
        interfaceName,
        keepNamespace,
        native,
        networkMtu,
        strictReversePath,
      },
      use,
      testInfo
    ) => {
      const runDir = process.env.E2E_RUN_DIR;
      if (!runDir) {
        throw new Error('Run pnpm test:e2e to manage test containers.');
      }

      const project = `wg-easy-e2e-${randomUUID()}`;
      const profile = native
        ? 'recovery,upgrade'
        : keepNamespace
          ? 'recovery'
          : '';
      const server = profile ? 'wg-easy-recovery' : 'wg-easy';
      function assertRestartable() {
        if (native) {
          throw new Error(
            'Use stopNative() and startNative() to restart the native application.'
          );
        }
      }
      // Fixture teardown can be skipped when startup is interrupted.
      const marker = `${runDir}/${project}`;
      await writeFile(marker, '');
      async function compose(args: string[], input?: string) {
        const command = exec(
          'docker',
          [
            'compose',
            '--env-file',
            '/dev/null',
            '-f',
            composeFile,
            '-p',
            project,
            ...args,
          ],
          {
            env: {
              ...process.env,
              COMPOSE_PROFILES: profile,
              E2E_BACKEND: backend,
              E2E_INTERFACE: interfaceName,
              E2E_NETWORK_MTU: String(networkMtu),
              E2E_RP_FILTER: strictReversePath ? '1' : '0',
              E2E_INITIALIZED: String(initialized),
              E2E_DISABLE_IPV6: String(!ipv6),
              E2E_DISABLE_NEW_IPV6: disableNewIPv6 ? '1' : '0',
            },
            timeout: 120_000,
            maxBuffer: 4 * 1024 * 1024,
          }
        );
        command.child.stdin?.end(input);
        const { stdout, stderr } = await command;
        return (args[0] === 'logs' ? stdout + stderr : stdout).trim();
      }
      const wg = (args: string[], input?: string) =>
        compose(['exec', '-T', server, backend, ...args], input);
      const execClient = (args: string[], index = 1, input?: string) =>
        compose(
          ['exec', '-T', '--index', String(index), 'vpn-client', ...args],
          input
        );
      const getUrl = async () =>
        `http://${await compose(['port', server, '51821'])}`;

      const execServer = (args: string[], input?: string) =>
        compose(['exec', '-T', server, ...args], input);
      const shell = (script: string, input?: string) =>
        execServer(['sh', '-ec', script], input);
      const show = (field: string) => wg(['show', interfaceName, field]);
      const waitForServer = () =>
        compose([
          'up',
          '-d',
          '--no-recreate',
          '--wait',
          '--wait-timeout',
          '90',
          server,
        ]);
      const startProcess = (disableIpv6 = !ipv6) =>
        compose([
          'exec',
          '-T',
          '-d',
          '-e',
          'DISABLE_IPV6=' + String(disableIpv6),
          '-e',
          'DEBUG=VPN:queue',
          server,
          'sh',
          '-ec',
          'echo $$ > /tmp/e2e-node.pid; exec iptables-backend node server/index.mjs >/proc/1/fd/1 2>/proc/1/fd/2',
        ]);
      const startNative = () =>
        compose([
          'up',
          '-d',
          '--no-deps',
          '--pull',
          'never',
          '--wait',
          '--wait-timeout',
          '90',
          'wg-easy-native',
        ]);
      try {
        if (profile) {
          await compose(['up', '-d', server]);
          if (!native) {
            await startProcess();
          }
        }
        await (native ? startNative() : waitForServer());
        await use({
          url: await getUrl(),
          peers: async () => (await show('peers')).split(/\s+/).filter(Boolean),
          publicKey: (privateKey) => wg(['pubkey'], `${privateKey}\n`),
          serverPublicKey: () => show('public-key'),
          execClient,
          execServer,
          // Maintenance can briefly own the SQLite writer. Run these scripts
          // independently of hooks, which must never wait on their caller.
          sqlite: (script, ...args) =>
            execServer([
              'node',
              '-e',
              `const db = new (require("node:sqlite").DatabaseSync)("/etc/wireguard/wg-easy.db", { timeout: 5000 });
               ${script}`,
              '--',
              ...args,
            ]),
          volumeCli: (args) =>
            compose([
              'run',
              '--rm',
              '--no-deps',
              '-T',
              'volume-cli',
              'timeout',
              '-s',
              'KILL',
              '30',
              'cli',
              ...args,
            ]),
          shell,
          read: (path) => execServer(['cat', path]),
          show,
          startProcess,
          startNative,
          stopNative: (signal) =>
            compose(
              signal === 'KILL'
                ? ['kill', 'wg-easy-native']
                : ['stop', '-t', '20', 'wg-easy-native']
            ),
          stopProcess: async (signal) => {
            await execServer([
              'sh',
              '-ec',
              `pid=$(cat /tmp/e2e-node.pid); kill -${signal} "$pid"; while kill -0 "$pid" 2>/dev/null; do sleep 0.1; done`,
            ]);
          },
          logs: () => compose(['logs', '--no-color', server]),
          recreateContainer: async () => {
            assertRestartable();
            await compose(['up', '-d', '--force-recreate', server]);
            if (keepNamespace) {
              await startProcess();
            }
            return getUrl();
          },
          connectClient: async (configuration, index = 1) => {
            await compose([
              'up',
              '-d',
              '--scale',
              `vpn-client=${index}`,
              'vpn-client',
            ]);
            await execClient(
              [
                'sh',
                '-ec',
                `umask 077
cat > /etc/wireguard/wg0.conf
# Initialize resolvconf while preserving Docker's DNS for endpoint lookup.
cp /etc/resolv.conf /tmp/docker-resolv.conf
resolvconf -u
resolvconf -a eth0 < /tmp/docker-resolv.conf
${backend}-quick up wg0`,
              ],
              index,
              configuration
            );
          },
          pingFromClient: async (address, index) => {
            const family = address.includes(':') ? '-6' : '-4';
            try {
              await execClient(
                ['ping', family, '-I', 'wg0', '-c', '1', '-W', '1', address],
                index
              );
              return true;
            } catch (error) {
              if ((error as ExecException).code !== 1) {
                throw error;
              }
              return false;
            }
          },
          restart: async () => {
            assertRestartable();
            await compose(['restart', server]);
            if (keepNamespace) {
              await startProcess();
            }
            await waitForServer();
            // Docker can assign a different ephemeral host port on restart.
            return getUrl();
          },
        });
      } finally {
        try {
          await testInfo.attach('container.log', {
            body: await compose(['logs', '--no-color', '--timestamps']),
            contentType: 'text/plain',
          });
        } finally {
          await compose(['down', '--volumes', '--remove-orphans']);
          await unlink(marker);
        }
      }
    },
    { timeout: 180_000 },
  ],
  api: async ({ app, request }, use) => use(await admin(request, app.url)),
  baseURL: async ({ app }, use) => use(app.url),
});

export { expect } from '@playwright/test';
