import { readValidatedBody } from 'nuxt/server';

import * as admin from '#server/features/identity/admin';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import {
  AdminUserEnabledSchema,
  AdminUserGetSchema,
} from '#shared/contracts/user';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { id } = await getValidatedRouterParams(
    event,
    validateZod(AdminUserGetSchema, event)
  );
  const { enabled } = await readValidatedBody(
    event,
    validateZod(AdminUserEnabledSchema, event)
  );
  await admin.setEnabled(user, id, enabled);
  return { success: true };
});
