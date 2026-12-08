import z from 'zod';

import {
  AllowedIpEntrySchema,
  DnsSchema,
  ISchema,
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
    defaultI1: ISchema,
    defaultI2: ISchema,
    defaultI3: ISchema,
    defaultI4: ISchema,
    defaultI5: ISchema,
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
