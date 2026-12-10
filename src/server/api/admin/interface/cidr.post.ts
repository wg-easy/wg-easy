import { readValidatedBody } from 'nuxt/server';

import * as vpnSettings from '#server/features/vpn/interface';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod } from '#server/http/validation';
import { interfaceCidrSchema } from '#shared/contracts/interface';
import { WG_ENV } from '#server/utils/config';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const data = await readValidatedBody(
    event,
    validateZod(interfaceCidrSchema(!WG_ENV.DISABLE_IPV6), event)
  );

  await vpnSettings.updateCidr(user, data);
  return { success: true };
});
