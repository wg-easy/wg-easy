import { readValidatedBody } from 'nuxt/server';

import * as vpnSettings from '#server/features/vpn/interface';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateTunnelUpdate } from '#server/http/tunnelSettings';
import { userConfigUpdateSchemas } from '#shared/contracts/userConfig';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { data, checkSaved } = await readValidatedBody(
    event,
    validateTunnelUpdate(userConfigUpdateSchemas, event)
  );
  await vpnSettings.updateDefaults(user, data, checkSaved);
  return { success: true };
});
