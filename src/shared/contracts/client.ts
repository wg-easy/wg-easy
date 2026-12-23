import z from 'zod';
import { isIPv4, isIPv6 } from 'is-ip';

import { clientBulkActions } from '#shared/utils/clientBulk';
import { wireGuardKeyPattern, zeroWireGuardKey } from '#shared/utils/wireguard';
import {
  clientExpiryFilters,
  clientSortFields,
  clientStatusFilters,
} from '#shared/utils/clientList';
import {
  EndpointSchema,
  AllowedIpEntrySchema,
  AllowedIpsSchema,
  AwgRangeSchema,
  DnsSchema,
  EnabledSchema,
  FirewallIpsSchema,
  HookSchema,
  ClientISchema,
  JcSchema,
  JmaxSchema,
  JminSchema,
  MtuSchema,
  PersistentKeepaliveSchema,
  checkJunkSizes,
  controlStringRefine,
  safeStringRefine,
  t,
} from '#shared/contracts/validation';

const name = z
  .string({ message: t('validation.client.name') })
  .min(1, t('validation.client.name'))
  .pipe(safeStringRefine)
  .pipe(controlStringRefine);

// Keep legacy date-only expirations; timestamps must identify a timezone.
const expiresAt = z
  .union([z.iso.date(), z.iso.datetime({ offset: true })], {
    message: t('validation.client.expiresAtInvalid'),
  })
  .nullable();

const address4 = z
  .string({ message: t('validation.client.address4') })
  .min(1, { message: t('validation.client.address4') })
  .pipe(safeStringRefine)
  .pipe(controlStringRefine)
  .refine((v) => isIPv4(v));

const address6 = z
  .string({ message: t('validation.client.address6') })
  .min(1, { message: t('validation.client.address6') })
  .pipe(safeStringRefine)
  .pipe(controlStringRefine)
  .refine((v) => !v.includes('%') && isIPv6(v));

const serverAllowedIps = z.array(AllowedIpEntrySchema, {
  message: t('validation.client.serverAllowedIps'),
});

const publicKeyError = t('validation.client.publicKey');
// A blank field requests automatic key generation when creating a client.
const publicKeyField = z
  .string()
  .trim()
  .refine(
    (key) =>
      key === '' || (wireGuardKeyPattern.test(key) && key !== zeroWireGuardKey),
    publicKeyError
  );

export const ClientPublicKeySchema = z.object({
  currentPublicKey: z.string().min(1),
  publicKey: publicKeyField.refine((key) => key !== '', publicKeyError),
});

export type ClientPublicKeyChange = z.infer<typeof ClientPublicKeySchema>;

export const ClientKeyModeSchema = z.discriminatedUnion('mode', [
  ClientPublicKeySchema.pick({ currentPublicKey: true }).extend({
    mode: z.literal('managed'),
  }),
  ClientPublicKeySchema.extend({ mode: z.literal('device') }),
]);

export type ClientKeyModeChange = z.infer<typeof ClientKeyModeSchema>;

export const ClientCreateSchema = z.object({
  name: name,
  expiresAt: expiresAt,
  publicKey: publicKeyField.optional(),
});

export type ClientCreateType = z.infer<typeof ClientCreateSchema>;

export const ClientQuerySchema = z.object({
  filter: z.string().pipe(safeStringRefine).optional(),
  sort: z.enum(['asc', 'desc']).optional(),
  status: z.enum(clientStatusFilters).optional(),
  expiry: z.enum(clientExpiryFilters).optional(),
  sortBy: z.enum(clientSortFields).optional(),
  page: z.coerce.number().int().min(1).default(1),
  pageSize: z.coerce.number().int().min(1).max(100).default(25),
});

export type ClientQueryType = z.infer<typeof ClientQuerySchema>;

export const ClientBulkSchema = z.object({
  action: z.enum(clientBulkActions),
  clientIds: z
    .array(z.number().int().positive())
    .min(1)
    .max(100)
    .transform((ids) => [...new Set(ids)]),
});

export type ClientBulkType = z.infer<typeof ClientBulkSchema>;

const wireGuardClientUpdateSchema = z.object({
  name: name,
  enabled: EnabledSchema,
  expiresAt: expiresAt,
  ipv4Address: address4,
  ipv6Address: address6,
  preUp: HookSchema,
  postUp: HookSchema,
  preDown: HookSchema,
  postDown: HookSchema,
  allowedIps: AllowedIpsSchema.nullable(),
  serverAllowedIps: serverAllowedIps,
  firewallIps: FirewallIpsSchema.nullable(),
  mtu: MtuSchema,
  persistentKeepalive: PersistentKeepaliveSchema,
  serverEndpoint: EndpointSchema.nullable(),
  dns: DnsSchema.nullable(),
});

export const AmneziaClientFields = z.object({
  jC: JcSchema,
  jMin: JminSchema,
  jMax: JmaxSchema,
  i1: ClientISchema,
  i2: ClientISchema,
  i3: ClientISchema,
  i4: ClientISchema,
  i5: ClientISchema,
});

export const ClientUpdateSchema = wireGuardClientUpdateSchema
  .extend({
    ...AmneziaClientFields.shape,
    contentPaddingAddition: AwgRangeSchema,
    rekeyAfterTime: AwgRangeSchema,
    rekeyTimeout: AwgRangeSchema,
    rejectAfterTime: AwgRangeSchema,
    keepaliveTimeout: AwgRangeSchema,
    maxHandshakeAttempts: AwgRangeSchema,
    disableCookies: z.boolean().nullable(),
  })
  .superRefine(({ jMin, jMax }, ctx) => checkJunkSizes(jMin, jMax, ctx));

const clientId = z.coerce.number({ message: t('validation.client.id') });

export const ClientGetSchema = z.object({
  clientId: clientId,
});

export const clientUpdateSchemas = {
  wireguard: wireGuardClientUpdateSchema,
  amneziawg: ClientUpdateSchema,
};

export type UpdateClientType = z.infer<
  typeof wireGuardClientUpdateSchema | typeof ClientUpdateSchema
>;
