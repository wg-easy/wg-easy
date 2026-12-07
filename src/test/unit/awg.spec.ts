import { describe, expect, test } from 'vitest';

import { vpnFixture } from '../helpers/vpn';

import { ClientUpdateSchema } from '#shared/contracts/client';
import {
  DualStackInterfaceUpdateSchema,
  InterfaceUpdateSchema,
} from '#shared/contracts/interface';
import { UserConfigUpdateSchema } from '#shared/contracts/userConfig';
import { parsePacketDescription } from '#shared/utils/packetDescription';
import { zeroWireGuardKey } from '#shared/utils/wireguard';
import {
  AwgRangeSchema,
  HSchema,
  KeySchema,
} from '#shared/contracts/validation';

/** Any valid 32 byte base64 key, generated with `wg genkey` */
const KEY = 'JPJ2DWzJbwrRkY6cPbZaJasL6bHQOM6J2Ollx4D/OHU=';

const wgInterface = {
  jC: 7,
  jMin: 10,
  jMax: 1000,
  s1: 128,
  s2: 56,
  s3: null,
  s4: null,
  h1: '5',
  h2: null,
  h3: null,
  h4: null,
  i1: null,
  i2: null,
  i3: null,
  i4: null,
  i5: null,
  headerProtectionKey: null,
  contentPaddingAddition: null,
  rekeyAfterTime: null,
  rekeyTimeout: null,
  rejectAfterTime: null,
  keepaliveTimeout: null,
  maxHandshakeAttempts: null,
  randomTrailers: null,
  disableCookies: null,
};

describe('AwgRangeSchema', () => {
  test('accepts a single number and an inclusive range', () => {
    expect(AwgRangeSchema.parse('30')).toBe('30');
    expect(AwgRangeSchema.parse('30-90')).toBe('30-90');
    expect(AwgRangeSchema.parse(' 30 - 90 ')).toBe('30-90');
    expect(AwgRangeSchema.parse('0')).toBe('0');
    expect(AwgRangeSchema.parse(null)).toBeNull();
  });

  test('collapses a range with identical bounds', () => {
    expect(AwgRangeSchema.parse('30-30')).toBe('30');
  });

  test('rejects values the awg parser would truncate or refuse', () => {
    expect(() => AwgRangeSchema.parse('65536')).toThrow();
    expect(() => AwgRangeSchema.parse('90-30')).toThrow();
    expect(() => AwgRangeSchema.parse('-5')).toThrow();
    expect(() => AwgRangeSchema.parse('1-2-3')).toThrow();
    expect(() => AwgRangeSchema.parse('abc')).toThrow();
    expect(() => AwgRangeSchema.parse('')).toThrow();
  });

  test('limits H1-H4 to 5 through 2147483647', () => {
    expect(HSchema.parse('5')).toBe('5');
    expect(() => HSchema.parse('4')).toThrow();
    expect(HSchema.parse('5-2147483647')).toBe('5-2147483647');
    expect(() => HSchema.parse('5-2147483648')).toThrow();
  });
});

describe('KeySchema', () => {
  test('accepts a 32 byte base64 key', () => {
    expect(KeySchema.parse(KEY)).toBe(KEY);
    expect(KeySchema.parse(null)).toBeNull();
  });

  test('rejects keys of the wrong length or encoding', () => {
    expect(() => KeySchema.parse('too-short')).toThrow();
    expect(() => KeySchema.parse(KEY.slice(0, -1))).toThrow();
    expect(() => KeySchema.parse(`${KEY}${KEY}`)).toThrow();
    // non canonical: the trailing bits of the last character are not zero
    expect(() => KeySchema.parse(`${KEY.slice(0, 42)}B=`)).toThrow();
  });

  test('rejects newlines that would inject extra config lines', () => {
    expect(() =>
      KeySchema.parse(`${KEY}\nPostUp = touch /tmp/pwned`)
    ).toThrow();
  });
});

describe('InterfaceUpdateSchema', () => {
  const base = {
    ipv4Cidr: '10.8.0.0/24',
    ipv6Cidr: 'fdcc:ad94:bacf:61a3::/64',
    mtu: 1420,
    routingTable: 'auto',
    ...wgInterface,
    port: 51820,
    device: 'eth0',
    enabled: true,
    firewallEnabled: false,
  };

  test('accepts an interface without header protection', () => {
    expect(() => InterfaceUpdateSchema.parse(base)).not.toThrow();
  });

  test.each(['jC', 'jMin', 'jMax', 's1', 's2', 's3', 's4'])(
    'requires whole nonnegative numbers for %s',
    (field) => {
      for (const value of [12.5, -1]) {
        const result = InterfaceUpdateSchema.safeParse({
          ...base,
          [field]: value,
        });
        expect(result.error?.issues.map((issue) => issue.path)).toContainEqual([
          field,
        ]);
      }
    }
  );

  test('compares both junk size bounds using zero for blank fields', () => {
    for (const jMax of [null, 0, 9]) {
      const result = InterfaceUpdateSchema.safeParse({
        ...base,
        jMin: 10,
        jMax,
      });
      expect(result.error?.issues.map((issue) => issue.path)).toEqual([
        ['jMax'],
      ]);
    }
    for (const [jMin, jMax] of [
      [null, null],
      [null, 10],
      [10, 10],
    ]) {
      expect(
        InterfaceUpdateSchema.safeParse({ ...base, jMin, jMax }).success
      ).toBe(true);
    }
  });

  test('checks inclusive header ranges before saving either interface schema', () => {
    for (const schema of [
      InterfaceUpdateSchema,
      DualStackInterfaceUpdateSchema,
    ]) {
      const saved = { ...base, h1: '10-20', h3: '30-40' };
      for (const h4 of [' 20 - 25 ', '9-11', '35', '25-45']) {
        const result = schema.safeParse({ ...saved, h4 });
        expect(result.error?.issues.map((issue) => issue.path)).toEqual([
          ['h4'],
        ]);
      }
      expect(schema.safeParse({ ...saved, h4: '21-29' }).success).toBe(true);
    }
  });

  test('requires S1-S4 to be at least 12 when a key is set', () => {
    const result = InterfaceUpdateSchema.safeParse({
      ...base,
      headerProtectionKey: KEY,
    });

    expect(result.success).toBe(false);
    expect(result.error?.issues.map((issue) => issue.path[0])).toEqual([
      's3',
      's4',
    ]);
  });

  test('accepts header protection with large enough junk sizes', () => {
    expect(() =>
      InterfaceUpdateSchema.parse({
        ...base,
        headerProtectionKey: KEY,
        s3: 12,
        s4: 40,
      })
    ).not.toThrow();
  });

  test('rejects an explicit zero key even with sufficient padding', () => {
    const result = InterfaceUpdateSchema.safeParse({
      ...base,
      headerProtectionKey: zeroWireGuardKey,
      s3: 12,
      s4: 12,
    });
    expect(result.error?.issues.map((issue) => issue.path)).toEqual([
      ['headerProtectionKey'],
    ]);
  });
});

test('validates junk sizes in client profiles and new client defaults', async () => {
  const { store } = await vpnFixture();
  const client = await store.clients.get(1);
  const defaults = {
    ...(await store.userConfigs.get()),
    host: 'vpn.example.com',
  };
  const invalidClient = ClientUpdateSchema.safeParse({
    ...client,
    jMin: 1,
    jMax: null,
  });
  const invalidDefaults = UserConfigUpdateSchema.safeParse({
    ...defaults,
    defaultJMin: 1,
    defaultJMax: null,
  });
  expect(invalidClient.error?.issues.map((issue) => issue.path)).toEqual([
    ['jMax'],
  ]);
  expect(invalidDefaults.error?.issues.map((issue) => issue.path)).toEqual([
    ['defaultJMax'],
  ]);
});

test('validates packet descriptions for the interface, client and client defaults', () => {
  for (const schema of [
    InterfaceUpdateSchema.shape.i3,
    DualStackInterfaceUpdateSchema.shape.i3,
    ClientUpdateSchema.shape.i3,
    UserConfigUpdateSchema.shape.defaultI3,
  ]) {
    for (const spec of [
      null,
      '',
      '<b 0x01><r 2><t>',
      '<b 0x1>',
      '<b 0Xabc>',
      '<c>',
      '<ds><dz 2>',
      '<r 1> # <unknown>',
    ]) {
      expect(schema.safeParse(spec).success, String(spec)).toBe(true);
    }
    for (const spec of [
      'plain text',
      '<>',
      '<b 0x1z>',
      '<c extra>',
      '<wt 100 extra>',
      '<b xx>',
      '<unknown>',
      '<r 65535><t>',
      '<r 1',
      '# <r 1>',
      'text # <r 1>',
      '<r 1 # >',
      '<unknown> # <r 1>',
      '<r 1> # ignored\n<t>',
      '<r 1> # ignored\r<t>',
      '<r 1> # ignored\0<t>',
    ]) {
      expect(schema.safeParse(spec).success, spec).toBe(false);
    }
  }
});

test.each([
  ['<b 0x0102><r 4><t>', ['kernel', 'modern', 'legacy15', 'legacy20']],
  ['<c>', ['kernel', 'legacy15', 'legacy20']],
  ['<c><wt 100>', ['legacy15']],
  ['<b 0x1>', ['legacy15', 'legacy20']],
  ['<rc 8><rd 2>', ['kernel', 'modern', 'legacy20']],
  ['<d><ds><dz 2>', ['modern']],
  ['<r 2 extra>', ['modern']],
  ['<r 65535><t>', []],
  ['<c><dz 2>', []],
  ['<t><t>', ['kernel', 'modern']],
  ['<r 1001>', ['kernel', 'modern']],
] as const)(
  'identifies drivers supporting the saved signature %s',
  (spec, formats) => {
    expect(parsePacketDescription(spec)?.formats ?? []).toEqual(formats);
  }
);

test('validates the full signature line for control characters and only the active bytes for the driver limit', () => {
  for (const control of ['\0', '\t', '\r', '\n', '\x7f']) {
    expect(parsePacketDescription(`<t> # ${control}`)).toBeNull();
  }
  const padding = 'é'.repeat(32764);
  expect(parsePacketDescription(`<t>${padding}`)).toBeNull();
  expect(parsePacketDescription(`  <t>  # ${padding}`)?.spec).toBe('<t>');
});
