// The kernel, current userspace driver and older daemons accept different
// AmneziaWG packet tags. A signature must fit one grammar from start to finish.
export type PacketFormat = 'kernel' | 'modern' | 'legacy15' | 'legacy20';

function acceptsPacket(spec: string, format: PacketFormat, saved: boolean) {
  const kernel = format === 'kernel';
  const legacy = format === 'legacy15' || format === 'legacy20';
  let size = 0;
  const seen = new Set<string>();
  for (const part of spec.split('<').slice(1)) {
    const end = part.indexOf('>');
    if (end < 0 || (legacy && part.indexOf('>', end + 1) !== -1)) {
      return false;
    }
    const token = part.slice(0, end);
    const parts = kernel ? token.split(' ') : token.trim().split(/\s+/);
    let [tag, arg = ''] = parts;
    if (legacy) {
      // Older daemons consume the entire argument, including any extra words.
      const fields = /^[ \t\f]*([a-z]+)(?:[ \t\f]+(.+))?$/i.exec(token);
      if (!fields) {
        return false;
      }
      tag = fields[1];
      arg = fields[2]?.trim() ?? '';
    }
    if (kernel && parts.length > 2) {
      return false;
    }
    switch (tag) {
      case 'b': {
        const hex =
          legacy && saved ? arg.replace(/^0x/i, '') : arg.replace(/^0x/, '');
        if (
          ((kernel || legacy) && hex === arg) ||
          (legacy && saved
            ? !/^[a-f\d]*$/i.test(hex)
            : !/^(?:[a-f\d]{2})+$/i.test(hex))
        ) {
          return false;
        }
        size += Math.ceil(hex.length / 2);
        break;
      }
      case 't':
      case 'c':
        if (
          (tag === 'c' && format === 'modern') ||
          (kernel && token !== tag) ||
          (legacy && arg !== '') ||
          (legacy && seen.has(tag))
        ) {
          return false;
        }
        seen.add(tag);
        size += legacy ? 8 : 4;
        break;
      case 'd':
      case 'ds':
        if (format !== 'modern') {
          return false;
        }
        break;
      case 'wt':
      case 'r':
      case 'rc':
      case 'rd':
      case 'dz': {
        if (!/^\+?\d+$/.test(arg)) {
          return false;
        }
        const length = Number(arg);
        if (tag === 'wt') {
          if (format !== 'legacy15' || length > 5000) {
            return false;
          }
        } else {
          if (
            (tag === 'dz' && format !== 'modern') ||
            (legacy &&
              (length > 1000 || (tag !== 'r' && format === 'legacy15')))
          ) {
            return false;
          }
          size += length;
        }
        break;
      }
      default:
        return false;
    }
    if (size > 65535) {
      return false;
    }
  }
  return true;
}

export function packetFormats(spec: string, saved = false): PacketFormat[] {
  if (
    !spec.includes('<') ||
    /[\r\n]/.test(spec) ||
    spec.includes('\0') ||
    new TextEncoder().encode(spec).length > 65530
  ) {
    return [];
  }
  return (['kernel', 'modern', 'legacy15', 'legacy20'] as const).filter(
    (format) => acceptsPacket(spec, format, saved)
  );
}
