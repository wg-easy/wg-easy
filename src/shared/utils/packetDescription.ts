// A server signature must fit one driver's grammar from start to finish.
export type PacketFormat = 'kernel' | 'modern';

function acceptsPacket(spec: string, format: PacketFormat) {
  const kernel = format === 'kernel';
  let size = 0;
  for (const part of spec.split('<').slice(1)) {
    const end = part.indexOf('>');
    if (end < 0) {
      return false;
    }
    const token = part.slice(0, end);
    const parts = kernel ? token.split(' ') : token.trim().split(/\s+/);
    const [tag, arg = ''] = parts;
    if (kernel && parts.length > 2) {
      return false;
    }
    switch (tag) {
      case 'b': {
        const hex = arg.replace(/^0x/, '');
        if ((kernel && hex === arg) || !/^(?:[a-f\d]{2})+$/i.test(hex)) {
          return false;
        }
        size += hex.length / 2;
        break;
      }
      case 't':
      case 'c':
        if ((tag === 'c' && !kernel) || (kernel && token !== tag)) {
          return false;
        }
        size += 4;
        break;
      case 'd':
      case 'ds':
        if (kernel) {
          return false;
        }
        break;
      case 'r':
      case 'rc':
      case 'rd':
      case 'dz':
        if ((tag === 'dz' && kernel) || !/^\+?\d+$/.test(arg)) {
          return false;
        }
        size += Number(arg);
        break;
      default:
        return false;
    }
    if (size > 65535) {
      return false;
    }
  }
  return true;
}

function safePacket(spec: string) {
  return (
    spec.includes('<') &&
    // eslint-disable-next-line no-control-regex
    !/[#\x00-\x1F\x7F]/.test(spec) &&
    new TextEncoder().encode(spec).length <= 65530
  );
}

export function packetFormats(spec: string): PacketFormat[] {
  if (!safePacket(spec)) {
    return [];
  }
  return (['kernel', 'modern'] as const).filter((format) =>
    acceptsPacket(spec, format)
  );
}

// Profiles and defaults are consumed by the client alone. Retain client
// signatures with wait tags, short hex literals and eight-byte counters.
export function validClientPacket(spec: string) {
  if (!safePacket(spec)) {
    return false;
  }
  if (acceptsPacket(spec, 'kernel') || acceptsPacket(spec, 'modern')) {
    return true;
  }
  let size = 0;
  const seen = new Set<string>();
  for (const part of spec.split('<').slice(1)) {
    const match = /^ *([a-z]+)(?: ([^>\u2028\u2029]+))?>[^>]*$/.exec(part);
    if (!match) {
      return false;
    }
    const tag = match[1]!;
    const arg = match[2]?.trim() ?? '';
    if (tag === 'b' && /^0x[a-f\d]*$/i.test(arg)) {
      size += Math.ceil((arg.length - 2) / 2);
    } else if ((tag === 'c' || tag === 't') && !arg && !seen.has(tag)) {
      size += 8;
    } else if (tag === 'wt' && /^\+?\d+$/.test(arg) && Number(arg) <= 5000) {
      // Wait tags add no bytes.
    } else if (
      ['r', 'rc', 'rd'].includes(tag) &&
      /^\+?\d+$/.test(arg) &&
      Number(arg) <= 1000
    ) {
      size += Number(arg);
    } else {
      return false;
    }
    seen.add(tag);
  }
  return (
    size <= 65535 && !(seen.has('wt') && (seen.has('rc') || seen.has('rd')))
  );
}
