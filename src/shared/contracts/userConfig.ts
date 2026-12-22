import z from 'zod';

import {
  AllowedIpEntrySchema,
  DnsSchema,
  ClientISchema,
  JcSchema,
  JmaxSchema,
  JminSchema,
  MtuSchema,
  PersistentKeepaliveSchema,
  PortSchema,
  checkJunkSizes,
  safeStringRefine,
  t,
} from '#shared/contracts/validation';

const host = z
  .string({ message: t('validation.userConfig.host') })
  .min(1, t('validation.userConfig.host'))
  .pipe(safeStringRefine);

export const UserConfigSetupSchema = z.object({
  host: host,
  port: PortSchema,
});

const wireGuardUserConfigUpdateSchema = UserConfigSetupSchema.extend({
  defaultMtu: MtuSchema,
  defaultPersistentKeepalive: PersistentKeepaliveSchema,
  defaultGeneratePreSharedKey: z.boolean(),
  defaultDns: DnsSchema,
  defaultAllowedIps: z.array(AllowedIpEntrySchema, {
    message: t('validation.allowedIps'),
  }),
});

export const UserConfigUpdateSchema = wireGuardUserConfigUpdateSchema
  .extend({
    defaultJC: JcSchema,
    defaultJMin: JminSchema,
    defaultJMax: JmaxSchema,
    defaultI1: ClientISchema,
    defaultI2: ClientISchema,
    defaultI3: ClientISchema,
    defaultI4: ClientISchema,
    defaultI5: ClientISchema,
  })
  .superRefine(({ defaultJMin, defaultJMax }, ctx) =>
    checkJunkSizes(defaultJMin, defaultJMax, ctx, 'defaultJMax')
  );

export const userConfigUpdateSchemas = {
  wireguard: wireGuardUserConfigUpdateSchema,
  amneziawg: UserConfigUpdateSchema,
};

export type UserConfigUpdateType = z.infer<
  typeof wireGuardUserConfigUpdateSchema | typeof UserConfigUpdateSchema
>;
