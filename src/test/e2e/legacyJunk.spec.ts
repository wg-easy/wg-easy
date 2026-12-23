import { expect, test } from './fixtures';
import { clientCard, goto, login, reload } from './helpers';

test.use({ backend: 'awg' });

test('preserves fractional junk settings on unrelated edits and requires integers for changes', async ({
  app,
  api,
  page,
}) => {
  const client = await api.create('Legacy client');
  const defaults = '/api/admin/userconfig';
  await app.sqlite(`
    db.exec('UPDATE clients_table SET j_c=7.5, j_min=10.5, j_max=900.5');
    db.exec('UPDATE user_configs_table SET default_j_c=7.5, default_j_min=10.5, default_j_max=900.5');
  `);
  const save = page.getByRole('button', { name: 'Save', exact: true });
  const count = page.locator('#jC');
  await login(page);
  await clientCard(page, 'Legacy client')
    .getByRole('link', { name: 'Legacy client', exact: true })
    .click();
  await expect(count).toHaveValue('7.5');
  await page.locator('#name').fill('Renamed');
  await save.click();
  await expect(clientCard(page, 'Renamed')).toBeVisible();
  expect(await api.json(client)).toMatchObject({
    name: 'Renamed',
    jC: 7.5,
    jMin: 10.5,
    jMax: 900.5,
  });

  await goto(page, '/admin/general');
  await page.getByRole('link', { name: 'Config', exact: true }).click();
  await expect(count).toHaveValue('7.5');
  await page.locator('#host').fill('changed.example');
  await save.click();
  await expect
    .poll(() => api.json(defaults))
    .toMatchObject({
      host: 'changed.example',
      defaultJC: 7.5,
      defaultJMin: 10.5,
      defaultJMax: 900.5,
    });

  // On reload, a fractional value attribute can become the browser's step base.
  await app.sqlite(
    `db.exec('UPDATE user_configs_table SET default_persistent_keepalive=1.5, port=51820.5');`
  );
  await reload(page);
  const keepalive = page.locator('#defaultPersistentKeepalive');
  const port = page.locator('#port');
  await expect(port).toHaveValue('51820.5');
  await port.fill('51820');
  await expect(keepalive).toHaveValue('1.5');
  await keepalive.fill('2');
  await count.fill('8.5');
  await expect(page.locator('#jC:invalid')).toBeVisible();
  await count.fill('8');
  await save.click();
  await expect
    .poll(() => api.json(defaults))
    .toMatchObject({
      defaultJC: 8,
      defaultPersistentKeepalive: 2,
      port: 51820,
    });

  await app.sqlite(`db.exec('UPDATE interfaces_table SET port=51820.5');`);
  await goto(page, '/admin/interface');
  await expect(port).toHaveValue('51820.5');
  await port.fill('51820');
  await save.click();
  await expect
    .poll(() => api.json('/api/admin/interface'))
    .toMatchObject({ port: 51820 });
});
