import { describe, expect, test } from 'vitest';

import { formatEndpoint } from '#server/utils/endpoint';
import { ClientUpdateSchema } from '#shared/contracts/client';
import { InterfaceUpdateSchema } from '#shared/contracts/interface';
import { SavedEndpointSchema } from '#shared/contracts/validation';
import {
  UserConfigSetupSchema,
  UserConfigUpdateSchema,
} from '#shared/contracts/userConfig';

describe.each([
  ['interface', InterfaceUpdateSchema.shape.port],
  ['setup', UserConfigSetupSchema.shape.port],
  ['client defaults', UserConfigUpdateSchema.shape.port],
] as const)('%s port validation', (_name, schema) => {
  test('accepts integer ports including both boundaries', () => {
    for (const port of [1, 51820, 65535]) {
      expect(schema.parse(port)).toBe(port);
    }
  });

  test('rejects fractional and out-of-range ports', () => {
    for (const port of [0, -1, 65536, 1.5, 51820.5, 65534.9]) {
      expect(schema.safeParse(port).success, String(port)).toBe(false);
    }
  });
});

describe('client server endpoint validation', () => {
  const schema = ClientUpdateSchema.shape.serverEndpoint;

  test('allows resolver aliases in stored hostnames with the usual label and port bounds', () => {
    expect(SavedEndpointSchema.parse('vpn_peer.office.:51820')).toBe(
      'vpn_peer.office.:51820'
    );
    for (const endpoint of [
      'vpn_peer..office:1',
      'vpn_peer-:1',
      `vpn_${'x'.repeat(60)}:1`,
      'bad/host:0',
      'vpn_peer:65536',
      'vpn_peer:53\n',
      '\rvpn_peer:domain',
      'vpn_peer:domain #comment\n',
      'vpn_peer/office:1',
      'vpn_peer\toffice:1',
      '999.1.1.1:51820',
      '192.0.2.08:51820',
      '192.65535.1:51820',
      '4294967296:51820',
      '2001:db8::g:51820',
      '2001:db8::1:65536',
      'fe80::1%bad%scope:51820',
      '[2001:db8::1:51820',
      '[bad/host]:1',
    ]) {
      expect(SavedEndpointSchema.safeParse(endpoint).success, endpoint).toBe(
        false
      );
    }
  });

  test.each([
    '127.0.0.1 :domain',
    '127.0.0.1: domain',
    '[127.0.0.1]:53',
    '127.0.0.1:0000053',
    'vpn_peer:0',
    '192.0.2.1:0',
    '[2001:db8::1]:000 # placeholder',
    '[localhost]:53',
    'vpn_peer office:1',
    'vpn_peer:domain #comment',
    '2001:db8::1:51820',
    'fe80::1%br-lan:domain',
    '::ffff:192.0.2.1:53',
    '192.0.2.01:51820',
    '0300.0.2.010:51820',
    '0xC0.0x0201:51820',
    '192.0.513:51820',
    '3221225985:51820',
  ])(
    'preserves legacy wg(8) spelling only for stored endpoints: %s',
    (endpoint) => {
      expect(SavedEndpointSchema.parse(endpoint)).toBe(endpoint);
      expect(schema.safeParse(endpoint).success).toBe(false);
    }
  );

  test.each([
    null,
    '203.0.113.10:51820',
    'vpn.example.com:51820',
    '0xC0.edge:51820',
    '0x100000000:51820',
    '[2001:db8::1]:51820',
    '[fe80::2%3]:51820',
    '[fe80::2%eth0.100]:51820',
    '[fe80::2%br-lan]:51820',
  ])(
    'accepts an optional IPv4, hostname, or bracketed IPv6 endpoint: %s',
    (endpoint) => {
      expect(schema.parse(endpoint)).toBe(endpoint);
    }
  );

  test('requires an unambiguous host and numeric port', () => {
    for (const endpoint of [
      ':51820',
      'vpn.example.com',
      'vpn.example.com:udp',
      '2001:db8::1:51820',
      '[fe80::2%]:51820',
      '[fe80::2%eth0%extra]:51820',
      '[fe80::2%bad zone]:51820',
      '[192.0.2.1%eth0]:51820',
    ]) {
      expect(schema.safeParse(endpoint).success, endpoint).toBe(false);
    }
  });

  test('bounds ports to 1–65535', () => {
    for (const [port, accepted] of [
      [0, false],
      [1, true],
      [65535, true],
      [65536, false],
    ] as const) {
      expect(schema.safeParse(`vpn.example.com:${port}`).success).toBe(
        accepted
      );
    }
  });
});

describe('formatEndpoint', () => {
  test('keeps IPv4 and hostnames unbracketed', () => {
    expect(formatEndpoint('203.0.113.10', 51820)).toBe('203.0.113.10:51820');
    expect(formatEndpoint('vpn.example.com', 51820)).toBe(
      'vpn.example.com:51820'
    );
  });

  test('wraps IPv6 hosts in brackets', () => {
    expect(formatEndpoint('2001:db8::1', 51820)).toBe('[2001:db8::1]:51820');
    expect(formatEndpoint('[2001:db8::1]', 51820)).toBe('[2001:db8::1]:51820');
  });
});
