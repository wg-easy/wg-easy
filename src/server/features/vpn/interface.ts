import {
  commit,
  restart as restartVpn,
  interfaceStatus,
  stageCidrs,
} from './lifecycle';
import { authorize, type Actor } from './policies';
import type { CheckSavedSettings } from './tunnelSettings';

import { getDatabase } from '#db';
import type {
  InterfaceCidrUpdateType,
  InterfaceUpdateType,
} from '#shared/contracts/interface';
import type { HooksUpdateType } from '#shared/contracts/hooks';
import type { UserConfigUpdateType } from '#shared/contracts/userConfig';

export async function get(actor: Actor) {
  authorize(actor, 'admin', 'any');
  const network = await getDatabase().interfaces.get();
  return {
    ...network,
    ...interfaceStatus(network),
    privateKey: undefined,
  };
}

export async function update(
  actor: Actor,
  data: InterfaceUpdateType,
  checkSaved?: CheckSavedSettings
) {
  authorize(actor, 'admin', 'any');
  await commit(
    async (tx) => {
      if (checkSaved) {
        await checkSaved(await tx.interfaces.get());
      }
      await tx.interfaces.update(data);
    },
    { interface: data }
  );
}

export async function updateCidr(actor: Actor, data: InterfaceCidrUpdateType) {
  authorize(actor, 'admin', 'any');
  await stageCidrs(data);
}

export function getHooks(actor: Actor) {
  authorize(actor, 'admin', 'any');
  return getDatabase().hooks.get();
}

export async function updateHooks(actor: Actor, data: HooksUpdateType) {
  authorize(actor, 'admin', 'any');
  await commit((tx) => tx.hooks.update(data));
}

export function getDefaults(actor: Actor) {
  authorize(actor, 'admin', 'any');
  return getDatabase().userConfigs.get();
}

export async function updateDefaults(
  actor: Actor,
  data: UserConfigUpdateType,
  checkSaved?: CheckSavedSettings
) {
  authorize(actor, 'admin', 'any');
  await commit(async (tx) => {
    if (checkSaved) {
      await checkSaved(await tx.userConfigs.get());
    }
    await tx.userConfigs.update(data);
  });
}

export function restart(actor: Actor) {
  authorize(actor, 'admin', 'any');
  return restartVpn();
}
