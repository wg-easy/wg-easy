import { readValidatedBody } from 'nuxt/server';

import * as admin from '#server/features/identity/admin';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import {
  AdminUserGetSchema,
  AdminUserUpdateSchema,
} from '#shared/contracts/user';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { id } = await getValidatedRouterParams(
    event,
    validateZod(AdminUserGetSchema, event)
  );
  const data = await readValidatedBody(
    event,
    validateZod(AdminUserUpdateSchema, event)
  );
  await admin.update(user, id, data);
  return { success: true };
});
