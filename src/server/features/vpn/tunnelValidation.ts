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
  controlStringRefine,
  KeySchema,
  matchesFirewallDestination,
  rangeSchema,
  SavedEndpointSchema,
} from '#shared/contracts/validation';
import { zeroWireGuardKey } from '#shared/utils/wireguard';
import { normalizeAddress } from '#server/utils/ip';
import { wgPublicKey } from '#server/utils/wgHelper';
import {
  parsePacketDescription,
  type PacketFormat,
} from '#shared/utils/packetDescription';

// Previously saved configurations may use explicit driver defaults and uint32 headers.
const savedHeader = rangeSchema(0, 0xffffffff);
const savedPacket = z.string().nullable();
const savedAmneziaInterface = InterfaceUpdateSchema.safeExtend({
  // The v3 kernel enables header protection even with an all-zero key.
  headerProtectionKey: KeySchema,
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
const strings = z.array(z.string());
// The 15.5 firewall parser recognized only lowercase protocol suffixes.
const fallbackDestinations = z.array(
  controlStringRefine.refine((entry) =>
    matchesFirewallDestination(
      entry,
      (prefix) => AllowedIpEntrySchema.safeParse(prefix).success,
      /\/(tcp|udp)$/
    )
  )
);
const peerFields = z.object({
  id: z.int().positive(),
  name: z.string(),
  ipv4Address: peer.ipv4Address,
  ipv6Address: peer.ipv6Address,
  serverAllowedIps: peer.serverAllowedIps,
  serverEndpoint: SavedEndpointSchema.nullable(),
  publicKey: nonzeroKey,
  preSharedKey: KeySchema,
  allowedIps: strings.nullable(),
});
const filteredPeerFields = peerFields.extend({ firewallIps: peer.firewallIps });
// With no firewall override, a saved empty list grants no destinations.
const fallbackPeerFields = filteredPeerFields.extend({
  allowedIps: fallbackDestinations.nullable(),
});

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
      const packet = parsePacketDescription(value);
      if (!packet) {
        throw invalid(`Invalid saved AmneziaWG packet description: ${field}`);
      }
      settings[field] = packet.spec || null;
      if (packet.spec) {
        formats[field] = packet.formats;
      }
    }
  }
  return { ...settings, packetFormats: formats };
}

export function validateTunnelSettings(saved: Saved) {
  for (const problem of savedValidationProblems(saved, false)) {
    throw invalid(problem);
  }
}

export function* savedValidationProblems(
  { network, hooks, clients, defaultAllowedIps }: Saved,
  amnezia: boolean
) {
  const usesDefaults =
    network.firewallEnabled &&
    clients.some(
      (client) => !client.firewallIps?.length && client.allowedIps === null
    );
  yield* savedIssues(
    (usesDefaults ? fallbackDestinations : strings).safeParse(defaultAllowedIps)
      .error,
    'firewall defaults'
  );
  yield* savedIssues(HooksUpdateSchema.safeParse(hooks).error, 'hooks');
  yield* savedIssues(
    interfaceFields.safeParse(network).error,
    'interface settings'
  );
  yield* savedIssues(
    InterfaceCidrUpdateSchema.safeParse(network).error,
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
    const settings = amneziaSettings(network);
    for (const field of ['I1', 'I2', 'I3', 'I4', 'I5'] as const) {
      const value = settings[field];
      if (
        typeof value === 'string' &&
        value &&
        !parsePacketDescription(value)
      ) {
        yield `Invalid saved AmneziaWG packet description: ${field}`;
      }
    }
  }
  yield* peerValidationErrors(network, clients);
}

function* peerValidationErrors(
  network: InterfaceType,
  clients: Saved['clients']
) {
  const fields = network.firewallEnabled ? filteredPeerFields : peerFields;
  const keys = new Set([network.publicKey]);
  const addresses = new Set<string>();
  for (const client of clients) {
    const schema =
      network.firewallEnabled && !client.firewallIps?.length
        ? fallbackPeerFields
        : fields;
    const result = schema.safeParse(client);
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
