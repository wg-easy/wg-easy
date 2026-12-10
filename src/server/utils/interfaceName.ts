/**
 * Default interface name
 */
const DEFAULT_INTERFACE_NAME = 'wg0';

/**
 * `wg-quick` compliant interface naming
 */
const INTERFACE_NAME_REGEX = /^[a-zA-Z0-9_=+.-]{1,15}$/;

export function parseInterfaceName(value: string | undefined): string {
  return validateInterfaceName(value || DEFAULT_INTERFACE_NAME);
}

export function validateInterfaceName(value: string): string {
  if (value.endsWith('+')) {
    throw new Error(
      'WG_INTERFACE cannot end in + because iptables treats it as a wildcard. Choose a different interface name.'
    );
  }
  if (!INTERFACE_NAME_REGEX.test(value) || value === '.' || value === '..') {
    throw new Error(`Invalid interface name: ${value}`);
  }

  return value;
}
