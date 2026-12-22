import fs from 'node:fs/promises';

import { eq } from 'drizzle-orm';
import { beforeEach, describe, expect, test, vi } from 'vitest';

import { requestEvent } from '../helpers/request';
import { databaseFixture } from '../helpers/database';

import * as recovery from '#server/features/vpn/tunnelRecord';
import { LinuxTunnel } from '#server/utils/linuxTunnel';
import * as schema from '#db/schema';
import { ClientRepository } from '#db/repositories/client/repository';
import { TagRepository } from '#db/repositories/tag/repository';
import createClientRoute from '#server/api/client/index.post';
import listClients from '#server/api/client/index.get';
import updateClient from '#server/api/client/[clientId]/index.post';
import listTags from '#server/api/tag/index.get';
import createTag from '#server/api/tag/index.post';
import updateTag from '#server/api/tag/[tagId]/index.post';
import deleteTag from '#server/api/tag/[tagId]/index.delete';
import assignTag from '#server/api/tag/[tagId]/client/[clientId].put';
import unassignTag from '#server/api/tag/[tagId]/client/[clientId].delete';

const { getCurrentUser, exec } = vi.hoisted(() => ({
  getCurrentUser: vi.fn(),
  exec: vi.fn(),
}));

vi.mock('#server/features/identity/session', () => ({ getCurrentUser }));
vi.mock('#server/utils/config', () => ({
  OLD_ENV: {},
  WG_ENV: { WG_EXECUTABLE: 'wg', WG_INTERFACE: 'wg0', PORT: '51821' },
}));
vi.mock('#server/utils/cmd', () => ({ exec }));
vi.mock('#server/http/translation', () => ({
  useRequestTranslation: () => (key: string) => key,
}));
const writeFile = vi.spyOn(fs, 'writeFile');

let clients: ClientRepository;
let db: Awaited<ReturnType<typeof databaseFixture>>['db'];

function assignmentEvent(method: 'PUT' | 'DELETE', tagId = 1, clientId = 1) {
  const event = requestEvent(
    `http://localhost/api/tag/${tagId}/client/${clientId}`,
    { method }
  );
  event.context.params = { tagId: String(tagId), clientId: String(clientId) };
  return event;
}

function clientEvent(clientId: number, body: unknown) {
  const event = requestEvent(`http://localhost/api/client/${clientId}`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(body),
  });
  event.context.params = { clientId: String(clientId) };
  return event;
}

function tagEvent(
  method: 'GET' | 'POST' | 'DELETE',
  tagId?: number,
  body?: unknown
) {
  const path = tagId === undefined ? '' : `/${tagId}`;
  const event = requestEvent(`http://localhost/api/tag${path}`, {
    method,
    headers: { 'content-type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (tagId !== undefined) {
    event.context.params = { tagId: String(tagId) };
  }
  return event;
}

async function clientNamesWith(query: string) {
  const result = await listClients(
    requestEvent(`http://localhost/api/client?${query}`)
  );
  return result.clients.map((client) => client.name);
}

async function tagIdsOf(clientId: number) {
  return (await clients.getPublic(clientId))?.tags.map((tag) => tag.id);
}

beforeEach(async () => {
  vi.resetAllMocks();
  vi.spyOn(recovery, 'readPostUpMarker').mockResolvedValue(undefined);
  vi.spyOn(LinuxTunnel.prototype, 'checkOwnership').mockResolvedValue(
    undefined
  );
  writeFile.mockResolvedValue();
  exec.mockImplementation(async (command: string) => {
    if (command === 'wg genkey') {
      return 'new-private-key';
    }
    if (command === 'echo new-private-key | wg pubkey') {
      return 'new-public-key';
    }
    return '';
  });
  getCurrentUser.mockResolvedValue({ id: 1, role: 1 });
  ({ db } = await databaseFixture());
  await db.insert(schema.user).values(
    [1, 2].map((id) => ({
      id,
      username: `user-${id}`,
      name: `User ${id}`,
      role: id,
      totpVerified: false,
      enabled: true,
    }))
  );
  await db.insert(schema.client).values({
    id: 1,
    userId: 2,
    interfaceId: 'wg0',
    name: 'Client 1',
    ipv4Address: '10.8.0.2',
    ipv6Address: 'fdcc:ad94:bacf:61a4::cafe:2',
    privateKey: 'private-1',
    publicKey: 'public-1',
    serverAllowedIps: [],
    persistentKeepalive: 0,
    enabled: true,
  });
  await db.insert(schema.tag).values([
    { id: 1, name: 'US' },
    { id: 2, name: 'Laptop' },
  ]);
  clients = new ClientRepository(db);
});

describe('tag assignment API', () => {
  test('adds one tag without resending client settings or reapplying WireGuard', async () => {
    await db.insert(schema.clientTag).values({ clientId: 1, tagId: 2 });
    // Disabled after an admin could have loaded the client as enabled.
    await db
      .update(schema.client)
      .set({ enabled: false })
      .where(eq(schema.client.id, 1));
    const before = await clients.get(1);

    expect(await assignTag(assignmentEvent('PUT'))).toEqual({ success: true });
    // Repeating the request is harmless.
    expect(await assignTag(assignmentEvent('PUT'))).toEqual({ success: true });

    expect(await tagIdsOf(1)).toEqual(expect.arrayContaining([1, 2]));
    expect(await tagIdsOf(1)).toHaveLength(2);
    expect(await clients.get(1)).toEqual(before);
    expect(writeFile).not.toHaveBeenCalled();
    expect(exec).not.toHaveBeenCalled();
  });

  test('removes one tag and keeps the others', async () => {
    await db.insert(schema.clientTag).values([
      { clientId: 1, tagId: 1 },
      { clientId: 1, tagId: 2 },
    ]);

    expect(await unassignTag(assignmentEvent('DELETE'))).toEqual({
      success: true,
    });

    expect(await tagIdsOf(1)).toEqual([2]);
    expect(writeFile).not.toHaveBeenCalled();
  });

  test('requires permission to update tags, even for the client owner', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    await expect(assignTag(assignmentEvent('PUT'))).rejects.toMatchObject({
      status: 403,
    });
    expect(await tagIdsOf(1)).toEqual([]);
  });

  test.each([
    ['client', 1, 999],
    ['tag', 999, 1],
  ])('reports a missing %s', async (_, tagId, clientId) => {
    await expect(
      assignTag(assignmentEvent('PUT', tagId, clientId))
    ).rejects.toMatchObject({ status: 404 });
    expect(await tagIdsOf(1)).toEqual([]);
  });
});

describe('saving a client with a deleted tag', () => {
  beforeEach(async () => {
    await db.delete(schema.tag).where(eq(schema.tag.id, 2));
  });

  test('creates the client with the remaining tags', async () => {
    const response = await createClientRoute(
      clientEvent(1, { name: 'New client', expiresAt: null, tagIds: [1, 2] })
    );
    expect(response).toEqual({ success: true, clientId: 2 });
    expect(await tagIdsOf(2)).toEqual([1]);
  });

  test('updates the client with the remaining tags', async () => {
    const settings = { ...(await clients.get(1)), tagIds: [1, 2] };
    expect(await updateClient(clientEvent(1, settings))).toEqual({
      success: true,
    });
    expect(await tagIdsOf(1)).toEqual([1]);
  });
});

describe('changing tags through the client settings', () => {
  beforeEach(async () => {
    await db.insert(schema.clientTag).values({ clientId: 1, tagId: 1 });
  });

  test('leaves tags unchanged when the save omits them', async () => {
    const settings = { ...(await clients.get(1)), name: 'Renamed' };
    expect(await updateClient(clientEvent(1, settings))).toEqual({
      success: true,
    });
    expect(await tagIdsOf(1)).toEqual([1]);
  });

  test('lets an owner without tag permission resend the same tags', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    const settings = {
      ...(await clients.get(1)),
      name: 'Renamed',
      tagIds: [1],
    };
    expect(await updateClient(clientEvent(1, settings))).toEqual({
      success: true,
    });
    expect((await clients.get(1))?.name).toBe('Renamed');
  });

  test('rejects tag changes from an owner without tag permission', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    const before = await clients.get(1);
    const settings = { ...before, name: 'Renamed', tagIds: [1, 2] };
    await expect(updateClient(clientEvent(1, settings))).rejects.toMatchObject({
      status: 403,
    });
    expect(await clients.get(1)).toEqual(before);
    expect(await tagIdsOf(1)).toEqual([1]);
    expect(writeFile).not.toHaveBeenCalled();
  });
});

describe('tag API', () => {
  test('lists tags for any signed-in user', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    expect((await listTags(tagEvent('GET'))).map((tag) => tag.name)).toEqual([
      'Laptop',
      'US',
    ]);
  });

  test('creates a tag', async () => {
    const response = await createTag(
      tagEvent('POST', undefined, { name: ' Phone ', description: null })
    );
    expect(response).toEqual({ success: true, tagId: 3 });
    expect(
      await db.query.tag.findFirst({ where: eq(schema.tag.id, 3) })
    ).toMatchObject({ name: 'Phone', description: null });
  });

  test('rejects a name that differs only in letter case', async () => {
    await expect(
      createTag(tagEvent('POST', undefined, { name: 'us', description: null }))
    ).rejects.toMatchObject({ status: 409 });
    await expect(
      updateTag(tagEvent('POST', 2, { name: 'us', description: null }))
    ).rejects.toMatchObject({ status: 409 });
  });

  test('reports a concurrent duplicate as a conflict', async () => {
    // Both saves passed the name check before either was written.
    vi.spyOn(TagRepository.prototype, 'findByName').mockResolvedValue(
      undefined
    );
    await expect(
      createTag(tagEvent('POST', undefined, { name: 'US', description: null }))
    ).rejects.toMatchObject({ status: 409 });
  });

  test('lets a tag change the letter case of its own name', async () => {
    expect(
      await updateTag(tagEvent('POST', 1, { name: 'us', description: 'x' }))
    ).toEqual({ success: true });
    expect(
      await db.query.tag.findFirst({ where: eq(schema.tag.id, 1) })
    ).toMatchObject({ name: 'us', description: 'x' });
  });

  test('deletes a tag and its assignments', async () => {
    await db.insert(schema.clientTag).values([
      { clientId: 1, tagId: 1 },
      { clientId: 1, tagId: 2 },
    ]);
    expect(await deleteTag(tagEvent('DELETE', 1))).toEqual({ success: true });
    expect(await tagIdsOf(1)).toEqual([2]);
    await expect(deleteTag(tagEvent('DELETE', 1))).rejects.toMatchObject({
      status: 404,
    });
  });

  test('rejects changes from users without tag permissions', async () => {
    getCurrentUser.mockResolvedValue({ id: 2, role: 2 });
    const body = { name: 'Phone', description: null };
    await expect(
      createTag(tagEvent('POST', undefined, body))
    ).rejects.toMatchObject({ status: 403 });
    await expect(updateTag(tagEvent('POST', 1, body))).rejects.toMatchObject({
      status: 403,
    });
    await expect(deleteTag(tagEvent('DELETE', 1))).rejects.toMatchObject({
      status: 403,
    });
    expect(await db.query.tag.findMany()).toHaveLength(2);
  });
});

describe('filtering clients by tag', () => {
  beforeEach(async () => {
    await db.insert(schema.client).values(
      [2, 3].map((id) => ({
        id,
        userId: 1,
        interfaceId: 'wg0',
        name: `Client ${id}`,
        ipv4Address: `10.8.0.${id + 1}`,
        ipv6Address: `fdcc:ad94:bacf:61a4::cafe:${id + 1}`,
        privateKey: `private-${id}`,
        publicKey: `public-${id}`,
        serverAllowedIps: [],
        persistentKeepalive: 0,
        enabled: true,
      }))
    );
    await db.insert(schema.clientTag).values([
      { clientId: 1, tagId: 1 },
      { clientId: 2, tagId: 2 },
    ]);
  });

  test.each([
    ['tagId=1', ['Client 1']],
    ['tagId=1&tagId=2', ['Client 1', 'Client 2']],
    ['tagName=us', ['Client 1']],
    ['tagName=LAPTOP&tagId=1', ['Client 1', 'Client 2']],
    ['tagName=Phone', []],
  ])('%s', async (query, names) => {
    expect(await clientNamesWith(query)).toEqual(names);
  });
});
