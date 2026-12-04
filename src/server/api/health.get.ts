import { defineEventHandler } from 'nuxt/server';

import { tunnelReady } from '#server/features/vpn/lifecycle';

export default defineEventHandler(async () => {
  return new Response(null, {
    status: (await tunnelReady()) ? 204 : 503,
    headers: { 'Cache-Control': 'no-store' },
  });
});
