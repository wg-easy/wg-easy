import { createError } from 'nuxt/server';

import { WG_ENV } from '#server/utils/config';
import { hashPassword } from '#server/utils/password';
import { getDatabase } from '#db';
import type { Repositories } from '#db/store';
import type { Actor } from '#shared/contracts/identity';
import type {
  AdminUserCreateType,
  AdminUserDeleteType,
  AdminUserQueryType,
  AdminUserUpdateType,
} from '#shared/contracts/user';
import { roles } from '#shared/utils/permissions';
import { authorize } from '#server/features/authorization';

function conflict(statusText: string) {
  return createError({ status: 409, statusText });
}

async function requireUser(users: Repositories['users'], id: number) {
  const user = await users.get(id);
  if (!user) {
    throw createError({ status: 404, statusText: 'User not found' });
  }
  return user;
}

function assertNotSelf(actor: Actor, id: number, what: string) {
  if (actor.id === id) {
    throw conflict(`You cannot ${what} your own account`);
  }
}

/**
 * Re-checked inside the write transaction so two administrators cannot
 * remove each other concurrently and leave the instance without one.
 */
async function assertAnotherAdmin(
  users: Repositories['users'],
  target: { id: number; role: number; enabled: boolean }
) {
  if (target.role !== roles.ADMIN || !target.enabled) {
    return;
  }
  if ((await users.countEnabledAdmins()) <= 1) {
    throw conflict('At least one enabled administrator is required');
  }
}

/**
 * Re-checked inside each write transaction: the role captured at request
 * entry may have been withdrawn by another administrator since.
 */
async function assertActorIsAdmin(users: Repositories['users'], actor: Actor) {
  const current = await users.get(actor.id);
  if (!current || !current.enabled || current.role !== roles.ADMIN) {
    throw createError({ status: 403, statusText: 'Forbidden' });
  }
}
async function assertUniqueEmail(
  users: Repositories['users'],
  email: string | null,
  exceptId?: number
) {
  if (email === null) {
    return;
  }
  const existing = await users.getByEmail(email);
  if (existing && existing.id !== exceptId) {
    throw conflict('Email is already in use');
  }
}

export async function list(actor: Actor, query: AdminUserQueryType) {
  authorize(actor, 'users', 'list');
  return getDatabase().users.getPage(query);
}

export async function create(actor: Actor, data: AdminUserCreateType) {
  authorize(actor, 'users', 'create');
  const password = data.password ? await hashPassword(data.password) : null;
  return getDatabase().transaction(async ({ users }) => {
    await assertActorIsAdmin(users, actor);
    if (await users.getByUsername(data.username)) {
      throw conflict('Username is already in use');
    }
    await assertUniqueEmail(users, data.email);
    const [created] = await users.insert({
      username: data.username,
      name: data.name,
      email: data.email,
      role: data.role,
      password,
      totpVerified: false,
      enabled: true,
    });
    return created!.id;
  });
}

export async function update(
  actor: Actor,
  id: number,
  data: AdminUserUpdateType
) {
  authorize(actor, 'users', 'update');
  await getDatabase().transaction(async ({ users }) => {
    await assertActorIsAdmin(users, actor);
    const user = await requireUser(users, id);
    if (data.role !== user.role) {
      assertNotSelf(actor, id, 'change the role of');
      await assertAnotherAdmin(users, user);
    }
    await assertUniqueEmail(users, data.email, id);
    // Keep at least one way to sign in: a password, an OAuth link, or an
    // email that can be matched by OAuth provisioning.
    if (
      data.email === null &&
      user.password === null &&
      !(user.oauthProvider && user.oauthId)
    ) {
      throw conflict('The user would have no way to sign in');
    }
    await users.update(id, data);
    // The role is read on every request, but a role change should still
    // end the user's sessions so stale clients re-authenticate.
    if (data.role !== user.role) {
      await users.revokeSessions(id);
    }
  });
}

export async function setEnabled(actor: Actor, id: number, enabled: boolean) {
  authorize(actor, 'users', 'update');
  await getDatabase().transaction(async ({ users }) => {
    await assertActorIsAdmin(users, actor);
    const user = await requireUser(users, id);
    if (user.enabled === enabled) {
      return;
    }
    if (!enabled) {
      assertNotSelf(actor, id, 'disable');
      await assertAnotherAdmin(users, user);
    }
    await users.update(id, { enabled });
    if (!enabled) {
      await users.revokeSessions(id);
    }
  });
}

export async function resetPassword(
  actor: Actor,
  id: number,
  newPassword: string
) {
  authorize(actor, 'users', 'update');
  const password = await hashPassword(newPassword);
  await getDatabase().transaction(async ({ users }) => {
    await assertActorIsAdmin(users, actor);
    await requireUser(users, id);
    await users.update(id, { password });
    await users.revokeSessions(id);
  });
}

export async function resetTotp(actor: Actor, id: number) {
  authorize(actor, 'users', 'update');
  await getDatabase().transaction(async ({ users }) => {
    await assertActorIsAdmin(users, actor);
    const user = await requireUser(users, id);
    if (!user.totpVerified) {
      throw conflict('TOTP is not enabled');
    }
    await users.update(id, { totpKey: null, totpVerified: false });
    await users.revokeSessions(id);
  });
}

/**
 * Behaviour for a user who still owns clients is configured in the general
 * settings: `block` refuses, `reassign` moves the clients first.
 */
export async function remove(
  actor: Actor,
  id: number,
  options: AdminUserDeleteType
) {
  authorize(actor, 'users', 'delete');
  assertNotSelf(actor, id, 'delete');
  await getDatabase().transaction(async ({ users, general }) => {
    await assertActorIsAdmin(users, actor);
    const user = await requireUser(users, id);
    // Deleting the account would let the same OAuth identity or email register
    // again as an administrator, so disabling is the only safe option here.
    if (
      WG_ENV.OAUTH_AUTO_REGISTER &&
      ((user.oauthProvider && user.oauthId) || user.email)
    ) {
      throw conflict(
        'Users with an OAuth link or an email cannot be deleted while auto-registration is enabled. Disable the user instead.'
      );
    }
    await assertAnotherAdmin(users, user);

    const clientCount = await users.countClients(id);
    if (clientCount > 0) {
      if ((await general.getUserDeletePolicy()) === 'block') {
        throw conflict(
          `User owns ${clientCount} client(s). Reassign or delete them first.`
        );
      }
      const targetId = options?.reassignTo ?? actor.id;
      if (targetId === id) {
        throw conflict('Clients cannot be reassigned to the deleted user');
      }
      const target = await requireUser(users, targetId);
      if (!target.enabled) {
        throw conflict('Clients cannot be reassigned to a disabled user');
      }
      await users.reassignClients(id, targetId);
    }
    await users.delete(id);
  });
}
