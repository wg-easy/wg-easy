import z from 'zod';
import isCidr from 'is-cidr';
import { parseCidr } from 'cidr-tools';

import {
  AwgRangeSchema,
  EnabledSchema,
  HSchema,
  ISchema,
  Ipv6MtuSchema,
  JcSchema,
  JmaxSchema,
  JminSchema,
  KeySchema,
  MtuSchema,
  PortSchema,
  RoutingTableSchema,
  SSchema,
  checkHeaderRanges,
  checkJunkSizes,
  safeStringRefine,
  rangeSchema,
  t,
} from '#shared/contracts/validation';
import { zeroWireGuardKey } from '#shared/utils/wireguard';
import { gatewayNumber } from '#shared/utils/ip';

const device = z
  .string({ message: t('validation.interface.device') })
  .min(1, t('validation.interface.device'))
  .pipe(safeStringRefine);

const cidr4 = z
  .string({ message: t('validation.interface.cidr') })
  .min(1, { message: t('validation.interface.cidr') })
  .refine((value) => isCidr.v4(value) && value !== '0.0.0.0/32', {
    message: t('validation.interface.cidrValid'),
  })
  .pipe(safeStringRefine);

function cidr6(enableIpv6: boolean) {
  return z
    .string({ message: t('validation.interface.cidr') })
    .min(1, { message: t('validation.interface.cidr') })
    .refine(
      (value) => {
        if (value.includes('%') || !isCidr.v6(value)) {
          return false;
        }
        const gateway = gatewayNumber(parseCidr(value));
        // Linux rejects IPv6 loopback and multicast (ff00::/8) on a VPN link.
        return (
          gateway !== 0n &&
          (!enableIpv6 || (gateway !== 1n && gateway >> 120n !== 0xffn))
        );
      },
      {
        message: t('validation.interface.cidrValid'),
      }
    )
    .pipe(safeStringRefine);
}

/**
 * Header protection uses the first 12 bytes of every junk prefix as the nonce
 * for its cipher, so all four junk sizes have to be at least that large.
 */
const HEADER_PROTECTION_MIN_JUNK_SIZE = 12;

const wireGuardInterfaceUpdateSchema = z.object({
  device: device,
  port: PortSchema,
  mtu: MtuSchema,
  routingTable: RoutingTableSchema,
  enabled: EnabledSchema,
  firewallEnabled: EnabledSchema,
});

export const InterfaceUpdateSchema = wireGuardInterfaceUpdateSchema
  .extend({
    jC: JcSchema,
    jMin: JminSchema,
    jMax: JmaxSchema,
    s1: SSchema,
    s2: SSchema,
    s3: SSchema,
    s4: SSchema,
    h1: HSchema,
    h2: HSchema,
    h3: HSchema,
    h4: HSchema,
    i1: ISchema,
    i2: ISchema,
    i3: ISchema,
    i4: ISchema,
    i5: ISchema,
    headerProtectionKey: KeySchema.refine(
      (key) => key !== zeroWireGuardKey,
      t('validation.interface.headerProtectionZeroKey')
    ),
    contentPaddingAddition: AwgRangeSchema,
    rekeyAfterTime: AwgRangeSchema,
    rekeyTimeout: AwgRangeSchema,
    rejectAfterTime: AwgRangeSchema,
    keepaliveTimeout: AwgRangeSchema,
    maxHandshakeAttempts: AwgRangeSchema,
    randomTrailers: z.boolean().nullable(),
    disableCookies: z.boolean().nullable(),
  })
  .superRefine((data, ctx) => {
    checkJunkSizes(data.jMin, data.jMax, ctx);
    checkHeaderRanges([data.h1, data.h2, data.h3, data.h4], ctx);
    if (data.headerProtectionKey === null) {
      return;
    }

    for (const junk of ['s1', 's2', 's3', 's4'] as const) {
      const size = data[junk];

      if (size === null || size < HEADER_PROTECTION_MIN_JUNK_SIZE) {
        ctx.addIssue({
          code: 'custom',
          path: [junk],
          message: t('validation.interface.headerProtectionJunkSize'),
        });
      }
    }
  });

const ipv4OnlyCidrs = z.object({
  ipv4Cidr: cidr4,
  ipv6Cidr: cidr6(false),
});
export const InterfaceCidrUpdateSchema = ipv4OnlyCidrs.extend({
  ipv6Cidr: cidr6(true),
});

export function interfaceCidrSchema(enableIpv6: boolean) {
  return enableIpv6 ? InterfaceCidrUpdateSchema : ipv4OnlyCidrs;
}

export const DualStackInterfaceUpdateSchema = InterfaceUpdateSchema.safeExtend({
  mtu: Ipv6MtuSchema,
});

// Existing rows can retain a disabled junk count and full uint32 headers.
const savedHeader = rangeSchema(0, 0xffffffff);
export const savedAmneziaInterface = InterfaceUpdateSchema.safeExtend({
  jC: JcSchema.or(z.literal(0)),
  h1: savedHeader,
  h2: savedHeader,
  h3: savedHeader,
  h4: savedHeader,
});

export const interfaceUpdateSchemas = {
  wireguard: wireGuardInterfaceUpdateSchema,
  amneziawg: InterfaceUpdateSchema,
  savedAmnezia: savedAmneziaInterface,
};

export const dualStackInterfaceUpdateSchemas = {
  wireguard: wireGuardInterfaceUpdateSchema.extend({
    mtu: Ipv6MtuSchema,
  }),
  amneziawg: DualStackInterfaceUpdateSchema,
  savedAmnezia: savedAmneziaInterface.safeExtend({ mtu: Ipv6MtuSchema }),
};

export type InterfaceUpdateType = z.infer<
  typeof wireGuardInterfaceUpdateSchema | typeof InterfaceUpdateSchema
>;

export type InterfaceCidrUpdateType = z.infer<typeof InterfaceCidrUpdateSchema>;
