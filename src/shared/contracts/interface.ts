import z from 'zod';
import isCidr from 'is-cidr';

import {
  AwgRangeSchema,
  EnabledSchema,
  HSchema,
  HWithoutHeaderProtectionSchema,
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
  safeStringRefine,
  t,
} from '#shared/contracts/validation';

const device = z
  .string({ message: t('validation.interface.device') })
  .min(1, t('validation.interface.device'))
  .pipe(safeStringRefine);

const cidr4 = z
  .string({ message: t('validation.interface.cidr') })
  .min(1, { message: t('validation.interface.cidr') })
  .refine((value) => isCidr.v4(value), {
    message: t('validation.interface.cidrValid'),
  })
  .pipe(safeStringRefine);

const cidr6 = z
  .string({ message: t('validation.interface.cidr') })
  .min(1, { message: t('validation.interface.cidr') })
  .refine((value) => isCidr.v6(value), {
    message: t('validation.interface.cidrValid'),
  })
  .pipe(safeStringRefine);

/**
 * Header protection uses the first 12 bytes of every junk prefix as the nonce
 * for its cipher, so all four junk sizes have to be at least that large.
 */
const HEADER_PROTECTION_MIN_JUNK_SIZE = 12;

export const InterfaceUpdateSchema = z
  .object({
    device: device,
    port: PortSchema,
    mtu: MtuSchema,
    routingTable: RoutingTableSchema,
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
    headerProtectionKey: KeySchema,
    contentPaddingAddition: AwgRangeSchema,
    rekeyAfterTime: AwgRangeSchema,
    rekeyTimeout: AwgRangeSchema,
    rejectAfterTime: AwgRangeSchema,
    keepaliveTimeout: AwgRangeSchema,
    maxHandshakeAttempts: AwgRangeSchema,
    randomTrailers: z.boolean().nullable(),
    disableCookies: z.boolean().nullable(),

    enabled: EnabledSchema,
    firewallEnabled: EnabledSchema,
  })
  .superRefine((data, ctx) => {
    if (data.headerProtectionKey === null) {
      for (const header of ['h1', 'h2', 'h3', 'h4'] as const) {
        const value = data[header];

        if (
          value !== null &&
          !HWithoutHeaderProtectionSchema.safeParse(value).success
        ) {
          ctx.addIssue({
            code: 'custom',
            path: [header],
            message: t('validation.messages.validNumberRange'),
          });
        }
      }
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

export const InterfaceCidrUpdateSchema = z.object({
  ipv4Cidr: cidr4,
  ipv6Cidr: cidr6,
});

export const DualStackInterfaceUpdateSchema = InterfaceUpdateSchema.safeExtend({
  mtu: Ipv6MtuSchema,
});

export type InterfaceUpdateType = z.infer<typeof InterfaceUpdateSchema>;

export type InterfaceCidrUpdateType = z.infer<typeof InterfaceCidrUpdateSchema>;
