import { generateKeyPairSync } from 'node:crypto';

import { encodeQRCodeTerm } from '../../server/utils/qr';

import { expect, test } from './fixtures';
import {
  clientCard,
  createClient,
  downloadConfiguration,
  goto,
  login,
  reload,
} from './helpers';

for (const backend of ['wg', 'awg'] as const) {
  test.describe(backend, () => {
    test.use({ backend, keepNamespace: true, interfaceName: 'wg1' });

    test('CLI QR matches the serving protocol after automatic detection changes', async ({
      app,
      api,
    }) => {
      const client = await api.create('QR protocol');
      const id = client.split('/').at(-1)!;
      const profile = await api.download(client);
      expect(
        profile.includes('PublicKey = ' + (await app.serverPublicKey()))
      ).toBe(true);
      expect(/^H1 = /m.test(profile)).toBe(backend === 'awg');
      const expected = encodeQRCodeTerm(profile).trim();
      const other = backend === 'wg' ? 'amneziawg' : 'wireguard';
      // Change the probe seen by a new CLI process without changing host modules.
      await app.shell(`mkdir /tmp/qr-bin
        printf '#!/bin/sh\n[ "$1" = --detect-kind ] && echo ${other}\n' > /tmp/qr-bin/tunnel-manager
        chmod +x /tmp/qr-bin/tunnel-manager`);
      const qr = (override: string) =>
        app.execServer([
          'sh',
          '-ec',
          'PATH=/tmp/qr-bin:$PATH OVERRIDE_AUTO_AWG="$1" cli clients:qr "$2" --no-ipv6',
          'sh',
          override,
          id,
        ]);
      // Compare inside the assertion so a failure cannot print the private key's QR.
      expect((await qr('')).endsWith(expected)).toBe(true);
      const standaloneQr = () => app.volumeCli(['clients:qr', id, '--no-ipv6']);
      expect((await standaloneQr()).endsWith(expected)).toBe(true);
      await expect(
        app
          .execServer(['env', 'WG_INTERFACE=wg0', 'cli', 'clients:qr', id])
          .then(() => undefined)
      ).rejects.toMatchObject({
        code: 1,
        stdout: expect.not.stringContaining('[40m  '),
        stderr: expect.stringContaining('does not belong to interface wg0'),
      });
      // Reconstruct both profiles independently of CLI output from the
      // fixture's default junk sizes, padding and generated interface headers.
      const { jC, jMin, jMax } = await api.json(client);
      const { s1, s2, h1, h2, h3, h4 } = await api.json('/api/admin/interface');
      const awgFields = [
        `Jc = ${jC}`,
        `Jmin = ${jMin}`,
        `Jmax = ${jMax}`,
        `S1 = ${s1}`,
        `S2 = ${s2}`,
        `H1 = ${h1}`,
        `H2 = ${h2}`,
        `H3 = ${h3}`,
        `H4 = ${h4}`,
      ].join('\n');
      const wireguard = profile.replace(awgFields + '\n', '');
      const amnezia = wireguard.replace(
        '\n\n[Peer]',
        `\n${awgFields}\n\n[Peer]`
      );
      const offlineDefault = encodeQRCodeTerm(wireguard).trim();
      const opposite =
        backend === 'wg' ? encodeQRCodeTerm(amnezia).trim() : offlineDefault;
      expect(opposite !== expected).toBe(true);
      expect(
        (await qr(backend === 'wg' ? 'awg' : 'wg')).endsWith(opposite)
      ).toBe(true);
      expect((await qr('wg')).endsWith(offlineDefault)).toBe(true);
      await app.stopProcess('KILL');
      // An offline volume can contain another interface named wg0.
      await app.execServer([
        'node',
        '-e',
        `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
         db.exec("INSERT INTO interfaces_table (name, device, port, private_key, public_key, ipv4_cidr, ipv6_cidr, enabled) SELECT 'wg0', device, 51822, private_key, public_key, ipv4_cidr, ipv6_cidr, enabled FROM interfaces_table WHERE name = 'wg1'");
         db.exec("INSERT INTO user_configs_table (id, default_persistent_keepalive, default_dns, default_allowed_ips, host, port) SELECT 'wg0', default_persistent_keepalive, default_dns, default_allowed_ips, 'other.example.test', port FROM user_configs_table WHERE id = 'wg1'");`,
      ]);
      expect((await qr('')).endsWith(opposite)).toBe(true);
      expect((await standaloneQr()).endsWith(offlineDefault)).toBe(true);

      await app.execServer([
        'node',
        '-e',
        `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
         db.exec("PRAGMA foreign_keys = ON; UPDATE interfaces_table SET name = 'wg0' || char(0) || '/invalid' WHERE name = 'wg1'");`,
      ]);
      await expect(standaloneQr().then(() => undefined)).rejects.toMatchObject({
        code: 1,
        stdout: expect.not.stringContaining('[40m  '),
        stderr: expect.stringContaining('Invalid interface name'),
      });
    });
  });
}

test('CLI QR and web downloads refuse a stored client hook containing a NUL', async ({
  app,
  page,
}) => {
  await login(page);
  const card = await createClient(page, 'QR fixture');
  await card.getByRole('link', { name: 'QR fixture', exact: true }).click();
  await expect(page).toHaveURL(/\/clients\/\d+$/);
  const id = page.url().split('/').at(-1)!;
  await app.execServer([
    'node',
    '-e',
    `const db = new (require('node:sqlite').DatabaseSync)('/etc/wireguard/wg-easy.db');
     db.prepare("UPDATE clients_table SET post_down = 'true' || char(0) || 'false' WHERE id = ?").run(process.argv[1]);`,
    id,
  ]);
  for (const resource of ['configuration', 'qrcode.svg']) {
    const response = await page.request.get(`/api/client/${id}/${resource}`);
    expect(response.status()).toBe(422);
    expect((await response.json()).message).toContain(
      'PostDown contains a NUL byte'
    );
  }
  // Exclude the profile's QR code from test output if the command succeeds unexpectedly.
  await expect(
    app.execServer(['cli', 'clients:qr', id]).then(() => undefined)
  ).rejects.toMatchObject({
    code: 1,
    stdout: expect.not.stringContaining('[40m  '),
    stderr: expect.stringContaining('PostDown contains a NUL byte'),
  });
});

test('a device-held key connects using the template and can be replaced', async ({
  page,
  app,
}) => {
  const device = generateKeyPairSync('x25519').privateKey.export({
    format: 'jwk',
  });
  const publicKey = Buffer.from(device.x!, 'base64url').toString('base64');
  await login(page);
  const card = await createClient(page, 'Router', publicKey);
  await expect(card.getByRole('button', { name: 'Show QR Code' })).toHaveCount(
    0
  );
  const { filename, contents } = await downloadConfiguration(page, card);
  expect(filename).toBe('Router.template.conf');
  expect(contents).not.toMatch(/^PrivateKey =/m);
  const privateKey = Buffer.from(device.d!, 'base64url').toString('base64');
  await app.connectClient(
    contents.replace(/^# PrivateKey = .*$/m, `PrivateKey = ${privateKey}`)
  );
  await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(true);

  await card.getByRole('link', { name: 'Router', exact: true }).click();
  await expect(page).toHaveURL(/\/clients\/\d+$/);
  const clientId = page.url().split('/').at(-1)!;
  await expect(
    app.execServer(['cli', 'clients:qr', clientId])
  ).rejects.toMatchObject({
    code: 1,
    stderr: expect.stringContaining('configuration template'),
  });
  await page
    .getByRole('button', { name: 'View configuration template' })
    .click();
  await expect(page.getByRole('dialog')).toContainText('# PrivateKey =');
  await page.keyboard.press('Escape');
  const otherTab = await page.context().newPage();
  await goto(otherTab, page.url());
  await otherTab.getByRole('button', { name: 'Replace Public Key' }).click();
  const staleDialog = otherTab.getByRole('dialog');
  await staleDialog.getByLabel('Public Key', { exact: true }).fill(publicKey);
  await page.getByRole('button', { name: 'Replace Public Key' }).click();
  const dialog = page.getByRole('dialog');
  const replacement = generateKeyPairSync('x25519').publicKey.export({
    format: 'jwk',
  });
  const newKey = Buffer.from(replacement.x!, 'base64url').toString('base64');
  await dialog.getByLabel('Public Key', { exact: true }).fill(newKey);
  await dialog.getByRole('button', { name: 'Replace Public Key' }).click();
  await expect.poll(app.peers).toEqual([newKey]);
  await staleDialog.getByRole('button', { name: 'Replace Public Key' }).click();
  await expect(
    otherTab.getByText('The client keys have changed. Refresh and try again.', {
      exact: true,
    })
  ).toBeVisible();
  expect(await app.peers()).toEqual([newKey]);
  await expect.poll(() => app.pingFromClient('10.8.0.1')).toBe(false);
});

test('converting key modes keeps the tunnel with the same key and reconnects with a fresh managed pair', async ({
  page,
  app,
}) => {
  await login(page);
  const card = await createClient(page, 'Laptop');
  const { contents } = await downloadConfiguration(page, card);
  await app.connectClient(contents);
  const canReachServer = () => app.pingFromClient('10.8.0.1');
  await expect.poll(canReachServer).toBe(true);
  const [publicKey] = await app.peers();
  await card.getByRole('link', { name: 'Laptop', exact: true }).click();
  const dialog = page.getByRole('dialog');
  const device = 'Use Device Key';
  const managed = 'Manage Key in wg-easy';
  await page.getByRole('button', { name: device }).click();
  await expect(dialog.getByLabel('Public Key')).toHaveValue(publicKey!);
  await dialog.getByRole('button', { name: device }).click();
  await page
    .getByRole('button', { name: 'View configuration template' })
    .click();
  await expect(dialog.locator('code')).toContainText('# PrivateKey =');
  await page.keyboard.press('Escape');
  await expect.poll(canReachServer).toBe(true);

  await page.getByRole('button', { name: managed }).click();
  await dialog.getByRole('button', { name: managed }).click();
  await expect(
    page.getByRole('button', { name: 'View Configuration', exact: true })
  ).toBeVisible();
  await expect.poll(canReachServer).toBe(false);
  await page.getByRole('link', { name: 'Clients', exact: true }).click();
  await expect(
    card.getByRole('button', { name: 'Show QR Code' })
  ).toBeVisible();
  const fresh = await downloadConfiguration(page, card);
  expect(fresh.filename).toBe('Laptop.conf');
  await app.execClient(['wg-quick', 'down', 'wg0']);
  await app.connectClient(fresh.contents);
  await expect.poll(canReachServer).toBe(true);
});

test('a downloaded client is applied to WireGuard and disabling or deleting it revokes access', async ({
  page,
  app,
}) => {
  await login(page);
  await createClient(page, 'Smoke client');
  await reload(page);
  const card = clientCard(page, 'Smoke client');
  await expect(card).toBeVisible();

  const { filename, contents } = await downloadConfiguration(page, card);
  expect(filename).toBe('Smoke-client.conf');
  expect(contents).toContain('[Interface]');
  expect(contents).toContain('[Peer]');
  expect(contents).toContain('Endpoint = vpn.example.test:51820');
  expect(contents).toContain(`PublicKey = ${await app.serverPublicKey()}`);
  const privateKey = contents.match(/^PrivateKey = (.+)$/m)?.[1];
  expect(privateKey).toBeTruthy();
  const publicKey = await app.publicKey(privateKey!);
  await expect.poll(app.peers).toContain(publicKey);
  await app.connectClient(contents);
  const canReachServer = () => app.pingFromClient('10.8.0.1');
  await expect.poll(canReachServer).toBe(true);

  await card.getByRole('switch', { name: 'Disable Client' }).click();
  await expect.poll(app.peers).not.toContain(publicKey);
  await expect.poll(canReachServer).toBe(false);
  await reload(page);
  await expect(
    card.getByRole('switch', { name: 'Enable Client' })
  ).not.toBeChecked();

  await card.getByRole('switch', { name: 'Enable Client' }).click();
  await expect.poll(app.peers).toContain(publicKey);
  // The existing client needs a new handshake after its peer is re-added.
  await expect.poll(canReachServer, { timeout: 30_000 }).toBe(true);
  await card.getByRole('link', { name: 'Smoke client', exact: true }).click();
  await page
    .getByRole('button', { name: 'Delete', exact: true })
    .first()
    .click();
  await page
    .getByRole('dialog')
    .getByRole('button', { name: 'Delete Client', exact: true })
    .click();
  await expect(page).toHaveURL(app.url + '/');
  await expect(clientCard(page, 'Smoke client')).toHaveCount(0);
  await expect.poll(app.peers).not.toContain(publicKey);
  await reload(page);
  await expect(
    page.getByText('There are no clients yet.', { exact: true })
  ).toBeVisible();
  await expect(clientCard(page, 'Smoke client')).toHaveCount(0);
});
