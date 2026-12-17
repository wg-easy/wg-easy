import { formatEndpoint } from '#server/utils/endpoint';
import type { ClientType } from '#db/repositories/client/types';
import type { InterfaceType } from '#db/repositories/interface/types';
import type { UserConfigType } from '#db/repositories/userConfig/types';

type Options = {
  enableIpv6?: boolean;
  amnezia?: boolean;
};

export function generateClientConfig(
  wgInterface: InterfaceType,
  userConfig: UserConfigType,
  client: ClientType,
  { enableIpv6 = true, amnezia = false }: Options = {}
) {
  const addresses = [`${client.ipv4Address}/32`];
  if (enableIpv6) {
    addresses.push(`${client.ipv6Address}/128`);
  }
  const dns = client.dns ?? userConfig.defaultDns;
  const allowedIps = client.allowedIps ?? userConfig.defaultAllowedIps;

  return [
    '[Interface]',
    client.privateKey
      ? `PrivateKey = ${client.privateKey}`
      : '# Configuration template: on the device, uncomment the next line and enter its private key.\n# PrivateKey = <device private key>',
    `Address = ${addresses.join(', ')}`,
    client.mtu !== null ? `MTU = ${client.mtu}` : null,
    dns.length ? `DNS = ${dns.join(', ')}` : null,
    hookLine('PreUp', client.preUp),
    hookLine('PostUp', client.postUp),
    hookLine('PreDown', client.preDown),
    hookLine('PostDown', client.postDown),
    ...(amnezia ? buildAwgLines(wgInterface, client) : []),
    '',
    '[Peer]',
    `PublicKey = ${wgInterface.publicKey}`,
    client.preSharedKey ? `PresharedKey = ${client.preSharedKey}` : null,
    `AllowedIPs = ${allowedIps.join(', ')}`,
    `PersistentKeepalive = ${client.persistentKeepalive}`,
    `Endpoint = ${formatEndpoint(userConfig.host, userConfig.port)}`,
  ]
    .filter((line) => line !== null)
    .join('\n');
}

export class InvalidClientHook extends Error {}

function hookLine(phase: string, command: string) {
  if (command.includes('\0')) {
    throw new InvalidClientHook(`${phase} contains a NUL byte`);
  }
  return command ? `${phase} = ${command.replace(/\r\n|\r|\n/g, ' ')}` : null;
}

/** Shared S/H parameters come from the server; other obfuscation settings belong to each peer. */
export function amneziaSettings(network: InterfaceType, client?: ClientType) {
  const own = client ?? network;
  return {
    Jc: own.jC,
    Jmin: own.jMin,
    Jmax: own.jMax,
    S1: network.s1,
    S2: network.s2,
    S3: network.s3,
    S4: network.s4,
    H1: network.h1,
    H2: network.h2,
    H3: network.h3,
    H4: network.h4,
    I1: own.i1,
    I2: own.i2,
    I3: own.i3,
    I4: own.i4,
    I5: own.i5,
    HeaderProtectionKey: network.headerProtectionKey,
    ContentPaddingAddition: own.contentPaddingAddition,
    RekeyAfterTime: own.rekeyAfterTime,
    RekeyTimeout: own.rekeyTimeout,
    RejectAfterTime: own.rejectAfterTime,
    KeepaliveTimeout: own.keepaliveTimeout,
    MaxHandshakeAttempts: own.maxHandshakeAttempts,
    RandomTrailers: network.randomTrailers,
    DisableCookies: own.disableCookies,
  };
}

function buildAwgLines(network: InterfaceType, client: ClientType) {
  return Object.entries(amneziaSettings(network, client))
    .filter(([, value]) => typeof value === 'boolean' || value)
    .map(
      ([key, value]) =>
        `${key} = ${typeof value === 'boolean' ? (value ? 'on' : 'off') : value}`
    );
}
