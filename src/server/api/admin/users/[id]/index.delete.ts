import { readValidatedBody } from 'nuxt/server';

import * as admin from '#server/features/identity/admin';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import {
  AdminUserDeleteSchema,
  AdminUserGetSchema,
} from '#shared/contracts/user';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { id } = await getValidatedRouterParams(
    event,
    validateZod(AdminUserGetSchema, event)
  );
  const options = await readValidatedBody(
    event,
    validateZod(AdminUserDeleteSchema, event)
  );
  await admin.remove(user, id, options);
  return { success: true };
});
