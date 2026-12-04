import {
  defineEventHandler,
  getRequestURL,
  sendRedirect,
  useRuntimeConfig,
} from 'nuxt/server';

import { status } from '#server/features/setup';
import { setupRedirect } from '#shared/utils/setupRedirect';

export default defineEventHandler(async (event) => {
  const { pathname } = getRequestURL(event);
  const base = useRuntimeConfig().app.baseURL.replace(/\/$/, '');
  const path =
    pathname === base || pathname.startsWith(`${base}/`)
      ? pathname.slice(base.length) || '/'
      : pathname;
  if (path.startsWith('/api/') || path.startsWith('/_i18n/')) {
    return;
  }

  const { step } = await status();
  event.context.setupStep = step;
  const redirect = setupRedirect(path, step);
  if (redirect) {
    return sendRedirect(event, `${base}${redirect}`, 302);
  }
});
