import { isDeepStrictEqual } from 'node:util';

import { readValidatedBody } from 'nuxt/server';
import { z } from 'zod';

import * as clients from '#server/features/vpn/clients';
import { withoutIpv6Sites } from '#server/features/vpn/tunnelSettings';
import { WG_ENV } from '#server/utils/config';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import { validateTunnelUpdate } from '#server/http/tunnelSettings';
import { ClientGetSchema, clientUpdateSchemas } from '#shared/contracts/client';

// A full form can echo routes or firewall rules saved by an older version.
const submittedList = z.array(z.string());
const submittedRules = {
  allowedIps: submittedList.nullable(),
  firewallIps: submittedList.nullable(),
  serverAllowedIps: submittedList,
};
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
    const sites =
      WG_ENV.DISABLE_IPV6 &&
      isDeepStrictEqual(data.serverAllowedIps, saved.serverAllowedIps)
        ? withoutIpv6Sites(data.serverAllowedIps)
        : data.serverAllowedIps;
    await validateZod(
      clientUpdateSchemas.wireguard.shape.serverAllowedIps,
      event
    )(sites);
    if (!isDeepStrictEqual(data.allowedIps, saved.allowedIps)) {
      await validateZod(
        clientUpdateSchemas.wireguard.shape.allowedIps,
        event
      )(data.allowedIps);
    }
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
