import z from 'zod';
import { isIP, isIPv4, isIPv6 } from 'is-ip';
import isCidr from 'is-cidr';

import { parsePacketDescription } from '#shared/utils/packetDescription';
import { wireGuardKeyPattern } from '#shared/utils/wireguard';
import { parseRoutingTableId } from '#shared/utils/routingTable';

export type ID = number;

/**
 * return the string as is
 *
 * used for i18n ally
 */
export const t = (v: string) => v;

export const safeStringRefine = z
  .string()
  .refine(
    (v) => v !== '__proto__' && v !== 'constructor' && v !== 'prototype',
    { message: t('validation.stringMalformed') }
  );

function hasControlChars(str: string) {
  // eslint-disable-next-line no-control-regex
  return /[\x00-\x1F\x7F]/.test(str);
}

export const controlStringRefine = z
  .string()
  .refine((v) => !hasControlChars(v), {
    message: t('validation.stringMalformed'),
  });

export const EnabledSchema = z.boolean({ message: t('validation.enabled') });

export const MtuSchema = z
  .int({ message: t('validation.mtuInteger') })
  // min for IPv6 is 1280, but we allow lower for IPv4
  .min(1024, { message: t('validation.mtu') })
  .max(9000, { message: t('validation.mtu') })
  .nullable();

export const minimumIpv6Mtu = 1280;
export const Ipv6MtuSchema = MtuSchema.refine(
  (mtu) => mtu === null || mtu >= minimumIpv6Mtu,
  { message: t('validation.ipv6Mtu') }
);

export const JcSchema = z.int().min(1).max(128).nullable();

export const JminSchema = z.int().min(0).max(1279).nullable();

export const JmaxSchema = z.int().min(0).max(1280).nullable();

export const SSchema = z.int().min(0).max(1132).nullable();

export function checkJunkSizes(
  min: number | null,
  max: number | null,
  ctx: z.RefinementCtx,
  maxField = 'jMax'
) {
  if ((min ?? 0) > (max ?? 0)) {
    ctx.addIssue({
      code: 'custom',
      path: [maxField],
      message: t('validation.junkSizeBounds'),
    });
  }
}

const RANGE_REGEX = /^(\d+)(?:-(\d+))?$/;

function parseRange(value: string) {
  const match = RANGE_REGEX.exec(value);
  if (!match) {
    return null;
  }

  const lower = Number(match[1]);
  const upper = match[2] === undefined ? lower : Number(match[2]);

  if (!Number.isSafeInteger(lower) || !Number.isSafeInteger(upper)) {
    return null;
  }

  return { lower, upper };
}

/**
 * AmneziaWG accepts either a single number or an inclusive `lower-upper` range
 * for several parameters (see `u32_range_from_string` / `u16_range_from_string`
 * in amneziawg-tools). Values outside of `[min, max]` are silently truncated by
 * the parser, so they are rejected here instead.
 */
export function rangeSchema(min: number, max: number) {
  return z
    .string()
    .transform((v) => v.replace(/\s+/g, ''))
    .refine(
      (v) => {
        const range = parseRange(v);
        if (!range) {
          return false;
        }

        return (
          range.lower >= min && range.upper <= max && range.lower <= range.upper
        );
      },
      {
        message: t('validation.messages.validNumberRange'),
      }
    )
    .transform((v) => {
      const range = parseRange(v);
      // cannot happen, the refine above already rejected unparsable values
      if (!range) {
        return v;
      }

      return range.lower === range.upper
        ? `${range.lower}`
        : `${range.lower}-${range.upper}`;
    })
    .nullable();
}

const H_MIN = 5;
const H_MAX = 2 ** 31 - 1;

/** H1-H4 packet header types, parsed as a uint32 range */
export const HSchema = rangeSchema(H_MIN, H_MAX);

export function checkHeaderRanges(
  headers: (string | null)[],
  ctx: z.RefinementCtx
) {
  const ranges = headers.map((header, i) =>
    parseRange(header ?? String(i + 1))
  );
  for (const [i, range] of ranges.entries()) {
    if (
      range &&
      ranges
        .slice(0, i)
        .some(
          (other) =>
            other && range.lower <= other.upper && other.lower <= range.upper
        )
    ) {
      ctx.addIssue({
        code: 'custom',
        path: [`h${i + 1}`],
        message: t('validation.interface.headerOverlap'),
      });
    }
  }
}

/**
 * AmneziaWG 3.0+ parameters that are parsed as a uint16 range:
 * ContentPaddingAddition, RekeyAfterTime, RekeyTimeout, RejectAfterTime,
 * KeepaliveTimeout and MaxHandshakeAttempts.
 */
export const AwgRangeSchema = rangeSchema(0, 65535);

/**
 * A 32 byte key in canonical base64, the same format WireGuard uses for its
 * own keys. Used by the AmneziaWG 3.0+ `HeaderProtectionKey` parameter.
 */
export const KeySchema = z
  .string()
  .pipe(safeStringRefine)
  .pipe(controlStringRefine)
  .refine(
    (value) => wireGuardKeyPattern.test(value),
    t('validation.keyMalformed')
  )
  .nullable();

function packetDescriptionSchema(saved: boolean) {
  return z
    .string()
    .pipe(safeStringRefine)
    .pipe(controlStringRefine)
    .refine((spec) => {
      if (spec === '') {
        return true;
      }
      const packet = parsePacketDescription(spec);
      return packet !== null && (saved || packet.spec !== '');
    }, t('validation.messages.validPacketDescription'))
    .nullable();
}

export const ISchema = packetDescriptionSchema(false);
export const SavedISchema = packetDescriptionSchema(true);

export const PortSchema = z
  .int({ message: t('validation.portInteger') })
  .min(1, { message: t('validation.port') })
  .max(65535, { message: t('validation.port') });

export const RoutingTableSchema = z
  .string({ message: t('validation.interface.routingTable') })
  .pipe(safeStringRefine)
  .pipe(controlStringRefine)
  .refine(
    (v) => v === 'auto' || v === 'off' || parseRoutingTableId(v) !== undefined,
    { message: t('validation.interface.routingTable') }
  );

export const PersistentKeepaliveSchema = z
  .int({ message: t('validation.persistentKeepalive') })
  .min(0, t('validation.persistentKeepalive'))
  .max(65535, t('validation.persistentKeepalive'));

export const AddressSchema = z
  .string({ message: t('validation.address') })
  .min(1, { message: t('validation.address') })
  .pipe(safeStringRefine)
  .pipe(controlStringRefine);

// wg(8) stripped comments and ASCII spaces before parsing the address.
export function savedEndpointValue(value: string) {
  return value.split('#', 1)[0]!.replaceAll(' ', '');
}

function endpointSchema(saved: boolean) {
  const hostLabel = saved
    ? /^[a-z\d_](?:[a-z\d_-]{0,61}[a-z\d_])?$/i
    : /^[a-z\d](?:[a-z\d-]{0,61}[a-z\d])?$/i;
  return AddressSchema.refine(
    (value) => {
      // Validate the effective endpoint while retaining the exact saved value.
      const endpoint = saved ? savedEndpointValue(value) : value;
      // wg(8) split unbracketed IPv6 endpoints at the last colon.
      const separator = endpoint.lastIndexOf(':');
      if (separator <= 0) {
        return false;
      }
      let host = endpoint.slice(0, separator);
      const port = endpoint.slice(separator + 1);
      if (/^\d+$/.test(port)) {
        if (
          (!saved && (port.length > 5 || Number(port) === 0)) ||
          Number(port) > 65535
        ) {
          return false;
        }
      } else if (
        !saved ||
        !/^[a-z\d][a-z\d._-]*$/i.test(port) ||
        !/[a-z]/i.test(port)
      ) {
        return false;
      }
      const bracketed = host.startsWith('[') && host.endsWith(']');
      if (bracketed) {
        host = host.slice(1, -1);
      }
      if (host.includes(':')) {
        if (!bracketed && !saved) {
          return false;
        }
        const zoneStart = host.indexOf('%');
        if (zoneStart !== -1) {
          const zone = host.slice(zoneStart + 1);
          return (
            isIPv6(host.slice(0, zoneStart)) && /^[a-z\d_=+.-]+$/i.test(zone)
          );
        }
        return isIPv6(host);
      }
      if (bracketed && !saved) {
        return false;
      }
      if (isIPv4(host)) {
        return true;
      }
      // A URL host uses the same component widths and bases as inet_aton.
      // Restrict it to numeric components so DNS names keep their own rules.
      if (
        /^(?:\d+|0x[\da-f]+)(?:\.(?:\d+|0x[\da-f]+))*$/i.test(host) &&
        URL.canParse(`http://${host}`)
      ) {
        return saved;
      }
      if (/^[\d.]+$/.test(host)) {
        return false;
      }
      const hostname = host.endsWith('.') ? host.slice(0, -1) : host;
      return (
        hostname.length <= 253 &&
        hostname.split('.').every((label) => hostLabel.test(label))
      );
    },
    { message: t('validation.endpointInvalid') }
  );
}

export const EndpointSchema = endpointSchema(false);
// Existing peers may use Docker or hosts-file aliases containing underscores.
export const SavedEndpointSchema = endpointSchema(true);

export const DnsSchema = z.array(AddressSchema, {
  message: t('validation.dns'),
});

// Each entry is a single IP or CIDR, anything else breaks the generated
// WireGuard config and the per-client firewall rules
function isPrefix(value: string) {
  return !value.includes('%') && (isIP(value) || isCidr(value) !== 0);
}

export const AllowedIpEntrySchema = AddressSchema.refine(isPrefix, {
  message: t('validation.allowedIpsInvalid'),
});

export const AllowedIpsSchema = z
  .array(AllowedIpEntrySchema, { message: t('validation.allowedIps') })
  .min(1, { message: t('validation.allowedIps') });

export function matchesFirewallDestination(
  entry: string,
  matchesPrefix: (value: string) => boolean,
  protocolSuffix = /\/(tcp|udp)$/i
) {
  const address = entry.replace(protocolSuffix, '');
  if (address === entry) {
    const bare = /^\[([^\]]+)\]$/.exec(address)?.[1] ?? address;
    if (matchesPrefix(bare)) {
      return true;
    }
  }
  const match = /^(?:\[([^\]]+)\]|([^:\]]+)):(\d+)$/.exec(address);
  if (!match) {
    return false;
  }
  const port = Number(match[3]);
  return port > 0 && port <= 65535 && matchesPrefix((match[1] ?? match[2])!);
}

const FirewallIpEntrySchema = z
  .string({ message: t('validation.client.firewallIps') })
  .min(1, { message: t('validation.client.firewallIps') })
  .refine((entry) => matchesFirewallDestination(entry, isPrefix), {
    message: t('validation.client.firewallIpsInvalid'),
  });

export const FirewallIpsSchema = z.array(FirewallIpEntrySchema, {
  message: t('validation.client.firewallIps'),
});

export const FileSchema = z.object({
  file: z.string({ message: t('validation.file') }),
});

export const HookSchema = z
  .string({ message: t('validation.hook') })
  .pipe(safeStringRefine);

/**
 * exhaustive check
 */
export function assertUnreachable(_: never): never {
  throw new Error("Didn't expect to get here");
}

export const typesTestExports = { FirewallIpEntrySchema };
