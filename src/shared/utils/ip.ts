import { parseIp } from 'ip-bigint';
import type { parseCidr } from 'cidr-tools';

export function gatewayNumber(cidr: ReturnType<typeof parseCidr>) {
  const { number } = parseIp(cidr.ip);
  // Network-address CIDRs keep the first host as the gateway for older setups.
  return number === cidr.start && number < cidr.end ? cidr.start + 1n : number;
}
