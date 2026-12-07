import { readValidatedBody } from 'nuxt/server';
import { z } from 'zod';

import * as vpnSettings from '#server/features/vpn/interface';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateTunnelUpdate } from '#server/http/tunnelSettings';
import { validateZod } from '#server/http/validation';
import {
  dualStackInterfaceUpdateSchemas,
  interfaceUpdateSchemas,
} from '#shared/contracts/interface';
import { ISchema, KeySchema, SavedISchema } from '#shared/contracts/validation';
import { WG_ENV } from '#server/utils/config';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const schemas = WG_ENV.DISABLE_IPV6
    ? interfaceUpdateSchemas
    : dualStackInterfaceUpdateSchemas;
  const { data, checkSaved } = await readValidatedBody(
    event,
    validateTunnelUpdate(
      {
        wireguard: schemas.wireguard,
        amneziawg: schemas.amneziawg.safeExtend({
          headerProtectionKey: KeySchema,
          i1: SavedISchema,
          i2: SavedISchema,
          i3: SavedISchema,
          i4: SavedISchema,
          i5: SavedISchema,
        }),
      },
      event
    )
  );

  await vpnSettings.update(user, data, async (saved) => {
    await checkSaved?.(saved);
    if ('i1' in data) {
      for (const field of ['i1', 'i2', 'i3', 'i4', 'i5'] as const) {
        if (data[field] !== saved[field]) {
          await validateZod(z.object({ [field]: ISchema }), event)(data);
        }
      }
    }
    // A full form can echo the all-zero key accepted by 15.5.
    if (
      'headerProtectionKey' in data &&
      data.headerProtectionKey !== saved.headerProtectionKey
    ) {
      await validateZod(
        schemas.amneziawg.shape.headerProtectionKey,
        event
      )(data.headerProtectionKey);
    }
  });
  return { success: true };
});
