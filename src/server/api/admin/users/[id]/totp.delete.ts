import * as admin from '#server/features/identity/admin';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import { AdminUserGetSchema } from '#shared/contracts/user';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const { id } = await getValidatedRouterParams(
    event,
    validateZod(AdminUserGetSchema, event)
  );
  await admin.resetTotp(user, id);
  return { success: true };
});
