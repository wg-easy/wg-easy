import {
  checkFirewall,
  checkInterfaceAmnezia,
  commit,
  restart as restartVpn,
  interfaceStatus,
  stageCidrs,
} from './lifecycle';
import { authorize, type Actor } from './policies';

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

export async function update(actor: Actor, data: InterfaceUpdateType) {
  authorize(actor, 'admin', 'any');
  if (data.firewallEnabled) {
    await checkFirewall();
  }
  await commit(async (tx) => {
    await checkInterfaceAmnezia(tx, {
      ...(await tx.interfaces.get()),
      ...data,
    });
    return tx.interfaces.update(data);
  });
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

export async function updateDefaults(actor: Actor, data: UserConfigUpdateType) {
  authorize(actor, 'admin', 'any');
  await commit((tx) => tx.userConfigs.update(data));
}

export function restart(actor: Actor) {
  authorize(actor, 'admin', 'any');
  return restartVpn();
}
