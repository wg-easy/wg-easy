import { expect, test } from './fixtures';
import { clientCard, login, reload } from './helpers';

test.use({ timezoneId: 'America/New_York' });

for (const { scenario, legacy, cardTime, displayed, edited } of [
  {
    scenario: 'in the browser timezone',
    legacy: '2038-01-15T12:00:00',
    cardTime: /07:00\sAM/,
    displayed: '2038-01-15T07:00',
    edited: '2038-01-15T07:01',
  },
  {
    scenario: 'during the second occurrence of a repeated hour',
    legacy: '2038-11-07T06:30:00',
    cardTime: /01:30\sAM/,
    displayed: '2038-11-07T01:30',
    edited: '2038-11-07T01:31',
  },
]) {
  test(`displays and edits a legacy expiry ${scenario}`, async ({
    api,
    app,
    page,
  }) => {
    const name = 'Legacy expiry';
    const url = await api.create(name);
    const id = url.split('/').at(-1)!;
    await app.execServer([
      'node',
      '-e',
      `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
     db.prepare('UPDATE clients_table SET expires_at = ? WHERE id = ?').run(...process.argv.slice(1));`,
      legacy,
      id,
    ]);
    // Login mounts a fresh client card in the browser. The packaged server uses UTC.
    await login(page);
    const card = clientCard(page, name);
    await expect
      .soft(card.locator('time'))
      .toHaveAttribute('datetime', legacy + '.000Z');
    await expect.soft(card.locator('time')).toContainText(cardTime);
    await card.getByRole('link', { name, exact: true }).click();
    const expiry = page.locator('#expiresAt');
    await expect.soft(expiry).toHaveValue(displayed);
    const renamed = 'Renamed client';
    await page.getByLabel('Name', { exact: true }).fill(renamed);
    await page.getByRole('button', { name: 'Save', exact: true }).click();
    const link = page.getByRole('link', { name: renamed, exact: true });
    await expect(link).toBeVisible();
    expect((await api.json(url)).expiresAt).toBe(legacy);

    await link.click();
    await expect(page).toHaveURL(app.url + '/clients/' + id);
    await reload(page);
    await expect.soft(expiry).toHaveValue(displayed);
    await expiry.fill(edited);
    await page.getByRole('button', { name: 'Save', exact: true }).click();
    await expect(link).toBeVisible();
    const oneMinuteLater = new Date(Date.parse(legacy + 'Z') + 60_000);
    expect((await api.json(url)).expiresAt).toBe(oneMinuteLater.toISOString());
  });
}
