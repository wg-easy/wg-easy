import { defineCommand } from 'citty';
import { consola } from 'consola';
import { eq } from 'drizzle-orm';

import { db, schema } from '#cli/db';
import {
  decodeHooks,
  hookColumns,
  omitRawHooks,
} from '#db/repositories/hooks/columns';
import { cliTunnelKind, WG_ENV } from '#server/utils/config';
import { validateInterfaceName } from '#server/utils/interfaceName';
import { generateClientConfig } from '#server/features/vpn/configuration';
import { encodeQRCodeTerm, templateQrMessage } from '#server/utils/qr';

export default defineCommand({
  meta: {
    name: 'clients:qr',
    description: 'Generate QR code for a client',
  },
  args: {
    id: {
      required: true,
      type: 'positional',
    },
    ipv6: {
      required: false,
      type: 'boolean',
      default: true,
    },
  },
  async run(ctx) {
    const clientId = Number(ctx.args.id);
    const enableIpv6 = ctx.args.ipv6;

    if (Number.isNaN(clientId)) {
      consola.error('Invalid client ID');
      return;
    }

    consola.info('Generating QR code for client...');

    // Resolve the client's interface and defaults in the same SQLite snapshot.
    const row = await db.query.client.findFirst({
      columns: omitRawHooks,
      extras: hookColumns(schema.client),
      where: eq(schema.client.id, clientId),
      with: { interface: { with: { userConfig: true } } },
    });
    if (!row) {
      consola.error(`Client with ID ${clientId} not found`);
      return;
    }

    const client = decodeHooks(row);
    const wgInterface = client.interface;
    if (!wgInterface) {
      consola.error('WireGuard interface not found');
      return;
    }

    const interfaceName = validateInterfaceName(wgInterface.name);
    if (process.env.WG_INTERFACE && interfaceName !== WG_ENV.WG_INTERFACE) {
      throw new Error(
        `Client ${clientId} does not belong to interface ${WG_ENV.WG_INTERFACE}`
      );
    }

    const userConfig = wgInterface.userConfig;
    if (!userConfig) {
      consola.error('User config not found');
      return;
    }

    if (!client.privateKey) {
      consola.error(templateQrMessage);
      process.exitCode = 1;
      return;
    }

    const clientConfig = generateClientConfig(wgInterface, userConfig, client, {
      enableIpv6,
      amnezia: (await cliTunnelKind(interfaceName)) === 'amneziawg',
    });

    consola.log(encodeQRCodeTerm(clientConfig));
  },
});
