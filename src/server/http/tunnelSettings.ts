import type { RequestEvent } from 'nuxt/server';
import type { ZodType } from 'zod';

import { validateZod } from '#server/http/validation';
import { WG_ENV } from '#server/utils/config';
import type { CheckSavedSettings } from '#server/features/vpn/tunnelSettings';

type SettingsSchema<T> = ZodType<T> & { shape: Record<string, unknown> };

export function validateTunnelUpdate<
  Common extends object,
  Full extends Common,
>(
  schemas: {
    wireguard: SettingsSchema<Common>;
    amneziawg: SettingsSchema<Full>;
  },
  event: RequestEvent
) {
  const validateFull = validateZod(schemas.amneziawg, event);
  return async (
    input: unknown
  ): Promise<{ data: Common | Full; checkSaved?: CheckSavedSettings }> => {
    if (WG_ENV.WG_KIND === 'amneziawg') {
      return { data: await validateFull(input) };
    }
    // API clients can prepare valid AmneziaWG settings before switching drivers.
    const full = schemas.amneziawg.safeParse(input);
    if (full.success) {
      return { data: full.data };
    }
    const data = await validateZod(schemas.wireguard, event)(input);
    const fields = Object.entries(input as Record<string, unknown>).filter(
      ([key]) =>
        Object.hasOwn(schemas.amneziawg.shape, key) &&
        !Object.hasOwn(schemas.wireguard.shape, key)
    );
    if (!fields.length) {
      return { data };
    }
    // A full form can echo old invalid fields. Compare them to the authorized
    // row in the write transaction before omitting them from the update.
    return {
      data,
      async checkSaved(saved) {
        if (fields.some(([key, value]) => value !== saved[key])) {
          await validateFull(input);
        }
      },
    };
  };
}
