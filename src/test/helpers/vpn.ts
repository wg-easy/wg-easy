import { onTestFinished, vi } from 'vitest';

import { mockTunnelManager } from './tunnelManager';
import { vpnDatabaseFixture } from './database';
import { mockWireGuardKeys } from './wireguardKeys';

vi.mock('#server/utils/config', () => ({
  WG_ENV: { WG_KIND: 'wireguard', PORT: '51821', DISABLE_IPV6: false },
}));

export async function vpnFixture(url?: string) {
  return { ...(await vpnDatabaseFixture(url)), ...mockVpnHost() };
}

export function mockVpnHost() {
  const keys = mockWireGuardKeys();
  const manager = mockTunnelManager();
  onTestFinished(() => vi.restoreAllMocks());
  return { keys, manager };
}
