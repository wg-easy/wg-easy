import { expect, vi } from 'vitest';

import { wg } from '#server/utils/wgHelper';

export const keyPair = {
  privateKey: 'new-private-key',
  publicKey: 'new-public-key',
};

export function mockWireGuardKeys() {
  vi.spyOn(wg, 'generateKeyPair').mockResolvedValue(keyPair);
  vi.spyOn(wg, 'generatePreSharedKey').mockResolvedValue('new-preshared-key');
  return vi.mocked(wg);
}

export function expectNoKeyGeneration() {
  expect(wg.generateKeyPair).not.toHaveBeenCalled();
  expect(wg.generatePreSharedKey).not.toHaveBeenCalled();
}
