import { randomInt } from 'node:crypto';
import { setTimeout as delay } from 'node:timers/promises';

import { LibsqlError } from '@libsql/client';
import { createError } from 'nuxt/server';

import { authorizeClient, isExpired, type Actor } from './policies';
import { generateClientConfig, InvalidClientHook } from './configuration';

import { WG_ENV } from '#server/utils/config';
import { getDatabase } from '#db';
import type { Repositories } from '#db/store';

const tokenAlphabet =
  'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789';

function cleanName(name: string, disallowed: RegExp) {
  const clean = name
    .replace(disallowed, '-')
    .replace(/(-{2,}|-$)/g, '-')
    .replace(/-$/, '');
  // Slice by code point so multi-unit characters are never split.
  return Array.from(clean).slice(0, 32).join('');
}

export function filenames(name: string, id: number, template: boolean) {
  const suffix = `${template ? '.template' : ''}.conf`;
  // Kept ASCII-only and unchanged: it is the `filename` fallback and stays
  // usable as a wg-quick interface name.
  const ascii = cleanName(name, /[^a-zA-Z0-9_=+.-]/g);
  const unicode = cleanName(name.normalize('NFC'), /[^\p{L}\p{M}\p{N}_=+.-]/gu);
  return {
    filename: `${ascii || id}${suffix}`,
    // Only set when it differs, so ASCII names keep the exact same header.
    unicodeFilename:
      unicode && unicode !== ascii ? `${unicode}${suffix}` : undefined,
  };
}

type Profile = NonNullable<
  Awaited<ReturnType<Repositories['clients']['getProfile']>>
>;

function configuration(client: Profile) {
  const network = client.interface;
  if (!network || network.name !== WG_ENV.WG_INTERFACE) {
    throw new Error('Interface not found');
  }
  const defaults = network.userConfig;
  if (!defaults) {
    throw new Error('User config not found');
  }
  const isTemplate = !client.privateKey;
  try {
    const contents = generateClientConfig(network, defaults, client, {
      enableIpv6: !WG_ENV.DISABLE_IPV6,
      amnezia: WG_ENV.WG_KIND === 'amneziawg',
    });
    return {
      ...filenames(client.name, client.id, isTemplate),
      isTemplate,
      contents,
    };
  } catch (error) {
    if (error instanceof InvalidClientHook) {
      throw createError({ status: 422, message: error.message });
    }
    throw error;
  }
}

export async function download(actor: Actor, clientId: number) {
  const client = await getDatabase().clients.getProfile(clientId);
  return configuration(authorizeClient(actor, 'view', client));
}

export function generateOneTimeLink(actor: Actor, clientId: number) {
  return getDatabase().transaction(async (tx) => {
    authorizeClient(actor, 'update', await tx.clients.getPublic(clientId));
    const token = Array.from(
      { length: 8 },
      () => tokenAlphabet[randomInt(tokenAlphabet.length)]
    ).join('');
    await tx.oneTimeLinks.save(
      clientId,
      token,
      new Date(Date.now() + 5 * 60 * 1000).toISOString()
    );
  });
}

export async function redeemOneTimeLink(token: string) {
  const database = getDatabase();
  // Publication can briefly own SQLite's writer. Yield so it can commit,
  // then read the current grant and profile together under the same lock.
  for (let attempt = 0; ; attempt++) {
    let entered = false;
    try {
      return await database.linkTransaction(async (tx) => {
        entered = true;
        return redeem(tx, token);
      });
    } catch (error) {
      // Retry only acquisition. Never repeat a transaction after entry.
      if (
        entered ||
        !(error instanceof LibsqlError) ||
        error.code !== 'SQLITE_BUSY'
      ) {
        throw error;
      }
      if (attempt === 20) {
        throw createError({
          status: 503,
          statusText: 'Profile temporarily unavailable',
        });
      }
      await delay(50);
    }
  }
}

async function redeem(tx: Repositories, token: string) {
  const link = await tx.oneTimeLinks.getByToken(token);
  if (!link) {
    throw createError({
      status: 404,
      statusText: 'Invalid One Time Link',
    });
  }
  const now = Date.now();
  if (isExpired(link.expiresAt, now)) {
    throw createError({
      status: 410,
      statusText: 'One Time Link has expired',
    });
  }
  const client = await tx.clients.getProfile(link.id);
  if (!client) {
    throw createError({
      status: 404,
      statusText: 'Invalid One Time Link',
    });
  }
  const result = configuration(client);
  // Downloads may shorten the lifetime, but must never extend it.
  const expiresAt = Math.min(Date.parse(link.expiresAt), now + 10_000);
  await tx.oneTimeLinks.setExpiry(link.id, new Date(expiresAt).toISOString());
  return result;
}
