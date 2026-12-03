import type { RequestEvent } from 'nuxt/server';
import type { ZodType } from 'zod';

import { validateZod } from '#server/http/validation';
import { WG_ENV } from '#server/utils/config';

export function validateTunnelUpdate<Common, Full extends Common>(
  schemas: { wireguard: ZodType<Common>; amneziawg: ZodType<Full> },
  event: RequestEvent
) {
  if (WG_ENV.WG_KIND === 'amneziawg') {
    return validateZod(schemas.amneziawg, event);
  }
  const validateCommon = validateZod(schemas.wireguard, event);
  return (data: unknown) => {
    // API clients can prepare valid AmneziaWG settings before switching drivers.
    // Older hidden settings can be invalid. Leave those columns out of the write.
    const full = schemas.amneziawg.safeParse(data);
    return full.success ? full.data : validateCommon(data);
  };
}
