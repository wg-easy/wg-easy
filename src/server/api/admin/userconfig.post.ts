import { isDeepStrictEqual } from 'node:util';

import { readValidatedBody } from 'nuxt/server';
import { z } from 'zod';

import * as vpnSettings from '#server/features/vpn/interface';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateTunnelUpdate } from '#server/http/tunnelSettings';
import { validateZod } from '#server/http/validation';
import { userConfigUpdateSchemas } from '#shared/contracts/userConfig';

const submittedRoutes = { defaultAllowedIps: z.array(z.string()) };
const defaultsFormSchemas = {
  wireguard: userConfigUpdateSchemas.wireguard.extend(submittedRoutes),
  amneziawg: userConfigUpdateSchemas.amneziawg.safeExtend(submittedRoutes),
};

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { data, checkSaved } = await readValidatedBody(
    event,
    validateTunnelUpdate(defaultsFormSchemas, event)
  );
  await vpnSettings.updateDefaults(user, data, async (saved) => {
    await checkSaved?.(saved);
    if (!isDeepStrictEqual(data.defaultAllowedIps, saved.defaultAllowedIps)) {
      await validateZod(
        userConfigUpdateSchemas.wireguard.shape.defaultAllowedIps,
        event
      )(data.defaultAllowedIps);
    }
  });
  return { success: true };
});
