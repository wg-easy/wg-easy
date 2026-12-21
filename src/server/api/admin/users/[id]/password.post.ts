import { readValidatedBody } from 'nuxt/server';

import * as admin from '#server/features/identity/admin';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import {
  AdminUserGetSchema,
  AdminUserPasswordSchema,
} from '#shared/contracts/user';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { id } = await getValidatedRouterParams(
    event,
    validateZod(AdminUserGetSchema, event)
  );
  const { newPassword } = await readValidatedBody(
    event,
    validateZod(AdminUserPasswordSchema, event)
  );
  await admin.resetPassword(user, id, newPassword);
  return { success: true };
});
