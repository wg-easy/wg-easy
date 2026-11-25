import { generateKeyPair, randomBytes } from 'node:crypto';
import { promisify } from 'node:util';

const keyPair = promisify(generateKeyPair);
const randomKey = promisify(randomBytes);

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
