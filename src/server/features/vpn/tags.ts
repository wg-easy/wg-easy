import { createError } from 'nuxt/server';

import { authorize, authorizeClient, type Actor } from './policies';

import { getDatabase } from '#db';
import type { Repositories } from '#db/store';
import type {
  TagClientType,
  TagCreateType,
  TagUpdateType,
} from '#shared/contracts/tag';

// Tags only organize clients, so changes never touch the WireGuard config.

function duplicateName() {
  return createError({
    status: 409,
    statusText: 'Tag with this name already exists',
  });
}

async function assertUniqueName(
  tx: Repositories,
  name: string,
  excludeId?: number
) {
  if (await tx.tags.findByName(name, excludeId)) {
    throw duplicateName();
  }
}

/** A concurrent save can pass assertUniqueName and still hit the index. */
function rethrowDuplicateName(error: unknown): never {
  const cause = error instanceof Error ? error.cause : undefined;
  if (
    cause instanceof Error &&
    'extendedCode' in cause &&
    cause.extendedCode === 'SQLITE_CONSTRAINT_UNIQUE'
  ) {
    throw duplicateName();
  }
  throw error;
}

async function assertExists(tx: Repositories, tagId: number) {
  if (!(await tx.tags.get(tagId))) {
    throw createError({ status: 404, statusText: 'Tag not found' });
  }
}

export function list(actor: Actor) {
  authorize(actor, 'tags', 'view');
  return getDatabase().tags.getAll();
}

export function create(actor: Actor, data: TagCreateType) {
  authorize(actor, 'tags', 'create');
  return getDatabase()
    .transaction(async (tx) => {
      await assertUniqueName(tx, data.name);
      const [created] = await tx.tags.insert(data);
      return created!.id;
    })
    .catch(rethrowDuplicateName);
}

export function update(actor: Actor, tagId: number, data: TagUpdateType) {
  authorize(actor, 'tags', 'update');
  return getDatabase()
    .transaction(async (tx) => {
      await assertExists(tx, tagId);
      await assertUniqueName(tx, data.name, tagId);
      await tx.tags.update(tagId, data);
    })
    .catch(rethrowDuplicateName);
}

/**
 * Adds or removes one client's assignment. Only the assignment is written, so
 * it cannot overwrite client settings changed since the caller loaded them.
 */
export function setClientAssignment(
  actor: Actor,
  { tagId, clientId }: TagClientType,
  assigned: boolean
) {
  authorize(actor, 'tags', 'update');
  return getDatabase().transaction(async (tx) => {
    authorizeClient(actor, 'update', await tx.clients.getPublic(clientId));
    await assertExists(tx, tagId);
    if (assigned) {
      await tx.tags.assignClient(tagId, clientId);
    } else {
      await tx.tags.unassignClient(tagId, clientId);
    }
  });
}

export function remove(actor: Actor, tagId: number) {
  authorize(actor, 'tags', 'delete');
  return getDatabase().transaction(async (tx) => {
    await assertExists(tx, tagId);
    // Assignments are removed by the client_tags foreign key cascade.
    await tx.tags.delete(tagId);
  });
}
