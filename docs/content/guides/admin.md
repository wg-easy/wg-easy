---
title: Admin Panel
---

Open the user menu in the top-right corner and select **Admin Panel**. Choose **General**, **Config**, **Interface**, or **Hooks** in the sidebar. Use **Save** to apply form changes and **Revert** to discard unsaved changes.

## General Settings

- **Session Timeout**: Duration in seconds for the login cookie when **Remember me** is selected.
- **Metrics → Password**: Optional bearer password shared by the metrics endpoints. Enter a password or an Argon2 hash. Requests must send the original password as `Authorization: Bearer <password>`. Leaving this empty allows access without authentication when an endpoint is enabled.
- **Prometheus**: Enable `/metrics/prometheus`. See the [Prometheus guide](../advanced/metrics/prometheus.md) for a scrape configuration.
- **JSON**: Enable `/metrics/json` for peer counts and per-client connection and traffic statistics.

## Client Configuration

**Config** controls the connection details and defaults used in generated client configurations.

### Connection

- **Host**: The public hostname or IP address clients connect to. **Suggest** offers detected addresses and a hostname to choose from. IPv6 addresses work with or without brackets; generated endpoints include the required brackets.
- **Port**: The public UDP port clients connect to. This is separate from the listening port under **Interface**. Keep both ports and any Docker port mapping or router forwarding consistent with your setup.

After changing the host or port, distribute updated configurations to existing devices.

### Allowed IPs and DNS

These lists are used by clients that have no per-client override. Changes affect subsequently generated configurations for those clients, including existing clients. Devices need to import the updated configuration to use the new values.

Use one entry per row. **Add** creates an entry, the remove button deletes it, and the up/down arrows reorder entries. Allowed IPs controls routing in the client configuration; use [Per-Client Firewall](#per-client-firewall) to enforce destination restrictions on the server.

### Advanced

These defaults only affect newly created clients:

- **Generate Preshared Keys**: Enabled by default. Disable it to create clients without a preshared key. Existing keys remain unchanged; individual clients still support adding, rotating, or removing a preshared key.
- **MTU**: The maximum transmission unit written to the client configuration. Leave empty for automatic detection.
- **Persistent Keepalive** accepts a whole number of seconds from 0 to 65535. Set it to `0` to disable keepalives.

When AmneziaWG is active, **Config** also provides default obfuscation parameters for new clients. See [AmneziaWG](../advanced/config/amnezia.md) for details.

## Interface Settings

- **Port** is the UDP port on which the server listens. To change it on a running interface, free the new port before selecting **Restart Interface** and keep it available through the down hooks. On a cold start, or when reclaiming the previous port after `PostDown`, a `PreUp` hook can free the port before it exits. Set the public port that clients connect to under **Config**.
- **Device** is the network interface used by the default forwarding rules, such as `eth0`.
- **MTU** sets the maximum packet size in bytes. Leave it empty for automatic detection. For a manual value, use 1280–9000 with IPv6 enabled or 1024–9000 for IPv4 only. Changes take effect as soon as you save. If only the underlying route or its MTU changes, select **Restart Interface** to recalculate the automatic MTU.
- **Routing Table** controls where wg-easy installs routes. Choose `auto` for automatic routing, `off` to manage routes yourself, or enter a routing table ID.
- **AmneziaWG Obfuscation Parameters** appear when AmneziaWG is active. If the driver needs a fresh interface to reset a parameter, the panel shows **Restart required**. The associated MTU change waits for the restart too. [AmneziaWG settings and client compatibility](../advanced/config/amnezia.md)

If PostUp changes the interface MTU, wg-easy preserves that value during live saves. A hook that writes the value already on the interface is indistinguishable from one that only changes routes. Set the interface MTU explicitly in the admin panel if it must stay fixed.

With AmneziaWG transport padding, restart checks account for the firewall marks a startup hook could set. On hosts with many overlapping mark rules, wg-easy uses the smallest MTU among candidate routes when it cannot check every possible path. If you change PreUp, its configuration inputs, or PostUp while using transport padding, save an explicit MTU before restarting. The manager cannot measure a route that the new hook has yet to create. After the hook runs, you can switch back to automatic MTU.

### Change the VPN address range

Use **Change CIDR** to save a new address range. For example, `10.8.0.0/24` gives the server the address `10.8.0.1`. To use a different server address in that range, enter it directly, such as `10.8.0.15/24`. The same rule applies to IPv6. An IPv4 `/32` or IPv6 `/128` pool assigns its only address to the server. Choose a larger pool to add clients.

Select **Restart Interface** to apply the new range, port and device. Clients briefly disconnect. Until then, downloads use the current addresses, and adding a client requires space in both ranges. Startup hooks see the proposed addresses in `$CONFIG_FILE`. wg-easy saves the new client addresses after the replacement finishes startup. If startup fails, the previous addresses stay in the database for the next attempt. After the restart, give a new profile to each client whose address changed. An automatic restart after a tunnel process crashes can also apply these saved settings.

If a new pool includes a peer's public endpoint, keep a more-specific uplink route in place across the restart. When the running tunnel has shutdown hooks, wg-easy excludes main-table routes that Linux reported as added or changed during its startup hooks. It identifies each route by prefix and metric. If a startup command finds an identical route already in place, Linux may leave it untouched. Make sure your shutdown hooks preserve any existing uplink route the replacement needs.

### Routing through a client

Add a network to the client's **Server Allowed IPs** to reach it through that client. With **Routing Table** set to `off`, peer changes take effect live and you manage the host routes yourself. [Server Allowed IPs](./clients.md#server-allowed-ips)

With `auto` or a numeric table, select **Restart Interface** after adding the first or removing the last gateway for IPv4 (`0.0.0.0/0`) or IPv6 (`::/0`). You also need to restart when changing the table for an existing default route. Saving these changes keeps clients connected. The restart briefly disconnects them and applies all saved interface settings together.

Switching gateways for the same default in the same table takes effect immediately, as do ordinary site routes. A new managed default waits for restart before the peer can use it. If you disable or remove the last gateway, wg-easy revokes its access immediately. The old route can still direct traffic into the tunnel until you restart, so that traffic may be unreachable in the meantime.

If you use `auto` with a default route and custom Linux routing rules, check the two priorities immediately before the unconditional main table lookup for that address family. For example, if `from all lookup main` has priority `32766`, wg-easy needs `32764` and `32765` free to start the tunnel. Higher-priority rules can send matching traffic outside the VPN. **Admin Panel → Interface** shows the affected rule if there is a conflict.

Inside the wg-easy container, run `ip -4 rule show` or `ip -6 rule show`. In the tunnel's `not ... fwmark ... lookup ...` rule, the value after `lookup` identifies the VPN routing table. For example, if a `PreUp` hook sets the firewall mark to 600 and table 600 already contains routes, wg-easy keeps the mark and chooses a free table. To check the actual path, run `ip route get 203.0.113.1` with the destination you want to test.

### When a change needs attention

- **Restart required** means a saved setting needs a restart or the last restart failed. Check the reason shown before selecting **Restart Interface**. For a failed hook, follow the [hook recovery steps](#if-a-hook-fails).
- **Retrying saved changes** means wg-easy will try the update again automatically. If the message names a conflicting route or an unreachable peer, check the rule or address it identifies.

### Per-Client Firewall

To limit which destinations a client can reach, turn on **Enable Per-Client Firewall** under **Interface → Traffic Filtering** and save. Edit the client's **Firewall Allowed IPs** to allow specific addresses, networks or ports. These rules also cover services on the VPN server itself. [Firewall examples and defaults](./clients.md#firewall-allowed-ips)

/// warning | Experimental feature

Test access from a client after changing its rules. If wg-easy cannot safely apply the rules, it blocks traffic while it retries.

///

The host must support `iptables` and, when IPv6 is enabled, `ip6tables`. Custom images also need the matching `iptables-restore` and `ip6tables-restore` tools for the address families in use.

## Hooks

Server hooks run commands when the VPN starts or stops. The default hooks allow clients to reach networks beyond the server. Hooks configured on a client's page run on that device.

- **PreUp** runs before startup. **PostUp** runs after wg-easy sets up the interface, default routes and any per-client firewall rules. With per-client filtering enabled, wg-easy blocks incoming tunnel traffic until PostUp finishes and wg-easy verifies the peers and their firewall rules. A route to a client's network may still be waiting for a conflict to clear.
- **PreDown** runs before shutdown. **PostDown** runs afterward.

A shutdown hook can change a prerequisite for the new interface. For example, it might take the new listen port. If wg-easy rejects the restart after a successful PreDown, it can keep the previous interface up. Readiness stays false until a successful restart. After PostDown the interface is already gone, so wg-easy can only try to recreate the previous network. Correct the reported problem and select **Restart Interface** again. A completed shutdown hook runs only once for its original interface.

Each hook runs in a fresh Bash shell and preserves line breaks between commands. In the exported `.conf` file, each hook occupies one line and line breaks become spaces. Hook output is omitted from the logs. Redirect output to a file if you need it for troubleshooting.

Both WireGuard and AmneziaWG server hooks use Bash quoting. For example, `echo office#lan` prints `office#lan`. Running the exported configuration with the bundled `awg-quick` truncates a hook at the first `#`, even inside a word or quotes. To start a comment in both, put a space before an unquoted `#`.

| Server hook placeholder        | Value                                                                               |
| ------------------------------ | ----------------------------------------------------------------------------------- |
| `{{interface}}`                | VPN interface name                                                                  |
| `{{table}}`                    | Routing table from **Interface** (`auto`, `off`, or a numeric ID)                   |
| `{{mtu}}`                      | Configured server MTU in bytes, or an empty string for automatic detection          |
| `{{device}}`                   | Uplink device used for forwarding                                                   |
| `{{ipv4Cidr}}`, `{{ipv6Cidr}}` | VPN subnets in CIDR notation. For example, `10.8.0.15/24` expands to `10.8.0.0/24`. |
| `{{port}}`, `{{uiPort}}`       | VPN listen port and web UI port, respectively                                       |

wg-easy saves shutdown hooks when the tunnel starts. If you edit one while the tunnel is running, the next shutdown uses the original command and routing table.

Existing `wg-quick` hooks can still use `%i`, `$INTERFACE`, `$TABLE`, `$MTU`, `$CONFIG_FILE`, `cmd`, `get_fwmark` and Bash extended globs. For new hooks, use the placeholders above. To read the active firewall mark, run `wg show {{interface}} fwmark` or `awg show {{interface}} fwmark` for AmneziaWG.

### If a hook fails

If startup fails after `PreUp` succeeds and before `PostUp` runs, wg-easy removes the incomplete tunnel and pauses automatic retries. Check for changes `PreUp` made outside the tunnel, such as a host firewall rule. Undo those changes, correct the startup error, and select **Restart Interface** to run `PreUp` again.

If `PreDown` exits with an error, wg-easy records the failure, removes the interface and runs any configured `PostDown`. Write `PostDown` so it can also run after a partially completed `PreDown`. When the manager exits, shutdown hooks share an eight-second deadline. If it expires during a hook, inspect and undo any partial changes. A `PostDown` that never started stays pending for the next recovery. Recovery runs the command saved when that tunnel started. Before selecting **Restart Interface**, inspect that command and its effects. Edits under **Hooks** apply to the next tunnel. After recovery, check **Interface** for a remaining hook failure and acknowledge it with another restart once you have checked its effects.

The app waits up to five minutes for each tunnel-manager request, including time spent running hooks. If a request times out, the app ends the manager process and starts recovery from the saved settings. A hook interrupted by the timeout may require manual recovery.

The admin panel stays available when a failed or interrupted hook leaves the VPN down. Check the hook named under **Interface**, undo any partial changes it made, and correct the command under **Hooks**. Then select **Restart Interface**. If the error mentions the configuration volume, check that wg-easy can write to the whole `/etc/wireguard` folder before retrying.

If the hook supervisor stopped before confirming completion, a hook process may still be running. Stop any surviving hook processes and inspect their effects before selecting **Restart Interface**. The restart stays blocked while a process holds the hook's inherited lock. Check for daemons that closed their inherited file descriptors as well. Automatic recovery waits for your acknowledgement.

If recovery reports a different network namespace, return wg-easy to the original namespace so it can finish teardown. If that namespace is gone, or you have removed its remaining interface, routes, firewall rules and hook effects yourself, select **Restart Interface** to start in the current namespace. wg-easy saves the original teardown record under `/etc/wireguard/.wg-easy/retired-wg-easy-*` for inspection. When the generation still has down-hook configuration, the matching `.conf` file preserves it. A generation already held for inspection can have just the retired record.

The retired `.conf` can contain the server private key and peer preshared keys. Protect volume backups containing it with the same access controls and retention policy as the live VPN configuration. The Go manager can run in the current namespace while an archive exists. A rollback to the previous Node manager will report unfinished work. Once you finish cleaning up the old generation, delete its retired record and matching `.conf`, select **Restart Interface**, and stop the container cleanly before rolling back.

If recovery reports that the interface is not the expected VPN tunnel, inspect the link with `ip -d link show dev <interface>`. wg-easy assigns a new interface group ID to each tunnel it starts. An older recovery record can identify a surviving link by its wg-easy alternate name. If an older link has neither marker, first verify its ownership and retire it manually. If another service owns the name, move that service to its intended interface before retrying **Restart Interface**.
