import { readValidatedBody } from 'nuxt/server';

import * as vpnSettings from '#server/features/vpn/interface';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateTunnelUpdate } from '#server/http/tunnelSettings';
import {
  dualStackInterfaceUpdateSchemas,
  interfaceUpdateSchemas,
} from '#shared/contracts/interface';
import { WG_ENV } from '#server/utils/config';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { data, checkSaved } = await readValidatedBody(
    event,
    validateTunnelUpdate(
      WG_ENV.DISABLE_IPV6
        ? interfaceUpdateSchemas
        : dualStackInterfaceUpdateSchemas,
      event
    )
  );

  await vpnSettings.update(user, data, checkSaved);
  return { success: true };
});
