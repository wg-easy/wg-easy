import { execFile } from 'node:child_process';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

import { defineConfig } from 'vitest/config';

// scripts/test-upgrade.sh builds the two historical snapshots before Vitest starts.
const suite = process.env.WG_UPGRADE_DIR ? 'upgrade' : 'unit';

// The Vite server owns one lazy build across all workers in this invocation.
// A worker may exit while other files are still launching fresh managers.
let bin: string | undefined;
let build: Promise<string> | undefined;
async function buildSimulator() {
  // macOS's per-user temp path leaves too little room for the nested
  // simulated host's Unix socket.
  const root = process.platform === 'darwin' ? '/tmp' : tmpdir();
  bin = await mkdtemp(join(root, 'wg-bin-'));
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
      cwd: fileURLToPath(new URL('../tunnel-manager', import.meta.url)),
      timeout: 120_000,
    }
  );
  return `export default ${JSON.stringify(bin)}`;
}

export default defineConfig({
  test: {
    projects: [
      {
        plugins: [
          {
            name: 'simulated-manager',
            resolveId(id) {
              if (id === 'virtual:simulator-bin') {
                return '\0' + id;
              }
            },
            load(id) {
              if (id === '\0virtual:simulator-bin') {
                return (build ??= buildSimulator());
              }
            },
            async closeBundle() {
              if (bin) {
                await rm(bin, { recursive: true, force: true });
              }
            },
          },
        ],
        resolve: {
          alias: {
            '@@': fileURLToPath(new URL('.', import.meta.url)),
            '#server': fileURLToPath(new URL('./server', import.meta.url)),
            '#shared': fileURLToPath(new URL('./shared', import.meta.url)),
            '#db': fileURLToPath(
              new URL('./server/database/', import.meta.url)
            ),
          },
        },
        test: {
          name: suite,
          include: [`test/${suite}/*.{test,spec}.ts`],
          environment: 'node',
        },
      },
    ],
    coverage: {
      enabled: true,
    },
  },
});
