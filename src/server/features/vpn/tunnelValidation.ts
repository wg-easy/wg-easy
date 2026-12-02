import { createError } from 'nuxt/server';
import { z } from 'zod';

import { amneziaSettings } from './configuration';
import type { Saved } from './tunnelSettings';

import type { InterfaceType } from '#db/repositories/interface/types';
import { HooksUpdateSchema } from '#shared/contracts/hooks';
import { ClientUpdateSchema } from '#shared/contracts/client';
import {
  InterfaceCidrUpdateSchema,
  InterfaceUpdateSchema,
} from '#shared/contracts/interface';
import {
  AllowedIpEntrySchema,
  KeySchema,
  rangeSchema,
} from '#shared/contracts/validation';
import { zeroWireGuardKey } from '#shared/utils/wireguard';
import { normalizeAddress } from '#server/utils/ip';
import { wgPublicKey } from '#server/utils/wgHelper';
import {
  packetFormats,
  type PacketFormat,
} from '#shared/utils/packetDescription';

// Previously saved configurations may use explicit driver defaults and uint32 headers.
const savedHeader = rangeSchema(0, 0xffffffff);
const savedPacket = z.string().nullable();
const savedAmneziaInterface = InterfaceUpdateSchema.safeExtend({
  jC: InterfaceUpdateSchema.shape.jC.or(z.literal(0)),
  h1: savedHeader,
  h2: savedHeader,
  h3: savedHeader,
  h4: savedHeader,
  i1: savedPacket,
  i2: savedPacket,
  i3: savedPacket,
  i4: savedPacket,
  i5: savedPacket,
});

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

function parseSaved<T>(schema: z.ZodType<T>, value: unknown, subject: string) {
  const result = schema.safeParse(value);
  if (!result.success) {
    const field = result.error.issues[0]?.path.join('.');
    throw invalid(
      field ? `Invalid saved ${subject}: ${field}` : `Invalid saved ${subject}`
    );
  }
  return result.data;
}

export function serverAmnezia(network: InterfaceType) {
  const validated = parseSaved(
    savedAmneziaInterface,
    network,
    'AmneziaWG settings'
  );
  const settings = amneziaSettings({ ...network, ...validated });
  const formats: Record<string, PacketFormat[]> = {};
  for (const field of ['I1', 'I2', 'I3', 'I4', 'I5'] as const) {
    const value = settings[field];
    if (value) {
      formats[field] = packetFormats(value);
      if (!formats[field].length) {
        throw invalid(`Invalid saved AmneziaWG packet description: ${field}`);
      }
    }
  }
  return { ...settings, packetFormats: formats };
}

export function validateTunnelSettings(
  { network, hooks, defaultAllowedIps }: Saved,
  clients: Saved['clients']
) {
  parseSaved(prefixes, defaultAllowedIps, 'firewall defaults');
  parseSaved(HooksUpdateSchema, hooks, 'hooks');
  parseSaved(interfaceFields, network, 'interface settings');
  parseSaved(InterfaceCidrUpdateSchema, network, 'address pools');
  parseSaved(nonzeroKey, network.privateKey, 'interface private key');
  if (wgPublicKey(network.privateKey) !== network.publicKey) {
    throw invalid('Saved interface key pair does not match');
  }
  for (const problem of peerValidationErrors(network.publicKey, clients)) {
    throw invalid(problem);
  }
}

export function* peerValidationErrors(
  publicKey: string,
  clients: Saved['clients']
) {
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
        yield `client ${client.id} shares a VPN address`;
      }
      addresses.add(address);
    }
  }
}
