import { readValidatedBody } from 'nuxt/server';
import z from 'zod';

import * as vpnSettings from '#server/features/vpn/interface';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { savedJunk, validateTunnelUpdate } from '#server/http/tunnelSettings';
import { userConfigUpdateSchemas } from '#shared/contracts/userConfig';

const updateSchemas = {
  ...userConfigUpdateSchemas,
  savedAmnezia: z.object({
    ...userConfigUpdateSchemas.amneziawg.shape,
    defaultJC: savedJunk.jC,
    defaultJMin: savedJunk.jMin,
    defaultJMax: savedJunk.jMax,
  }),
};

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { data, checkSaved } = await readValidatedBody(
    event,
    validateTunnelUpdate(updateSchemas, event)
  );
  await vpnSettings.updateDefaults(user, data, checkSaved);
  return { success: true };
});
