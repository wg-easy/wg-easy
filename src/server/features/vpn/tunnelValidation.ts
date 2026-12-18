import { createError } from 'nuxt/server';
import { z } from 'zod';

import { amneziaSettings } from './configuration';
import type { Saved } from './tunnelSettings';

import type { InterfaceType } from '#db/repositories/interface/types';
import { HooksUpdateSchema } from '#shared/contracts/hooks';
import { ClientUpdateSchema } from '#shared/contracts/client';
import {
  interfaceCidrSchema,
  InterfaceUpdateSchema,
  savedAmneziaInterface,
} from '#shared/contracts/interface';
import { AllowedIpEntrySchema, KeySchema } from '#shared/contracts/validation';
import { zeroWireGuardKey } from '#shared/utils/wireguard';
import { normalizeAddress } from '#server/utils/ip';
import { wgPublicKey } from '#server/utils/wgHelper';
import {
  packetFormats,
  type PacketFormat,
} from '#shared/utils/packetDescription';

const nonzeroKey = KeySchema.unwrap().refine(
  (value) => value !== zeroWireGuardKey
);
const iface = InterfaceUpdateSchema.shape;
const interfaceFields = z.object({
  device: iface.device,
  port: iface.port,
  mtu: iface.mtu,
  routingTable: iface.routingTable,
  firewallEnabled: iface.firewallEnabled,
});
const peer = ClientUpdateSchema.shape;
const peerFields = z.object({
  id: z.int().positive(),
  name: z.string(),
  ipv4Address: peer.ipv4Address,
  ipv6Address: peer.ipv6Address,
  serverAllowedIps: peer.serverAllowedIps,
  serverEndpoint: peer.serverEndpoint,
  firewallIps: peer.firewallIps,
  publicKey: nonzeroKey,
  preSharedKey: KeySchema,
  // An empty saved list explicitly grants no firewall destinations.
  allowedIps: z.array(AllowedIpEntrySchema).nullable(),
});
const prefixes = z.array(AllowedIpEntrySchema);

function invalid(message: string) {
  return createError({ status: 422, message });
}

function* savedIssues(error: z.ZodError | undefined, subject: string) {
  for (const issue of error?.issues ?? []) {
    const field = issue.path.join('.');
    yield field
      ? `Invalid saved ${subject}: ${field}`
      : `Invalid saved ${subject}`;
  }
}

export function serverAmnezia(network: InterfaceType) {
  const validated = savedAmneziaInterface.safeParse(network);
  if (!validated.success) {
    throw invalid(
      savedIssues(validated.error, 'AmneziaWG settings').next().value!
    );
  }
  const settings = amneziaSettings({ ...network, ...validated.data });
  const formats: Record<string, PacketFormat[]> = {};
  for (const field of ['I1', 'I2', 'I3', 'I4', 'I5'] as const) {
    const value = settings[field];
    if (value) {
      formats[field] = packetFormats(value);
    }
  }
  return { ...settings, packetFormats: formats };
}

export function validateTunnelSettings(
  saved: Saved,
  clients: Saved['clients'],
  enableIpv6: boolean
) {
  for (const problem of savedValidationProblems(
    saved,
    clients,
    false,
    enableIpv6
  )) {
    throw invalid(problem);
  }
}

export function* savedValidationProblems(
  { network, hooks, defaultAllowedIps }: Saved,
  clients: Saved['clients'],
  amnezia: boolean,
  enableIpv6: boolean
) {
  yield* savedIssues(
    prefixes.safeParse(defaultAllowedIps).error,
    'firewall defaults'
  );
  yield* savedIssues(HooksUpdateSchema.safeParse(hooks).error, 'hooks');
  yield* savedIssues(
    interfaceFields.safeParse(network).error,
    'interface settings'
  );
  yield* savedIssues(
    interfaceCidrSchema(enableIpv6).safeParse(network).error,
    'address pools'
  );
  const key = nonzeroKey.safeParse(network.privateKey);
  if (!key.success) {
    yield 'Invalid saved interface private key';
  } else if (wgPublicKey(key.data) !== network.publicKey) {
    yield 'Saved interface key pair does not match';
  }
  if (amnezia) {
    yield* savedIssues(
      savedAmneziaInterface.safeParse(network).error,
      'AmneziaWG settings'
    );
  }
  yield* peerValidationErrors(network.publicKey, clients);
}

function* peerValidationErrors(publicKey: string, clients: Saved['clients']) {
  const keys = new Set([publicKey]);
  const addresses = new Set<string>();
  for (const client of clients) {
    const result = peerFields.safeParse(client);
    const invalidFields = new Set(
      result.error?.issues.map((issue) => issue.path[0])
    );
    for (const field of invalidFields) {
      const problem =
        field === 'serverEndpoint'
          ? 'invalid endpoint'
          : field === 'serverAllowedIps'
            ? 'invalid allowed IP'
            : `invalid ${String(field)}`;
      yield `client ${client.id} has an ${problem}`;
    }
    if (keys.has(client.publicKey)) {
      yield `client ${client.id} shares a public key`;
    }
    keys.add(client.publicKey);
    for (const field of ['ipv4Address', 'ipv6Address'] as const) {
      if (invalidFields.has(field)) {
        continue;
      }
      const address = normalizeAddress(client[field]);
      if (addresses.has(address)) {
        yield `client ${client.id} shares an ${field === 'ipv4Address' ? 'IPv4' : 'IPv6'} VPN address`;
      }
      addresses.add(address);
    }
  }
}
