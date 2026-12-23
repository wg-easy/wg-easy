import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: './test/e2e',
  // Every test has a private Compose project, including recovery cases.
  fullyParallel: true,
  workers: 1,
  forbidOnly: !!process.env.CI,
  timeout: 60_000,
  expect: { timeout: 10_000 },
  reporter: [['list'], ['html', { open: 'never' }]],
  use: {
    locale: 'en-US',
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },
});
