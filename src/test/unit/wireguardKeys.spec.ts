import { createPrivateKey, createPublicKey } from 'node:crypto';

import { expect, test } from 'vitest';

import { wg } from '#server/utils/wgHelper';

test('generates a WireGuard key pair in raw, padded base64', async () => {
  const { privateKey, publicKey } = await wg.generateKeyPair();
  const bytes = Buffer.from(privateKey, 'base64');
  expect(bytes).toHaveLength(32);
  expect(bytes.toString('base64')).toBe(privateKey);
  expect(bytes[0]! & 7).toBe(0);
  expect(bytes[31]! & 192).toBe(64);

  const imported = createPrivateKey({
    key: bytes,
    format: 'raw-private',
    asymmetricKeyType: 'x25519',
  });
  expect(
    createPublicKey(imported)
      .export({ format: 'raw-public' })
      .toString('base64')
  ).toBe(publicKey);
});

test('generates fresh 32-byte preshared keys', async () => {
  const first = await wg.generatePreSharedKey();
  const second = await wg.generatePreSharedKey();
  expect(first).not.toBe(second);
  for (const key of [first, second]) {
    const bytes = Buffer.from(key, 'base64');
    expect(bytes).toHaveLength(32);
    expect(bytes.toString('base64')).toBe(key);
  }
});
