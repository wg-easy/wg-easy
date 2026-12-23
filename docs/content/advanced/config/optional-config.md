---
title: Optional Configuration
---

You can set these environment variables to configure the container. They are not required, but can be useful in some cases.

| Env                     | Default   | Example                     | Description                                                              |
| ----------------------- | --------- | --------------------------- | ------------------------------------------------------------------------ |
| `PORT`                  | `51821`   | `6789`                      | TCP port for Web UI.                                                     |
| `HOST`                  | `0.0.0.0` | `localhost`                 | IP address web UI binds to.                                              |
| `INSECURE`              | `false`   | `true`                      | Allow cookies over HTTP; also selects the fallback public URL scheme     |
| `DISABLE_IPV6`          | `false`   | `true`                      | If IPv6 support should be disabled                                       |
| `DISABLE_VERSION_CHECK` | `false`   | `true`                      | Disable checks for new wg-easy releases                                  |
| `TRUSTED_PROXIES`       |           | `172.18.0.2,fd00:1234::/64` | Trusted proxy IPs/CIDRs; a nonempty list also enables CSRF origin checks |
| `WG_INTERFACE`          | `wg0`     | `wg1`                       | Name of the WireGuard interface                                          |

/// note | IPv6 Caveats

Disabling IPv6 will disable the creation of the default IPv6 firewall rules and won't add a IPv6 address to the interface and clients.

You will however still see a IPv6 address in the Web UI, but it won't be used.

This option can be removed in the future, as more devices support IPv6.

///

## Docker and Podman secrets

wg-easy can read OAuth client secrets and the unattended setup password from mounted files. For each credential, set either its environment variable or its `_FILE` variant. The `_FILE` value is the path **inside the container**.

For example, save your Google OAuth client secret in `./secrets/google_client_secret` next to your Compose file, then merge this snippet into your configuration.

```yaml
services:
    wg-easy:
        environment:
            OAUTH_PROVIDERS: google
            OAUTH_GOOGLE_CLIENT_ID: your-client-id
            OAUTH_GOOGLE_CLIENT_SECRET_FILE: /run/secrets/google_client_secret
        secrets:
            - google_client_secret

secrets:
    google_client_secret:
        file: ./secrets/google_client_secret
```

wg-easy reads every configured secret file at startup, including files for disabled OAuth providers. Each file must contain valid UTF-8. wg-easy removes one final line ending (LF or CRLF) and preserves all other characters, including spaces.

Startup fails if both variables are set, the file is unreadable or contains invalid UTF-8, or the resulting secret is empty. The error names the affected variable. Restart wg-easy after rotating an OAuth client secret.

See [OAuth provider configuration](./external-authentication.md#provider-configuration) and [unattended setup](./unattended-setup.md) for the supported variable names.

## Trusted Proxies

Set `TRUSTED_PROXIES` when wg-easy runs behind a reverse proxy and needs to use
the public host, protocol, or client IP. Supply a comma-separated list of the
proxy's source IPv4/IPv6 addresses or CIDRs:

```yaml
environment:
    - TRUSTED_PROXIES=172.18.0.2,fd00:1234::/64
```

Only requests from these addresses may supply `X-Forwarded-Host`,
`X-Forwarded-Proto`, and `X-Forwarded-For`. The forwarded client IP is used in
security logs. Proxies must replace client-supplied forwarded headers and
report the public scheme, including when there are multiple proxy layers.
Only trust actual proxy addresses; invalid entries prevent startup. Restart
the container after changing this setting.

### Public URLs and cookies

CSRF checks and OAuth redirects/callbacks use the same public URL rules:

- Preserve the public `Host`, or supply `X-Forwarded-Host` from a trusted proxy.
  Include any non-default public port.
- A trusted `X-Forwarded-Proto` supplies the scheme when its first
  comma-separated value is `http` or `https`.
- Missing, invalid, or untrusted protocol headers retain the existing fallback:
  HTTPS with `INSECURE=false`, HTTP with `INSECURE=true`.

An incorrect public URL can cause CSRF rejections or OAuth redirect URI
mismatches. Existing proxies without protocol forwarding retain the fallback.

`INSECURE` still controls the session cookie's `Secure` attribute independently:
`true` permits cookies over HTTP. Trusted `X-Forwarded-Proto: https` allows
HTTPS writes with that setting, but does not secure the cookie. Keep
`INSECURE=false` for HTTPS deployments, even over an HTTP upstream connection.

### CSRF implications

In this major release, a nonempty list also enables [CSRF origin checks](../api.md#csrf-protection)
for all writes, including direct requests. This applies even when proxies were
configured only for logging. API scripts must then supply a matching `Origin`
or a same-origin `Referer` when `Origin` is absent.

Leaving the list unset or empty ignores forwarded headers and disables the
origin check. See [CSRF protection](../api.md#csrf-protection) for the security
implications and the planned default enforcement in the next major release.

## WireGuard Interface

Reserve `WG_INTERFACE` (default `wg0`) exclusively for wg-easy. On startup and restart, wg-easy can **delete and recreate an existing kernel WireGuard or AmneziaWG tunnel** with this name. This includes a tunnel in the default interface group (0) with no recovery record. In a shared network namespace, including `network_mode: host`, choose a name that no other service uses. Stop wg-easy before another program reconfigures, renames or replaces the interface.

wg-easy's lifecycle hooks can configure the interface while they run, for example to set its MTU. A background process that continues to reconfigure the interface after its hook returns counts as an independent program. Other services can manage their own routes through the interface and must reinstall those routes if a tunnel restart removes them.

```yaml
environment:
    - WG_INTERFACE=wg1
```

Use 1–15 ASCII letters, digits or the characters `_`, `=`, `+`, `.` and `-`. wg-easy rejects `.`, `..` and names ending in `+`.

If your current name ends in `+`, stop wg-easy, set `WG_INTERFACE` to an unused name and start it with the same volume. Update any custom hooks or host rules that use the old name.
