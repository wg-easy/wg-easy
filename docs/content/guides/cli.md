---
title: CLI
---

If you want to use the CLI, you can run it with

### Docker Compose

```shell
cd /etc/docker/containers/wg-easy
docker compose exec -it wg-easy cli
```

### Docker Run

```shell
docker run --rm -it \
    -v ~/.wg-easy:/etc/wireguard \
    ghcr.io/wg-easy/wg-easy:15 \
    cli
```

### Reset Password

If you want to reset the password for the admin user, you can run the following command:

#### By Prompt

```shell
cd /etc/docker/containers/wg-easy
docker compose exec -it wg-easy cli db:admin:reset
```

You are asked to provide the new password

#### By Argument

```shell
cd /etc/docker/containers/wg-easy
docker compose exec -it wg-easy cli db:admin:reset --password <new_password>
```

This will reset the password for the admin user to the new password you provided. If you include special characters in the password, make sure to escape them properly.

### Show Clients

List all clients that are currently configured with details such as client ID, Name, Public Key, and enabled status.

```shell
cli clients:list
```

### Show Client QR Code

Use this command when wg-easy manages the client's private key. Scan the QR code with a compatible VPN app to import the configuration. For a device that holds its own private key, use the [configuration template](./clients.md#share-a-configuration).

```shell
cli clients:qr <client_id>
```

Replace `<client_id>` with the actual client ID. The CLI reads the client's saved interface. If you set `WG_INTERFACE` for the CLI, it must match that interface.

By default, the CLI uses the running server's protocol, including from a separate container that shares the configuration volume. With the server stopped, the CLI uses its own AmneziaWG settings and available modules. To force a protocol, set `EXPERIMENTAL_AWG=true` with `OVERRIDE_AUTO_AWG=wg` or `OVERRIDE_AUTO_AWG=awg`. Setting `EXPERIMENTAL_AWG=false` always selects WireGuard.

/// warning | IPv6 Support

IPv6 support is enabled by default, even if you disabled it using environment variables. To disable it pass the `--no-ipv6` flag when running the CLI.

```shell
cli clients:qr <client_id> --no-ipv6
```

///
