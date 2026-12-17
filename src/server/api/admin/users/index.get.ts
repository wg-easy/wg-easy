import { getValidatedQuery } from 'nuxt/server';

import * as admin from '#server/features/identity/admin';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod } from '#server/http/validation';
import { AdminUserQuerySchema } from '#shared/contracts/user';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const query = await getValidatedQuery(
    event,
    validateZod(AdminUserQuerySchema, event)
  );
  return admin.list(user, query);
});
