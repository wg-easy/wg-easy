import { onTestFinished, vi } from 'vitest';

import { recordManager } from './tunnelManager';
import { vpnDatabaseFixture } from './database';
import { mockWireGuardKeys } from './wireguardKeys';

vi.mock('#server/utils/config', () => ({
  WG_ENV: {
    WG_KIND: 'wireguard',
    WG_INTERFACE: 'wg0',
    PORT: '51821',
    DISABLE_IPV6: false,
  },
}));

export async function vpnFixture(url?: string) {
  return { ...(await vpnDatabaseFixture(url)), ...(await vpnHost()) };
}

export async function vpnHost() {
  const keys = mockWireGuardKeys();
  const manager = await recordManager();
  onTestFinished(() => vi.restoreAllMocks());
  return { keys, manager };
}
