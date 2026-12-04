import { expect, vi } from 'vitest';

import { wg, wgPublicKey } from '#server/utils/wgHelper';

export function testKey(seed: number) {
  return Buffer.alloc(32, seed).toString('base64');
}

export function testKeyPair(seed: number) {
  const privateKey = testKey(seed);
  return { privateKey, publicKey: wgPublicKey(privateKey) };
}

export const keyPair = testKeyPair(93);
export const presharedKey = testKey(94);

export function mockWireGuardKeys() {
  vi.spyOn(wg, 'generateKeyPair').mockResolvedValue(keyPair);
  vi.spyOn(wg, 'generatePreSharedKey').mockResolvedValue(presharedKey);
  return vi.mocked(wg);
}

export function expectNoKeyGeneration() {
  expect(wg.generateKeyPair).not.toHaveBeenCalled();
  expect(wg.generatePreSharedKey).not.toHaveBeenCalled();
}
