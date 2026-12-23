---
title: Upgrade from 15.5 to 15.6
---

Keep your existing `/etc/wireguard` volume. wg-easy upgrades the database on startup. Most devices can keep their profiles. Plan for a short disconnect while the container is replaced.

Running `:edge`, `:development` or a pre-release build? Check the [clean shutdown requirements](./index.md#development-images) first.

## Upgrade checklist

1. **Before stopping 15.5**, pause automatic updates, record your image version and check the settings below. Review custom hooks before the first start because they can run differently in 15.6.
2. **Stop 15.5 and back up the entire volume**, including hidden files and permissions. Keep a copy of your deployment settings. With Compose, use `docker compose down` without `-v`. Keep the backup private because it contains keys.
3. **While stopped**, make any [gateway adjustment](#keep-the-previous-server-and-client-addresses) and [check shared networking](#shared-network-namespace-cleanup) if applicable.
4. **Start 15.6** with the same writable directory mounted at `/etc/wireguard`. Mounting only `wg0.conf` is insufficient. Run only one instance on the volume. Older releases can still write to it. For Compose, select the intended image tag and follow the [update commands](../../examples/tutorials/basic-installation.md#update-wg-easy).
5. **[Verify the upgrade](#verify-the-upgrade)** in the admin panel and test a device before resuming automatic updates.

## Before you stop 15.5

If your [`WG_INTERFACE`](../config/optional-config.md#wireguard-interface) ends in `+`, choose a different name for 15.6. Review the sections that apply to your installation. Even a server with per-client filtering disabled may need [temporary firewall rules](#firewall).

| If you use…                                      | Check before updating                                                            |
| ------------------------------------------------ | -------------------------------------------------------------------------------- |
| Custom pools or manual client IPs                | [Gateway and reserved addresses](#keep-the-previous-server-and-client-addresses) |
| Custom server hooks                              | [Bash commands, comments and file paths](#server-hooks)                          |
| Per-client filtering                             | [DNS, admin access and firewall support](#firewall)                              |
| Site routes or configured endpoints              | [Route ownership, priorities and accepted formats](#routes-and-peer-endpoints)   |
| AmneziaWG, userspace or custom images            | [Drivers, padding and MTU](#drivers-and-mtu)                                     |
| Host networking or a shared namespace            | [Exclusive interface name and leftover rules](#shared-network-namespace-cleanup) |
| Scripts, reverse proxies or custom health checks | [API and health checks](#api-and-health-checks)                                  |

### Keep the previous server and client addresses

Check both pools in **Admin Panel → Interface**. With `10.8.0.0/24` or `10.8.0.1/24`, the gateway stays at `10.8.0.1`. The same rule applies to IPv6.

- **Other host addresses** become the gateway in 15.6. For example, with `10.8.0.2/24`, 15.5 used `10.8.0.1`. Version 15.6 uses `10.8.0.2` and reassigns any client using it. To keep the old gateway, follow the SQLite steps below. The 15.5 **Change CIDR** form can renumber clients even within the same subnet.
- **Manually assigned clients** can no longer use the first or last address of either pool, including `fd00::ff` in `fd00::/120`. Before stopping 15.5, move affected clients to free addresses inside the range, excluding the gateway. Otherwise 15.6 reassigns them at startup. Update each affected device.

**Optional SQLite adjustment.** Only after stopping 15.5 and backing up the volume, open `wg-easy.db` with SQLite. Use the network address of the affected pool and keep the prefix length. This example applies only to `wg0` with `10.8.0.2/24`. For IPv6, use `ipv6_cidr` and the corresponding IPv6 network.

```sql
SELECT name, ipv4_cidr, ipv6_cidr FROM interfaces_table;
UPDATE interfaces_table SET ipv4_cidr = '10.8.0.0/24'
WHERE name = 'wg0' AND ipv4_cidr = '10.8.0.2/24';
```

Repeat the `SELECT` before starting 15.6. The example keeps `10.8.0.1` on the server and leaves `10.8.0.2` available to the client.

### Server hooks

wg-easy now manages the tunnel directly. Review **all four server hooks** in **Admin Panel → Hooks** before the first start.

- Each hook runs in a fresh Bash shell. Version 15.5 flattened line breaks. A command on the line after a comment can now run. Comment out every inactive line and keep arguments together.
- With AmneziaWG, `awg-quick` discarded text after `#`, even inside words or quotes. Bash preserves `office#lan` and executes subsequent commands. Use a space before an unquoted `#` to start a comment.
- Replace private helpers such as `add_route` with Linux commands. Use `"$CONFIG_FILE"` for the tunnel's private configuration and explicit paths for scripts such as `/etc/wireguard/firewall.sh`. The public export may contain pending settings.
- Shutdown runs the commands saved when the tunnel started. A failed `PreDown` no longer prevents interface removal or `PostDown`. Move checks that must prevent shutdown to the service requesting it.
- Run checks that require a reply from a VPN peer **after** startup. Traffic can be blocked during `PostUp`.

See the [hook reference](../../guides/admin.md#hooks) for supported helpers and recovery steps.

### Firewall

**If per-client filtering is enabled**, 15.6 also filters traffic to the VPN server itself. Check each client's [Firewall Allowed IPs](../../guides/clients.md#firewall-allowed-ips) or inherited Allowed IPs. For a gateway at `10.8.0.1`, allow `10.8.0.1:51821/tcp` for clients that need the web UI and `10.8.0.1:53` for DNS over TCP and UDP. Use your actual addresses and ports. An override replaces the inherited list, so include all required destinations.

Filtering requires comment support, the `raw` table and `-m conntrack --ctstate ESTABLISHED --ctdir REPLY` for each enabled IP family, even with no clients. See [firewall requirements](../../guides/admin.md#per-client-firewall).

**Even with filtering off**, renumbering clients or restoring access can require temporary rules that block traffic in both directions. The container needs the `filter` table, `iptables` and `iptables-restore`, plus their IPv6 equivalents when IPv6 is enabled. During a protected `PostUp` it also needs `raw` and `mangle`. Missing support can block a restart or leave the VPN down.

### Routes and peer endpoints

- Use one numeric IP or CIDR per entry in **Server Allowed IPs**, **Allowed IPs** and client defaults. Write `192.0.2.0/24` in place of a dotted mask. Remove comments, aliases, leading zeros in prefix lengths and signed additions or withdrawals. Split comma-separated lists. Put ports and protocols in **Firewall Allowed IPs**. Remove IPv6 zones such as `%eth0` from routes, firewall rules and the IPv6 pool, even with IPv6 disabled.
- Each enabled client owns its assigned VPN addresses. Remove any duplicate `/32` or `/128` entry from another peer. IPv4 peer routes now use metric 1. Give backup routes for the same prefix and table a higher metric.
- If **Routing Table** is `auto` and a peer advertises `0.0.0.0/0` or `::/0`, [check the routing rules](../../guides/admin.md#routing-through-a-client). The two priorities immediately before that family's main lookup must be free. Earlier rules can still send traffic outside the VPN. The firewall mark and table ID can differ. Automatic defaults require `iptables` for IPv4 or `ip6tables` for IPv6.
- For a configured peer endpoint use a hostname, dotted-decimal IPv4 address or bracketed IPv6 address with a numeric port from 1 to 65535, such as `vpn.example.com:51820` or `[2001:db8::1]:51820`. Remove aliases with underscores, spaces, comments, named ports and abbreviated or octal addresses. Clear port-zero placeholders for roaming clients. The manager uses the system resolver with bounded timeouts and ignores `WG_ENDPOINT_RESOLUTION_RETRIES`.

### Drivers and MTU

- For userspace fallback, expose `/dev/net/tun`. Custom images need `wireguard-go` or `amneziawg-go` on `PATH`. Replace AmneziaWG 1.5 or 2.0 userspace daemons with the bundled version or a compatible modern one. Kernel and client requirements are separate.
- For link-local endpoints such as `[fe80::1%eth0]:51820`, check the host route on userspace WireGuard. It selects the first outbound interface. Use a routable address with userspace AmneziaWG.
- Check [AmneziaWG parameters](../config/amnezia.md) on the interface, clients and defaults. Remove inline comments from I1–I5 and clear unused placeholders such as `off`. Replace an all-zero header protection key or clear it on both ends. Changing or clearing `S4` can require a restart. Wait for it to succeed before distributing profiles.
- If you edited the AmneziaWG interface directly in SQLite, check **Admin Panel → Interface**. Set `Jc` to 1–128 and `H1`–`H4` to values or ranges within 5–2147483647, or clear unused fields. Unsupported values, including an isolated zero header, stay saved and can prevent startup until corrected. wg-easy initializes the historical set of four zero headers automatically.
- You can rename an AmneziaWG client or change the host in **Admin Panel → Config** without changing fractional junk settings or conflicting `Jmin` and `Jmax` values saved in 15.5. If you edit either bound, use a whole number or clear the field. The resulting `Jmax` must be at least as large as `Jmin`. A blank bound counts as zero.
- Before creating an AmneziaWG client, correct any conflicting bounds and fractional `Jc`, `Jmin` or `Jmax` defaults in **Admin Panel → Config**.
- Use whole numbers for ports, MTU and keepalive seconds. With IPv6 enabled, wg-easy raises a saved server MTU below 1280 to 1280 at runtime. [Automatic MTU](../../guides/admin.md#automatic-server-mtu) can differ from `wg-quick`. For a single known IPv4 WireGuard endpoint on a 1500-byte path, expect 1440 instead of 1420. Set an explicit value if needed.

### API and health checks

- The [API is unstable](../api.md). [Client lists](../api.md#list-clients) are paginated. Read `clients` and `total` from the response and request subsequent pages. Use a date or an ISO timestamp with a time zone when setting an expiration.
- When saving [client defaults](../api.md#client-defaults), include the boolean `defaultGeneratePreSharedKey` in `POST /api/admin/userconfig`.
- With a nonempty `TRUSTED_PROXIES` list, send a matching [Origin header](../api.md#csrf-protection) on writes. Check the proxy's public host, scheme and port.
- The image expects HTTP 204 from `/api/health` on the local TCP or Unix socket. Use a fixed container port (default `51821`). The published host port can vary. Supply a custom check for a dynamic listener, a different bind address or direct TLS. For direct TLS, verify the certificate over HTTPS. A reverse proxy terminating TLS can keep the bundled HTTP check.

## Shared network namespace cleanup

Skip this section if the old container's network namespace disappears with it. For host networking, run these checks on the host. Otherwise run them in the shared namespace.

**After stopping 15.5**, run `ip -d link show`. Reserve [`WG_INTERFACE`](../config/optional-config.md#wireguard-interface) exclusively for wg-easy. It can remove an existing kernel VPN in group 0 with that name even without a recovery record. Choose a free name if another service uses it.

If you used per-client filtering, check for leftover rules as root. Use the old iptables backend (legacy or nft) and replace `wg0` with your old interface name throughout.

```sh
ip link show dev wg0
iptables -S | grep -F WG_CLIENTS_wg0
```

Confirm the interface is gone. Version 15.5 used one `FORWARD` jump. The chain contains client ACCEPT rules with comments such as `client 1: laptop`, then a DROP. It can contain just the DROP.

**Only remove rules you can confirm belong to the stopped instance.** If the chain is absent, skip that family. If ownership is uncertain, another service references the chain or you see a `WG_OWNER_` reference, leave it intact and resolve the conflict with the owner.

If the following jump is the only reference, remove it and the chain together. If 15.5 stopped before attaching the jump and the chain has **no references**, omit the `-D FORWARD` line.

```sh
iptables-restore --noflush <<'EOF'
*filter
-D FORWARD -i wg0 -j WG_CLIENTS_wg0
-F WG_CLIENTS_wg0
-X WG_CLIENTS_wg0
COMMIT
EOF
```

For IPv6, repeat the ownership check and cleanup independently with `ip6tables` and `ip6tables-restore`. Inspect the rules again before starting 15.6.

## Verify the upgrade

1. Open **Admin Panel → Interface**. If startup reports [invalid settings](../../guides/admin.md#repair-invalid-peer-settings), correct the affected clients one at a time. Recovery can omit malformed endpoints and site prefixes from the export while preserving them in SQLite.
2. Check [tunnel readiness and pending changes](../api.md#tunnel-status). A ready tunnel can still be using the previous settings. Correct any reported problem before selecting **Restart Interface**. [Inspect failed hooks](../../guides/admin.md#if-a-hook-fails) before acknowledging them.
3. Reconnect a client and test DNS, routed sites and any required gateway services. Give a new profile to every client whose address changed, even if you later restore the old gateway.

For future edits, check [which changes need a restart](../../guides/admin.md#save-or-restart). This includes changing the listen port, adding the first or removing the last managed default route in either family, and changing the table of a managed default.

## Rolling back to 15.5

The simplest rollback uses the original image and the complete backup made with 15.5 stopped. Restoring it also restores old permissions and keys. Record later changes before stopping 15.6.

If you need to reuse the **upgraded database**, make these changes in 15.6 first.

- Check both saved pools, including pending edits. Version 15.5 uses the first host as the gateway. Under **Change CIDR**, enter the network address with the same prefix for any explicit gateway, such as `10.8.0.0/24` or `fd00::/64`. Choose a larger subnet for a single-address pool. Select **Restart Interface** and update affected profiles and gateway references.
- Set numeric MTUs for the interface, affected clients and client defaults. [Add a preshared key](../../guides/clients.md#actions) for every client you intend to enable and update the device. Version 15.5 writes missing values as `null`, which can prevent the tunnel or profile from loading.
- For device-held keys, keep the completed profile on the device or [complete a template](../../guides/clients.md#share-a-configuration) before rollback. Version 15.5 downloads and QR codes for these clients contain `PrivateKey = null`. Replace `null` on the device with the matching private key before importing.

For either path, resolve pending removals and [hook failures](../../guides/admin.md#if-a-hook-fails), stop 15.6 cleanly and verify that the interface, routes, firewall rules and hook effects are gone. Version 15.5 cannot recognize unfinished work in the Go journal. Save a separate copy of the stopped 15.6 volume. If restoring the old backup, restore it into an empty volume. Keep VPN traffic blocked until you have reapplied later revocations, permissions and key changes.
