---
title: API
---

/// warning | Unstable API

The API is still in development. Endpoints, request fields and response formats can change without notice. Check your scripts against the version you plan to deploy.

///

This page covers common requests under `/api`. The full set of routes is in `src/server/api/` and request schemas are in `src/shared/contracts/`.

## Authentication

Most authenticated endpoints accept the Web UI's session cookie or HTTP Basic Authentication with your login username and password.

Check the setup step and completion flag with `GET /api/setup/status` (`step` and `done`). After creating the first administrator with `POST /api/setup/2`, sign in to obtain the administrator's session cookie. The following endpoints accept only an administrator session cookie and are available only while setup is unfinished.

| Request                   | Purpose                              |
| ------------------------- | ------------------------------------ |
| `GET /api/setup/4`        | Get suggested endpoint addresses     |
| `POST /api/setup/4`       | Save the endpoint and finish setup   |
| `POST /api/setup/migrate` | Import a v14 backup and finish setup |

Basic Authentication is unavailable for accounts with 2FA enabled and when `DISABLE_PASSWORD_AUTH=true`. A session established through the normal sign-in flow, including 2FA when required, can still access the API. API requests follow the signed-in user's permissions.

Basic Authentication failures are logged as `Security failure: type=basic`. wg-easy does not implement rate limiting. Configure your reverse proxy or an external security tool to protect requests using Basic Authentication on **all API routes**, as limiting only `/api/auth/password` does not cover them. Configure [`TRUSTED_PROXIES`](./config/optional-config.md#trusted-proxies) so that security logs contain the original client IP address.

## CSRF Protection

In this major release, CSRF origin checks are enabled only when
[`TRUSTED_PROXIES`](./config/optional-config.md#trusted-proxies) contains at least
one address or CIDR. Enabling the check protects **all state-changing requests**,
including direct requests, login, setup, and Basic Authentication.

An unset or empty list preserves compatibility by disabling this check.
Authentication still applies, but malicious websites may be able to trigger
actions using credentials automatically supplied by a browser.

**The check will be enabled by default in the next major release, including
when `TRUSTED_PROXIES` is unset.** Update proxies and API scripts before upgrading.

When enabled, POST, PUT, PATCH, and DELETE requests require an `Origin` matching
the public URL's scheme, host, and port, without a path or trailing slash.
Only an absent `Origin` may fall back to a same-origin `Referer`. Missing,
empty, `null`, or mismatched source origins cause HTTP 403, even with valid credentials.

Browsers normally supply these headers. When writing to `https://vpn.example.com`, include this header in your script.

```http
Origin: https://vpn.example.com
```

Behind a proxy, follow the [public URL configuration](./config/optional-config.md#public-urls-and-cookies).
An incorrect host, port, or scheme causes HTTP 403 on legitimate writes,
including login and setup.

## List clients

**Changed in 15.6** — `GET /api/client` used to return an array. It now returns an object with `clients`, `total`, `page` and `pageSize`. The total counts all matching clients visible to your account. Pages start at 1 and default to 25 clients. The maximum page size is 100. A page beyond the end returns the last available page.

For example, this Python script uses Basic Authentication to list client IDs and names across all pages.

```python
from getpass import getpass

import requests

url = "https://vpn.example.com/api/client"
auth = (input("Username: "), getpass())
page = 1
while True:
    response = requests.get(url, auth=auth, params={"page": page, "pageSize": 100}, timeout=15)
    response.raise_for_status()
    data = response.json()
    for client in data["clients"]:
        print(client["id"], client["name"])
    if data["page"] * data["pageSize"] >= data["total"]:
        break
    page = data["page"] + 1
```

| Query parameter | Accepted values                                                                                 |
| --------------- | ----------------------------------------------------------------------------------------------- |
| `filter`        | Part of a client name, IPv4 address or IPv6 address                                             |
| `status`        | `all`, `enabled`, `disabled`, `online`, `offline`. The last two require live tunnel statistics. |
| `expiry`        | `all`, `permanent`, `expired`, `expiring` (within seven days)                                   |
| `sortBy`        | `name` (default), `createdAt`, `ipv4Address`, `expiresAt`                                       |
| `sort`          | `asc` (default) or `desc`                                                                       |

## Manage clients

Use JSON request bodies with `Content-Type: application/json`. Replace `{id}` with the numeric client ID.

| Request                                | What to send                                                                                                         |
| -------------------------------------- | -------------------------------------------------------------------------------------------------------------------- |
| `POST /api/client`                     | `name` and `expiresAt`. Optionally include a device's `publicKey`. Returns the new `clientId`.                       |
| `POST /api/client/bulk`                | `action` (`enable`, `disable` or `delete`) and `clientIds` (1–100 positive integers). Returns the affected `count`.  |
| `PUT /api/client/{id}/publicKey`       | `currentPublicKey` and the replacement `publicKey` for a device-held key.                                            |
| `PUT /api/client/{id}/keyMode`         | `currentPublicKey` and `mode`. For `device`, include `publicKey`. For `managed`, wg-easy generates a fresh key pair. |
| `POST /api/client/{id}/rotateKeyPair`  | No body. Rotates a managed key pair.                                                                                 |
| `POST /api/client/{id}/preSharedKey`   | No body. Adds or rotates the preshared key.                                                                          |
| `DELETE /api/client/{id}/preSharedKey` | No body. Removes the preshared key.                                                                                  |

Set `expiresAt` to `null` for permanent access, a date such as `2030-01-01` for midnight UTC, or an ISO timestamp with a time zone such as `2030-01-01T18:00:00+01:00`.

Read `GET /api/client/{id}` for the current public key and `hasPrivateKey`. When `hasPrivateKey` is false, `GET /api/client/{id}/configuration` returns a [template to complete on the device](../guides/clients.md#share-a-configuration). Update the device after rotating keys.

## Client defaults

When updating defaults, start with `GET /api/admin/userconfig`. Edit the returned settings and send them to `POST /api/admin/userconfig`. As of 15.6, include the boolean `defaultGeneratePreSharedKey` even if you leave it unchanged. It controls whether new clients receive a preshared key.

## Tunnel status

A successful settings save confirms that wg-easy stored the values. To check whether they are active, read `GET /api/admin/interface` as an administrator.

- `restartRequired`, `pendingFields`, `restartReason` and `routingRestartReason` describe changes or failures that may need a restart.
- `syncPending` and `syncReason` describe live updates and warnings. Both a restart and a live update can be pending.

After `POST /api/admin/interface/restart`, read the interface status again. The public `GET /api/health` endpoint returns HTTP 204 when the tunnel is ready and 503 otherwise. A [restored tunnel](../guides/admin.md#when-a-change-needs-attention) can return 204 while still using the previous settings.
