import { text } from 'node:stream/consumers';

import { waitForHydration } from '@nuxt/test-utils/e2e';
import type { Locator, Page, Request } from '@playwright/test';

import { credentials, expect } from './fixtures';

// Parallel Compose projects can change the runner's network while Chromium
// fetches a Nuxt script. Navigation still succeeds, but hydration cannot run.
async function loadPage(page: Page, navigate: () => Promise<unknown>) {
  let interrupted = false;
  const failed = (request: Request) => {
    if (
      request.resourceType() === 'script' &&
      request.method() === 'GET' &&
      request.failure()?.errorText === 'net::ERR_NETWORK_CHANGED' &&
      request.url().startsWith(`${new URL(page.url()).origin}/_nuxt/`)
    ) {
      interrupted = true;
    }
  };
  page.on('requestfailed', failed);
  try {
    await navigate();
  } finally {
    page.off('requestfailed', failed);
  }
  if (interrupted) {
    await page.reload();
  }
  await waitForHydration(page, page.url(), 'hydration');
}

export function goto(page: Page, url: string) {
  return loadPage(page, () => page.goto(url));
}

export function reload(page: Page) {
  return loadPage(page, () => page.reload());
}

export async function login(page: Page, url = '/login') {
  await goto(page, url);
  await page.getByLabel('Username', { exact: true }).fill(credentials.username);
  await page.getByLabel('Password', { exact: true }).fill(credentials.password);
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(
    page.getByRole('heading', { name: 'Clients', exact: true })
  ).toBeVisible();
}

export function clientCard(page: Page, name: string) {
  return page.getByRole('article').filter({
    has: page.getByRole('link', { name, exact: true }),
  });
}

export async function createClient(
  page: Page,
  name: string,
  publicKey?: string
) {
  // Repeated create controls and their nested button roles perform the same action.
  await page
    .getByRole('button', { name: 'New Client', exact: true })
    .first()
    .click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Name', { exact: true }).fill(name);
  if (publicKey) {
    const keyField = dialog.getByLabel('Public Key', { exact: true });
    await expect(keyField).toBeHidden();
    await dialog.getByRole('button', { name: 'Advanced', exact: true }).click();
    await keyField.fill(publicKey);
  }
  await dialog
    .getByRole('button', { name: 'Create Client', exact: true })
    .click();
  const card = clientCard(page, name);
  await expect(card).toBeVisible();
  return card;
}

export async function downloadConfiguration(page: Page, card: Locator) {
  const downloading = page.waitForEvent('download');
  await card.getByRole('link', { name: 'Download Configuration' }).click();
  const download = await downloading;
  expect(await download.failure()).toBeNull();
  return {
    filename: download.suggestedFilename(),
    contents: await text(await download.createReadStream()),
  };
}
