import { readValidatedBody } from 'nuxt/server';

import * as admin from '#server/features/identity/admin';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod } from '#server/http/validation';
import { AdminUserCreateSchema } from '#shared/contracts/user';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const data = await readValidatedBody(
    event,
    validateZod(AdminUserCreateSchema, event)
  );
  const id = await admin.create(user, data);
  return { success: true, id };
});
