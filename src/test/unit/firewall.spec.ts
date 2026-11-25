import { describe, expect, test } from 'vitest';

import { typesTestExports } from '#shared/contracts/validation';

describe('firewall entries', () => {
  test.each([
    '',
    '1.1.1.256',
    '2001:dbx::1',
    '[]:443',
    '[::1]/32',
    '1.1.1.1:80/tcpp',
    '1.1.1.1:65536',
    '1.1.1.1:0',
    '1.1.1.1/33',
    '1.1.1.1/tcp',
    '[2001:db8::1]/udp',
    '2001:db8::1:443/tcp',
  ])('rejects invalid destinations, ports, and protocols: %s', (entry) => {
    expect(
      typesTestExports.FirewallIpEntrySchema.safeParse(entry).success
    ).toBe(false);
  });
});
