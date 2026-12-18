import { fileURLToPath } from 'node:url';

import { defineConfig } from 'vitest/config';

// scripts/test-upgrade.sh builds the two historical snapshots before Vitest starts.
const suite = process.env.WG_UPGRADE_DIR ? 'upgrade' : 'unit';

export default defineConfig({
  test: {
    projects: [
      {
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
