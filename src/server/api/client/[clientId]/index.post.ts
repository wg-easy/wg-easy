import { readValidatedBody } from 'nuxt/server';
import z from 'zod';

import * as clients from '#server/features/vpn/clients';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import { validateTunnelUpdate } from '#server/http/tunnelSettings';
import { ClientGetSchema, clientUpdateSchemas } from '#shared/contracts/client';
import { AllowedIpEntrySchema, t } from '#shared/contracts/validation';

// Full forms echo legacy expiry strings and explicit empty route lists.
// Validate a changed value against the authorized row in the transaction.
const savedFields = {
  expiresAt: z
    .string({ message: t('validation.client.expiresAtInvalid') })
    .nullable(),
  allowedIps: z
    .array(AllowedIpEntrySchema, { message: t('validation.allowedIps') })
    .nullable(),
};
const updateSchemas = {
  wireguard: clientUpdateSchemas.wireguard.extend(savedFields),
  amneziawg: clientUpdateSchemas.amneziawg.safeExtend(savedFields),
  // Older versions accepted a fractional Jc. The authorized row must
  // match before the validator allows a form to echo it unchanged.
  savedAmnezia: clientUpdateSchemas.amneziawg.safeExtend({
    ...savedFields,
    jC: z.number().min(1).max(128).nullable(),
  }),
};
const changedExpiry = clientUpdateSchemas.wireguard.pick({ expiresAt: true });
const changedRoutes = clientUpdateSchemas.wireguard.pick({ allowedIps: true });

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { clientId } = await getValidatedRouterParams(
    event,
    validateZod(ClientGetSchema, event)
  );

  const { data, checkSaved } = await readValidatedBody(
    event,
    validateTunnelUpdate(updateSchemas, event)
  );

  await clients.update(user, clientId, data, async (saved) => {
    if (data.expiresAt !== saved.expiresAt) {
      await validateZod(changedExpiry, event)(data);
    }
    if (
      data.allowedIps?.length === 0 &&
      !(Array.isArray(saved.allowedIps) && saved.allowedIps.length === 0)
    ) {
      await validateZod(changedRoutes, event)(data);
    }
    await checkSaved?.(saved);
  });

  return { success: true };
});
