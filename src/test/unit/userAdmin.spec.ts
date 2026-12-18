import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest';

import { requestEvent } from '../helpers/request';
import { databaseFixture } from '../helpers/database';
import { resetCryptoMocks } from '../helpers/crypto';

import * as admin from '#server/features/identity/admin';
import * as identity from '#server/features/identity';
import listUsers from '#server/api/admin/users/index.get';
import createUser from '#server/api/admin/users/index.post';
import updateUser from '#server/api/admin/users/[id]/index.post';
import deleteUser from '#server/api/admin/users/[id]/index.delete';
import * as schema from '#db/schema';
import { hasPermissions, roles } from '#shared/utils/permissions';
import { WG_ENV } from '#server/utils/config';

const { getCurrentUser } = vi.hoisted(() => ({ getCurrentUser: vi.fn() }));

vi.mock('#server/features/identity/session', () => ({ getCurrentUser }));
vi.mock('#server/utils/config', () => ({ WG_ENV: {} }));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));

const adminActor = { id: 1, role: roles.ADMIN };
const clientActor = { id: 2, role: roles.CLIENT };
const page = { page: 1, pageSize: 25 };

const newUser = {
  username: 'bob',
  name: 'Bob',
  email: 'bob@example.com',
  role: roles.CLIENT,
  password: 'a-long-password',
};

let fixture: Awaited<ReturnType<typeof databaseFixture>>;

beforeEach(async () => {
  fixture = await databaseFixture();
  await fixture.store.general.update({ setupStep: 0 });
  resetCryptoMocks().hashPassword.mockImplementation(
    async (value: string) => `hash:${value}`
  );
  getCurrentUser.mockResolvedValue(adminActor);
  await fixture.store.users.insert({
    id: 1,
    username: 'admin',
    name: 'Admin',
    email: 'admin@example.com',
    password: 'hash:old-password',
    role: roles.ADMIN,
    enabled: true,
    totpVerified: false,
  });
});

function json(url: string, method: string, body?: unknown, id?: number) {
  const event = requestEvent(url, {
    method,
    headers: { 'content-type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (id !== undefined) {
    event.context.params = { id: String(id) };
  }
  return event;
}

async function addClient(userId: number) {
  await fixture.db.insert(schema.client).values({
    id: 1,
    userId,
    interfaceId: 'wg0',
    name: 'Client',
    ipv4Address: '10.8.0.2',
    ipv6Address: 'fd00::2',
    publicKey: 'public-key',
    serverAllowedIps: [],
    persistentKeepalive: 0,
    enabled: true,
  });
}

describe('user permissions', () => {
  test('only administrators may manage users', () => {
    for (const action of ['list', 'create', 'update', 'delete'] as const) {
      expect(hasPermissions(adminActor, 'users', action)).toBe(true);
      expect(hasPermissions(clientActor, 'users', action)).toBe(false);
    }
  });

  test('rejects every operation for non-administrators', async () => {
    await expect(admin.list(clientActor, page)).rejects.toMatchObject({
      status: 403,
    });
    await expect(admin.create(clientActor, newUser)).rejects.toMatchObject({
      status: 403,
    });
    await expect(
      admin.update(clientActor, 1, {
        name: 'x',
        email: null,
        role: roles.ADMIN,
      })
    ).rejects.toMatchObject({ status: 403 });
    await expect(admin.setEnabled(clientActor, 1, false)).rejects.toMatchObject(
      { status: 403 }
    );
    await expect(
      admin.resetPassword(clientActor, 1, 'another-password')
    ).rejects.toMatchObject({ status: 403 });
    await expect(admin.resetTotp(clientActor, 1)).rejects.toMatchObject({
      status: 403,
    });
    await expect(admin.remove(clientActor, 1, undefined)).rejects.toMatchObject(
      { status: 403 }
    );
    expect(await fixture.store.users.count()).toBe(1);
  });
});

describe('user listing', () => {
  test('returns users without secrets, with client counts', async () => {
    const id = await admin.create(adminActor, newUser);
    await addClient(id);
    await fixture.store.users.update(id, {
      totpKey: 'secret',
      totpVerified: true,
      oauthProvider: 'oidc',
      oauthId: 'subject',
    });
    const result = await admin.list(adminActor, page);
    expect(result).toMatchObject({ total: 2, page: 1, pageSize: 25 });
    expect(result.users.find((user) => user.id === id)).toMatchObject({
      username: 'bob',
      hasPassword: true,
      totpVerified: true,
      oauthProvider: 'oidc',
      clientCount: 1,
    });
    for (const row of result.users) {
      for (const secret of ['password', 'totpKey', 'oauthId']) {
        expect(row).not.toHaveProperty(secret);
      }
    }
  });

  test('searches name, username and email and treats wildcards literally', async () => {
    await admin.create(adminActor, newUser);
    const total = async (filter: string) =>
      (await admin.list(adminActor, { ...page, filter })).total;
    expect(await total('BOB@')).toBe(1);
    expect(await total('bo')).toBe(1);
    expect(await total('Admin')).toBe(1);
    expect(await total('%')).toBe(0);
    expect(await total('_')).toBe(0);
  });

  test('sorts and paginates', async () => {
    await admin.create(adminActor, newUser);
    await admin.create(adminActor, {
      ...newUser,
      username: 'carol',
      email: 'carol@example.com',
    });
    const usernames = async (query: object) =>
      (await admin.list(adminActor, { ...page, ...query })).users.map(
        (user) => user.username
      );
    expect(await usernames({ sort: 'desc' })).toEqual([
      'carol',
      'bob',
      'admin',
    ]);
    expect(await usernames({ pageSize: 2, page: 2 })).toEqual(['carol']);
    // A page past the end is clamped to the last page.
    expect((await admin.list(adminActor, { page: 9, pageSize: 2 })).page).toBe(
      2
    );
  });
});

describe('user creation and editing', () => {
  test('stores a hashed password and enables the user', async () => {
    const id = await admin.create(adminActor, newUser);
    expect(await fixture.store.users.get(id)).toMatchObject({
      username: 'bob',
      password: 'hash:a-long-password',
      role: roles.CLIENT,
      enabled: true,
      totpVerified: false,
      sessionVersion: 0,
    });
  });

  test('creates an OAuth-only user without a password', async () => {
    const id = await admin.create(adminActor, { ...newUser, password: null });
    expect((await fixture.store.users.get(id))?.password).toBeNull();
  });

  test('rejects duplicate usernames and emails', async () => {
    await admin.create(adminActor, newUser);
    await expect(admin.create(adminActor, newUser)).rejects.toMatchObject({
      status: 409,
    });
    await expect(
      admin.create(adminActor, { ...newUser, username: 'bob2' })
    ).rejects.toMatchObject({ status: 409 });
    await expect(
      admin.update(adminActor, 1, {
        name: 'Admin',
        email: 'bob@example.com',
        role: roles.ADMIN,
      })
    ).rejects.toMatchObject({ status: 409 });
  });

  test('updates profile fields and returns 404 for unknown users', async () => {
    const id = await admin.create(adminActor, newUser);
    await admin.update(adminActor, id, {
      name: 'Robert',
      email: null,
      role: roles.ADMIN,
    });
    expect(await fixture.store.users.get(id)).toMatchObject({
      name: 'Robert',
      email: null,
      role: roles.ADMIN,
    });
    await expect(
      admin.update(adminActor, 99, {
        name: 'x',
        email: null,
        role: roles.ADMIN,
      })
    ).rejects.toMatchObject({ status: 404 });
  });
});

describe('administrator safeguards', () => {
  test('an administrator cannot demote, disable or delete themselves', async () => {
    await admin.create(adminActor, { ...newUser, role: roles.ADMIN });
    await expect(
      admin.update(adminActor, 1, {
        name: 'A',
        email: null,
        role: roles.CLIENT,
      })
    ).rejects.toMatchObject({ status: 409 });
    await expect(admin.setEnabled(adminActor, 1, false)).rejects.toMatchObject({
      status: 409,
    });
    await expect(admin.remove(adminActor, 1, undefined)).rejects.toMatchObject({
      status: 409,
    });
    expect(await fixture.store.users.get(1)).toMatchObject({
      role: roles.ADMIN,
      enabled: true,
    });
  });

  test('the last enabled administrator is always kept', async () => {
    // Simulates two administrators removing each other concurrently: the
    // acting admin is no longer enabled by the time its request commits,
    // so the write is refused before it can touch the target.
    const id = await admin.create(adminActor, {
      ...newUser,
      role: roles.ADMIN,
    });
    await admin.setEnabled(adminActor, id, false);
    const stale = { id, role: roles.ADMIN };
    await expect(
      admin.update(stale, 1, { name: 'A', email: null, role: roles.CLIENT })
    ).rejects.toMatchObject({ status: 403 });
    await expect(admin.setEnabled(stale, 1, false)).rejects.toMatchObject({
      status: 403,
    });
    await expect(admin.remove(stale, 1, undefined)).rejects.toMatchObject({
      status: 403,
    });
    await expect(
      admin.resetPassword(stale, 1, 'another-password')
    ).rejects.toMatchObject({ status: 403 });
    expect(await fixture.store.users.countEnabledAdmins()).toBe(1);
  });
});

describe('session revocation', () => {
  async function bob() {
    const id = await admin.create(adminActor, newUser);
    const version = async () =>
      (await fixture.store.users.get(id))!.sessionVersion;
    return { id, version };
  }

  test('a matching session version is accepted, a stale one is rejected', async () => {
    const { id } = await bob();
    expect(await identity.sessionUser(id, 0)).toMatchObject({ id });
    expect(await identity.sessionUser(id)).toMatchObject({ id });
    await fixture.store.users.revokeSessions(id);
    await expect(identity.sessionUser(id, 0)).rejects.toMatchObject({
      status: 401,
    });
    expect((await fixture.store.users.get(id))?.sessionVersion).toBe(1);
  });

  test('password reset ends sessions and sets the new hash', async () => {
    const { id, version } = await bob();
    await admin.resetPassword(adminActor, id, 'another-password');
    expect((await fixture.store.users.get(id))?.password).toBe(
      'hash:another-password'
    );
    expect(await version()).toBe(1);
  });

  test('2FA reset clears the authenticator and ends sessions', async () => {
    const { id, version } = await bob();
    await expect(admin.resetTotp(adminActor, id)).rejects.toMatchObject({
      status: 409,
    });
    await fixture.store.users.update(id, {
      totpKey: 'key',
      totpVerified: true,
    });
    await admin.resetTotp(adminActor, id);
    expect(await fixture.store.users.get(id)).toMatchObject({
      totpKey: null,
      totpVerified: false,
    });
    expect(await version()).toBe(1);
  });

  test('disabling ends sessions and blocks the user, enabling does not revoke', async () => {
    const { id, version } = await bob();
    await admin.setEnabled(adminActor, id, false);
    expect(await version()).toBe(1);
    await expect(identity.sessionUser(id, 1)).rejects.toMatchObject({
      status: 403,
    });
    await admin.setEnabled(adminActor, id, true);
    expect(await version()).toBe(1);
  });

  test('a role change ends sessions, a profile edit does not', async () => {
    const { id, version } = await bob();
    await admin.update(adminActor, id, {
      name: 'Bobby',
      email: 'bob@example.com',
      role: roles.CLIENT,
    });
    expect(await version()).toBe(0);
    await admin.update(adminActor, id, {
      name: 'Bobby',
      email: 'bob@example.com',
      role: roles.ADMIN,
    });
    expect(await version()).toBe(1);
  });
});

describe('deleting users who own clients', () => {
  test('deletes a user without clients', async () => {
    const id = await admin.create(adminActor, newUser);
    await admin.remove(adminActor, id, undefined);
    expect(await fixture.store.users.get(id)).toBeUndefined();
    await expect(admin.remove(adminActor, id, undefined)).rejects.toMatchObject(
      { status: 404 }
    );
  });

  test('blocks by default and keeps the user and clients', async () => {
    const id = await admin.create(adminActor, newUser);
    await addClient(id);
    expect(await fixture.store.general.getUserDeletePolicy()).toBe('block');
    await expect(admin.remove(adminActor, id, undefined)).rejects.toMatchObject(
      { status: 409 }
    );
    expect(await fixture.store.users.get(id)).toBeDefined();
    expect((await fixture.store.clients.get(1))?.userId).toBe(id);
  });

  test('reassigns to the acting administrator when configured', async () => {
    const id = await admin.create(adminActor, newUser);
    await addClient(id);
    await fixture.store.general.update({ userDeletePolicy: 'reassign' });
    await admin.remove(adminActor, id, undefined);
    expect(await fixture.store.users.get(id)).toBeUndefined();
    expect((await fixture.store.clients.get(1))?.userId).toBe(1);
  });

  test('reassigns to an explicit enabled user and rejects invalid targets', async () => {
    const id = await admin.create(adminActor, newUser);
    const other = await admin.create(adminActor, {
      ...newUser,
      username: 'carol',
      email: 'carol@example.com',
    });
    await addClient(id);
    await fixture.store.general.update({ userDeletePolicy: 'reassign' });
    await expect(
      admin.remove(adminActor, id, { reassignTo: 99 })
    ).rejects.toMatchObject({ status: 404 });
    await expect(
      admin.remove(adminActor, id, { reassignTo: id })
    ).rejects.toMatchObject({ status: 409 });
    await admin.setEnabled(adminActor, other, false);
    await expect(
      admin.remove(adminActor, id, { reassignTo: other })
    ).rejects.toMatchObject({ status: 409 });
    await admin.setEnabled(adminActor, other, true);
    await admin.remove(adminActor, id, { reassignTo: other });
    expect((await fixture.store.clients.get(1))?.userId).toBe(other);
  });
});

describe('deletion with OAuth auto-registration', () => {
  afterEach(() => {
    delete (WG_ENV as Record<string, unknown>).OAUTH_AUTO_REGISTER;
  });
  async function linked() {
    const id = await admin.create(adminActor, newUser);
    await fixture.store.users.update(id, {
      oauthProvider: 'oidc',
      oauthId: 'subject',
    });
    return id;
  }
  async function emailOnly() {
    return admin.create(adminActor, { ...newUser, password: null });
  }
  test.each([
    ['a linked user', linked],
    ['an email-only passwordless client', emailOnly],
  ])('is refused for %s when enabled', async (_name, make) => {
    const id = await make();
    (WG_ENV as Record<string, unknown>).OAUTH_AUTO_REGISTER = true;
    await expect(
      admin.remove(adminActor, id, undefined)
    ).rejects.toMatchObject({ status: 409 });
    expect(await fixture.store.users.get(id)).toBeDefined();
  });
  test('still succeeds when disabled', async () => {
    const id = await linked();
    await admin.remove(adminActor, id, undefined);
    expect(await fixture.store.users.get(id)).toBeUndefined();
  });
});
describe('user routes', () => {
  test('create validates the body and returns the new id', async () => {
    const body = { ...newUser };
    const response = await createUser(
      json('http://localhost/api/admin/users', 'POST', body)
    );
    expect(response).toMatchObject({ success: true });
    for (const invalid of [
      { ...body, username: 'x2', email: 'x2@example.com', role: 3 },
      { ...body, username: 'x3', email: 'x3@example.com', password: 'short' },
      { ...body, username: 'x4', email: null, password: null },
    ]) {
      await expect(
        createUser(json('http://localhost/api/admin/users', 'POST', invalid))
      ).rejects.toMatchObject({ status: 400 });
    }
    expect(await fixture.store.users.count()).toBe(2);
  });

  test('list validates the query and omits secrets', async () => {
    const result = await listUsers(
      json('http://localhost/api/admin/users?filter=adm&sortBy=name', 'GET')
    );
    expect(result).toMatchObject({ total: 1 });
    await expect(
      listUsers(json('http://localhost/api/admin/users?pageSize=1000', 'GET'))
    ).rejects.toMatchObject({ status: 400 });
    await expect(
      listUsers(json('http://localhost/api/admin/users?sortBy=password', 'GET'))
    ).rejects.toMatchObject({ status: 400 });
  });

  test('update, and delete with or without a body', async () => {
    const id = await admin.create(adminActor, newUser);
    await updateUser(
      json(
        `http://localhost/api/admin/users/${id}`,
        'POST',
        { name: 'Robert', email: null, role: roles.CLIENT },
        id
      )
    );
    expect((await fixture.store.users.get(id))?.name).toBe('Robert');
    const malformed = json(`http://localhost/api/admin/users/abc`, 'POST', {
      name: 'Robert',
      email: null,
      role: roles.CLIENT,
    });
    malformed.context.params = { id: 'abc' };
    await expect(updateUser(malformed)).rejects.toMatchObject({ status: 400 });
    await deleteUser(
      json(`http://localhost/api/admin/users/${id}`, 'DELETE', undefined, id)
    );
    expect(await fixture.store.users.get(id)).toBeUndefined();
  });

  test('delete route reassigns clients to the requested recipient', async () => {
    const id = await admin.create(adminActor, newUser);
    const other = await admin.create(adminActor, {
      ...newUser,
      username: 'carol',
      email: 'carol@example.com',
    });
    await addClient(id);
    await fixture.store.general.update({ userDeletePolicy: 'reassign' });
    await deleteUser(
      json(
        `http://localhost/api/admin/users/${id}`,
        'DELETE',
        { reassignTo: other },
        id
      )
    );
    expect(await fixture.store.users.get(id)).toBeUndefined();
    expect((await fixture.store.clients.get(1))?.userId).toBe(other);
  });

  test('routes reject non-administrators', async () => {
    getCurrentUser.mockResolvedValue(clientActor);
    await expect(
      listUsers(json('http://localhost/api/admin/users', 'GET'))
    ).rejects.toMatchObject({ status: 403 });
    await expect(
      createUser(json('http://localhost/api/admin/users', 'POST', newUser))
    ).rejects.toMatchObject({ status: 403 });
  });
});
