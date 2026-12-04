import { isDeepStrictEqual } from 'node:util';

import { readValidatedBody } from 'nuxt/server';
import { z } from 'zod';

import * as clients from '#server/features/vpn/clients';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import { validateTunnelUpdate } from '#server/http/tunnelSettings';
import { ClientGetSchema, clientUpdateSchemas } from '#shared/contracts/client';

// A full client form can echo a firewall override saved by an older version.
// Validate destinations against the current filter mode in the write transaction.
const submittedRules = { firewallIps: z.array(z.string()).nullable() };
const clientFormSchemas = {
  wireguard: clientUpdateSchemas.wireguard.extend(submittedRules),
  amneziawg: clientUpdateSchemas.amneziawg.safeExtend(submittedRules),
};

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { clientId } = await getValidatedRouterParams(
    event,
    validateZod(ClientGetSchema, event)
  );

  const { data, checkSaved } = await readValidatedBody(
    event,
    validateTunnelUpdate(clientFormSchemas, event)
  );

  await clients.update(user, clientId, data, async (saved, firewallEnabled) => {
    await checkSaved?.(saved);
    if (
      firewallEnabled ||
      !isDeepStrictEqual(data.firewallIps, saved.firewallIps)
    ) {
      await validateZod(
        clientUpdateSchemas.wireguard.shape.firewallIps,
        event
      )(data.firewallIps);
    }
  });

  return { success: true };
});
