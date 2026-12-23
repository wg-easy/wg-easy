import {
  createPrivateKey,
  createPublicKey,
  generateKeyPair,
  randomBytes,
} from 'node:crypto';
import { promisify } from 'node:util';

const keyPair = promisify(generateKeyPair);
const randomKey = promisify(randomBytes);

export function wgPublicKey(privateKey: string) {
  const key = createPrivateKey({
    key: Buffer.from(privateKey, 'base64'),
    format: 'raw-private',
    asymmetricKeyType: 'x25519',
  });
  return createPublicKey(key)
    .export({ format: 'raw-public' })
    .toString('base64');
}

export const wg = {
  async generateKeyPair() {
    const { privateKey, publicKey } = await keyPair('x25519', {
      privateKeyEncoding: { format: 'raw-private' },
      publicKeyEncoding: { format: 'raw-public' },
    });
    return {
      privateKey: privateKey.toString('base64'),
      publicKey: publicKey.toString('base64'),
    };
  },

  async generatePreSharedKey() {
    return (await randomKey(32)).toString('base64');
  },
};
