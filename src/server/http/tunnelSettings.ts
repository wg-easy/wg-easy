import type { RequestEvent } from 'nuxt/server';
import { z, type ZodType } from 'zod';

import { validateZod } from '#server/http/validation';
import { WG_ENV } from '#server/utils/config';
import type { CheckSavedSettings } from '#server/features/vpn/tunnelSettings';
import { validJunkSizes } from '#shared/contracts/validation';

// Older forms allowed fractional junk settings on clients and defaults.
// Use only with validateTunnelUpdate's authorized, unchanged-value check.
export const savedJunk = {
  jC: z.number().min(1).max(128).nullable(),
  jMin: z.number().max(1279).nullable(),
  jMax: z.number().max(1280).nullable(),
};

type JunkBounds =
  | { jMin: number | null; jMax: number | null }
  | { defaultJMin: number | null; defaultJMax: number | null };

type SettingsSchema<T> = ZodType<T> & { shape: Record<string, unknown> };

export function validateTunnelUpdate<
  Common extends object,
  Full extends Common,
>(
  schemas: {
    wireguard: SettingsSchema<Common>;
    amneziawg: SettingsSchema<Full>;
    savedAmnezia?: ZodType<Full & JunkBounds>;
  },
  event: RequestEvent
) {
  const validateFull = validateZod(schemas.amneziawg, event);
  return async (
    input: unknown
  ): Promise<{ data: Common | Full; checkSaved?: CheckSavedSettings }> => {
    const full = schemas.amneziawg.safeParse(input);
    if (full.success) {
      return { data: full.data };
    }
    if (WG_ENV.WG_KIND === 'amneziawg') {
      const legacy = schemas.savedAmnezia?.safeParse(input);
      if (legacy?.success) {
        const { data } = legacy;
        const fields = full.error.issues.map((issue) => String(issue.path[0]));
        // 15.5 accepted the bounds independently. A fractional bound
        // skips Zod's size comparison, so verify both before retaining it.
        const defaults = 'defaultJMin' in data;
        const min = defaults ? data.defaultJMin : data.jMin;
        const max = defaults ? data.defaultJMax : data.jMax;
        if (!validJunkSizes(min, max)) {
          if (Number.isInteger(min ?? 0) && Number.isInteger(max ?? 0)) {
            return { data: await validateFull(input) };
          }
          fields.push(
            ...(defaults ? ['defaultJMin', 'defaultJMax'] : ['jMin', 'jMax'])
          );
        }
        return {
          data,
          async checkSaved(saved) {
            if (
              fields.some(
                (key) => (input as Record<string, unknown>)[key] !== saved[key]
              )
            ) {
              await validateFull(input);
            }
          },
        };
      }
      return { data: await validateFull(input) };
    }
    // API clients can prepare valid AmneziaWG settings before switching drivers.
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
