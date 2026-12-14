import { expect, onTestFinished, test } from 'vitest';

import { vpnFixture } from '../helpers/vpn';

import * as lifecycle from '#server/features/vpn/lifecycle';
import { WG_ENV } from '#server/utils/config';

test('a cold restart keeps saved client addresses while new interfaces have IPv6 disabled', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ ipv6Cidr: 'fd09::/64' });
  const original = (await store.clients.get(1))!.ipv6Address;
  manager.checkStart.mockImplementation(async (settings) => {
    if (!settings.disableIpv6) {
      throw new Error('net.ipv6.conf.default.disable_ipv6=1');
    }
    return 'ticket';
  });
  await expect(lifecycle.restart()).rejects.toThrow('disable_ipv6');
  expect((await store.clients.get(1))?.ipv6Address).toBe(original);
  expect(manager.startTunnel).not.toHaveBeenCalled();

  // An IPv4-only tunnel still probes its unbound UDP port.
  const previous = WG_ENV.DISABLE_IPV6;
  WG_ENV.DISABLE_IPV6 = true;
  onTestFinished(() => {
    WG_ENV.DISABLE_IPV6 = previous;
  });
  await lifecycle.restart();
  expect(manager.checkStart.mock.lastCall?.[0]).toMatchObject({
    device: { listenPort: 51820 },
    disableIpv6: true,
  });
  expect(manager.startTunnel).toHaveBeenCalledOnce();
});
