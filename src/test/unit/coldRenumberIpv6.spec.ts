import { expect, onTestFinished, test } from 'vitest';

import { vpnFixture } from '../helpers/vpn';

import * as lifecycle from '#server/features/vpn/lifecycle';
import { WG_ENV } from '#server/utils/config';

test('a cold restart keeps saved client addresses while new interfaces have IPv6 disabled', async () => {
  const { store, manager } = await vpnFixture();
  await store.interfaces.update({ ipv6Cidr: 'fd09::/64' });
  const original = (await store.clients.get(1))!.ipv6Address;
  await manager.control('default.disable_ipv6', '1');
  await expect(lifecycle.restart()).rejects.toThrow('disable_ipv6');
  expect((await store.clients.get(1))?.ipv6Address).toBe(original);
  expect(await lifecycle.tunnelReady()).toBe(false);

  // An IPv4-only tunnel still probes its unbound UDP port.
  const previous = WG_ENV.DISABLE_IPV6;
  WG_ENV.DISABLE_IPV6 = true;
  onTestFinished(() => {
    WG_ENV.DISABLE_IPV6 = previous;
  });
  await manager.control('fault', 'probe');
  await expect(lifecycle.restart()).rejects.toThrow('simulated failure: probe');
  expect(await lifecycle.tunnelReady()).toBe(false);
  expect((await store.clients.get(1))?.ipv6Address).toBe(original);
  await manager.control('fault');
  await lifecycle.restart();
  expect(manager.cold.mock.lastCall?.[0]).toMatchObject({
    device: { listenPort: 51820 },
    disableIpv6: true,
  });
  expect((await store.clients.get(1))?.ipv6Address).toBe('fd09::2');
  expect(await lifecycle.tunnelReady()).toBe(true);
});
