---
title: Migrate from v14 to v15
---

Version 15 stores its settings in SQLite. Start a fresh v15 installation and import your v14 `wg0.json` during setup. If you already run v15, use the [upgrade guide for your version](./index.md).

## Back up v14

1. Check the [host requirements](../../getting-started.md#preliminary-steps). The v15 image does not support ARMv6 or ARMv7.
2. Select **Backup** in the v14 web UI or copy `wg0.json` from the configuration volume. Store it privately because it contains keys.
3. Save your old container settings and environment variables separately. The import does not restore them.
4. Stop the old container with `docker compose down` or `docker stop wg-easy`. Keep the old volume for rollback. If you used `docker run`, rename the stopped container before reusing its name.

## Import the backup

1. Follow [Basic Installation](../../examples/tutorials/basic-installation.md) with a fresh volume. If you access the web UI over HTTP, set [`INSECURE=true`](../config/optional-config.md) on the new container.
2. Open the [setup wizard](../../guides/setup.md), create the first administrator and sign in.
3. When asked whether you have an existing setup, select **Yes**, choose `wg0.json` and select **Upload**.
4. When the dashboard opens, review the public host, port, DNS and Allowed IPs in the [Admin Panel](../../guides/admin.md). Imported clients inherit the global DNS and Allowed IPs. Reapply any other settings you need and test a client.

## If the import fails

wg-easy checks the entire backup, including disabled clients, before saving it. Correct the reported field in a copy of the backup and upload it again. Setup stays open.

- The server needs a matching key pair. Every client needs a public key. All public keys must be unique.
- Each client needs a unique IPv4 host address in the server's `/24`. Exclude the network, gateway and broadcast addresses.
- Client `privateKey` and `preSharedKey` fields can be omitted, set to `null` or left empty. Without a private key, the client uses a [device-held key](../../guides/clients.md#share-a-configuration). A supplied private key must match its public key.
- A missing or all-zero preshared key disables presharing. An all-zero private key is invalid for both the server and clients.
