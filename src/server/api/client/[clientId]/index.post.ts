import { isDeepStrictEqual } from 'node:util';

import { readValidatedBody } from 'nuxt/server';
import { z } from 'zod';

import * as clients from '#server/features/vpn/clients';
import {
  savedSiteRoutes,
  withoutIpv6FirewallRules,
} from '#server/features/vpn/tunnelSettings';
import { WG_ENV } from '#server/utils/config';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import { validateTunnelUpdate } from '#server/http/tunnelSettings';
import { ClientGetSchema, clientUpdateSchemas } from '#shared/contracts/client';
import { SavedEndpointSchema } from '#shared/contracts/validation';

// A full form can echo endpoints, routes or rules saved by an older version.
const submittedList = z.array(z.string());
const submittedFields = {
  serverEndpoint: SavedEndpointSchema.nullable(),
  allowedIps: submittedList.nullable(),
  firewallIps: submittedList.nullable(),
  serverAllowedIps: submittedList,
};
const clientFormSchemas = {
  wireguard: clientUpdateSchemas.wireguard.extend(submittedFields),
  amneziawg: clientUpdateSchemas.amneziawg.safeExtend(submittedFields),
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
    if (data.serverEndpoint !== saved.serverEndpoint) {
      await validateZod(
        clientUpdateSchemas.wireguard.shape.serverEndpoint,
        event
      )(data.serverEndpoint);
    }
    const sites = isDeepStrictEqual(
      data.serverAllowedIps,
      saved.serverAllowedIps
    )
      ? savedSiteRoutes(data.serverAllowedIps, !WG_ENV.DISABLE_IPV6).sites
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
    const changedRules = !isDeepStrictEqual(
      data.firewallIps,
      saved.firewallIps
    );
    if (firewallEnabled || changedRules) {
      const rules =
        WG_ENV.DISABLE_IPV6 && !changedRules && data.firewallIps
          ? withoutIpv6FirewallRules(data.firewallIps)
          : data.firewallIps;
      await validateZod(
        clientUpdateSchemas.wireguard.shape.firewallIps,
        event
      )(rules);
    }
  });

  return { success: true };
});
