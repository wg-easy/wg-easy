import { readValidatedBody } from 'nuxt/server';
import z from 'zod';

import * as clients from '#server/features/vpn/clients';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import { savedJunk, validateTunnelUpdate } from '#server/http/tunnelSettings';
import { ClientGetSchema, clientUpdateSchemas } from '#shared/contracts/client';
import { t } from '#shared/contracts/validation';

// Full forms echo legacy expiry strings. Validate changed values against
// the authorized row in the transaction.
const savedExpiry = {
  expiresAt: z
    .string({ message: t('validation.client.expiresAtInvalid') })
    .nullable(),
};
const updateSchemas = {
  wireguard: clientUpdateSchemas.wireguard.extend(savedExpiry),
  amneziawg: clientUpdateSchemas.amneziawg.safeExtend(savedExpiry),
  savedAmnezia: z.object({
    ...clientUpdateSchemas.amneziawg.shape,
    ...savedExpiry,
    ...savedJunk,
  }),
};
const changedExpiry = clientUpdateSchemas.wireguard.pick({ expiresAt: true });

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
    await checkSaved?.(saved);
  });

  return { success: true };
});
