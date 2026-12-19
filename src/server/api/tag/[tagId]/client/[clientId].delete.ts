import * as tags from '#server/features/vpn/tags';
import { defineAuthenticatedEventHandler } from '#server/utils/handler';
import { validateZod, getValidatedRouterParams } from '#server/http/validation';
import { TagClientSchema } from '#shared/contracts/tag';

export default defineAuthenticatedEventHandler(async ({ event, user }) => {
  const params = await getValidatedRouterParams(
    event,
    validateZod(TagClientSchema, event)
  );

  await tags.setClientAssignment(user, params, false);
  return { success: true };
});
