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

- **Port** is the UDP port on which the server listens. Set the public port that clients connect to under **Config**.
- **Device** is the network interface used by the default forwarding rules, such as `eth0`.
- **MTU** sets the maximum packet size in bytes. Leave it empty for [automatic detection](#automatic-server-mtu). For a manual value, use 1280–9000 with IPv6 enabled or 1024–9000 for IPv4 only.
- **Routing Table** controls where wg-easy installs routes. Choose `auto` for automatic routing, `off` to manage routes yourself, or enter a routing table ID.
- **AmneziaWG Obfuscation Parameters** appear when AmneziaWG is active. [AmneziaWG settings and client compatibility](../advanced/config/amnezia.md)

### Save or restart

**Save** stores your changes. **Restart Interface** briefly disconnects clients and applies all pending settings together. Starting wg-easy also applies saved settings.

| Change                                                                                         | What happens when you save                                                                                                   |
| ---------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| Peers, per-client firewall rules and ordinary site routes                                      | Apply immediately on the running network.                                                                                    |
| Server MTU alone, including a switch to automatic                                              | Apply immediately.                                                                                                           |
| Listen port, uplink device, VPN address ranges or server hooks                                 | Wait for restart. The current tunnel keeps its original shutdown hooks.                                                      |
| First or last managed default route in either address family, or a change to its routing table | Wait for restart. [Switching gateways](#routing-through-a-client) within the same family and table takes effect immediately. |
| Change or clear AmneziaWG `S4` padding, or reset a parameter that requires a fresh interface   | Keep the current AmneziaWG parameters and MTU together until restart. Empty and zero `S4` both mean no padding.              |

You can still manage clients while a restart is pending. Disabling, deleting or expiring a client revokes its access immediately, even if another peer's endpoint fails to resolve. If wg-easy cannot verify removal, [check the warning](#when-a-change-needs-attention).

Downloaded profiles can already contain saved shared AmneziaWG parameters while the server is using the previous values. Wait for a successful restart before distributing updated profiles. Reassigned client addresses appear only after wg-easy verifies the replacement and saves the assignments.

### Automatic server MTU

wg-easy checks routes to known peer endpoints and subtracts the tunnel headers and any `S4` padding. For a roaming peer with no known endpoint, it uses available default routes and allows for either IPv4 or IPv6. If only the underlying route or its MTU changes, select **Restart Interface** to recalculate.

If the current tunnel hides the route to a peer, restart checks account for routes that will disappear and possible replies through source-based IPv4 rules. With `S4` padding and an uncertain firewall mark, wg-easy uses the smallest MTU among eligible paths. A change to a hook alone does not require a manual MTU.

If wg-easy cannot establish a safe automatic value before shutdown, check the routes and padding. Enter an explicit **MTU** that fits the intended path, select **Save**, then retry **Restart Interface**.

If you set the interface MTU explicitly, wg-easy reapplies it after PostUp. With automatic MTU, wg-easy preserves a value changed by PostUp during live saves. When AmneziaWG transport padding is enabled, the override must fit the measured path at startup. A hook that writes the value already on the interface is indistinguishable from one that only changes routes.

### Change the listen port

On a running interface, free the new port before selecting **Restart Interface**. wg-easy checks it before teardown and again after `PreDown` and `PostDown`. A `PreUp` hook runs too late to free a changed port on this restart.

The running interface can keep its current port until shutdown. When reclaiming that same port after `PostDown`, or starting from a stopped tunnel, you can use `PreUp` to release the port before the driver binds it.

The checks reserve no socket. If another listener takes the port after the final check, the driver can still fail to bind. The replacement stays offline and client addresses stay unchanged. Free the port, [check any hook effects](#if-a-hook-fails) and select **Restart Interface** again.

### Change the VPN address range

Use **Change CIDR** to save a new address range. For example, `10.8.0.0/24` gives the server the address `10.8.0.1`. To use a different server address in that range, enter it directly, such as `10.8.0.15/24`. The same rule applies to IPv6. An IPv4 `/32` or IPv6 `/128` pool assigns its only address to the server. Choose a larger pool to add clients.

Select **Restart Interface** to apply the new range, port and device. Clients disconnect during replacement. Until then, downloads use the current addresses, and adding a client requires space in both ranges. Startup hooks see the proposed addresses in a private `$CONFIG_FILE`.

When a restart assigns new addresses to active peers, wg-easy blocks tunnel traffic in both directions until it saves the assignments. This requires iptables even when per-client filtering is off. With a PostUp hook, the raw and mangle tables must also be available. If saving fails, traffic stays blocked until recovery publishes the assignments or removes the replacement interface.

wg-easy saves the new client addresses together after verifying startup and checking that the saved settings still match. If startup fails, the previous addresses stay in the database. If the database update fails or the manager's reply is lost, readiness stays false while wg-easy checks whether it can finish the update on the running tunnel. After a successful change, give a new profile to each client whose address changed. Recovery after a tunnel process crashes can also apply staged settings.

If a new pool includes a peer's public endpoint, keep a more-specific uplink route in place across the restart. When the running tunnel has shutdown hooks, wg-easy excludes main-table routes that Linux reported as added or changed during its startup hooks. It identifies each route by prefix and metric. If a startup command finds an identical route already in place, Linux may leave it untouched. Make sure your shutdown hooks preserve any existing uplink route the replacement needs.

### Routing through a client

Add a network to the client's **Server Allowed IPs** to reach it through that client. With **Routing Table** set to `off`, peer changes take effect live and you manage the host routes yourself. [Server Allowed IPs](./clients.md#server-allowed-ips)

With `auto` or a numeric table, select **Restart Interface** after adding the first or removing the last gateway for IPv4 (`0.0.0.0/0`) or IPv6 (`::/0`). You also need to restart when changing the table for an existing default route. Saving these changes keeps clients connected. The restart briefly disconnects them and applies all saved interface settings together.

Switching gateways for the same default in the same table takes effect immediately, as do ordinary site routes. A new managed default waits for restart before the peer can use it. If you disable or remove the last gateway, wg-easy revokes its access immediately. The old route can still direct traffic into the tunnel until you restart, so that traffic may be unreachable in the meantime.

If you use `auto` with a default route and custom Linux routing rules, check the two priorities immediately before the unconditional main table lookup for that address family. For example, if `from all lookup main` has priority `32766`, wg-easy needs `32764` and `32765` free to start the tunnel. Higher-priority rules can send matching traffic outside the VPN. **Admin Panel → Interface** shows the affected rule if there is a conflict.

Inside the wg-easy container, run `ip -4 rule show` or `ip -6 rule show`. In the tunnel's `not ... fwmark ... lookup ...` rule, the value after `lookup` identifies the VPN routing table. For example, if a `PreUp` hook sets the firewall mark to 600 and table 600 already contains routes, wg-easy keeps the mark and chooses a free table. To check the actual path, run `ip route get 203.0.113.1` with the destination you want to test.

### When a change needs attention

**Restart required** means a saved setting needs a restart or the last restart failed. **Retrying saved changes** means live work remains. Both notices can appear together, even if you made no further edits.

If a busy port, conflicting route or unavailable routing rule blocks a restart before shutdown, wg-easy keeps the original interface when it can verify that the network is safe. It immediately enforces current client permissions, including revocations and firewall rules. Unrelated changes to the server key, endpoints, transport, MTU and routes wait.

After refreshing access on a retained or restored tunnel, wg-easy schedules one live update even if you tried the restart several times. Maintenance reads the latest saved settings and applies compatible changes on the current network. A successful live save can do this sooner. Removing a client normally needs no extra update.

If the live update fails, maintenance retries it. If wg-easy needs to recreate the tunnel, it first tries the previous network with current client permissions. A successful live update leaves the original restart reason and any independent warnings visible.

Correct the reported problem and select **Restart Interface** to apply pending settings such as a new port or subnet. To cancel a pending edit, save the active value again. This clears the notice for that change.

After a rejected restart, check the reason under **Interface** and the response from `GET /api/health`. A ready tunnel returns 204. A 503 means wg-easy cannot report it ready, even if Linux still shows the link as up.

| What happened                                            | What to expect                                                                                                                                               |
| -------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| A check failed before shutdown                           | The original interface can keep serving. Correct the reported problem and retry.                                                                             |
| PreDown finished and the original interface was retained | Forwarding may already have changed. Readiness stays false until a successful restart. Check the hook's effects before retrying.                             |
| PostDown finished and the previous network was restored  | A new interface serves the previous port and addresses. The proposed network still waits for restart.                                                        |
| The previous network could not be restored               | A shared problem such as an unwritable configuration directory can block both networks. Correct it promptly. Automatic recovery can start the saved network. |
| A hook failed or its result is uncertain                 | Automatic startup waits for inspection. Follow the [hook recovery steps](#if-a-hook-fails) before acknowledging it with **Restart Interface**.               |

To distinguish retention from restoration, compare the following values inside the container before and after the attempt. Substitute your interface name for `wg0` and use `awg` for AmneziaWG.

```sh
cat /proc/sys/kernel/random/boot_id
readlink /proc/self/ns/net
cat /sys/class/net/wg0/ifindex /sys/class/net/wg0/netdev_group
wg show wg0 listen-port
wg show wg0 allowed-ips
```

In the same network namespace, an unchanged index and group identify the retained interface. A new group with the old listener and peer addresses indicates a recreated network. The interface name and index alone can be reused. Check client traffic as well, especially after a hook changed forwarding.

When wg-easy restores an interface with active peers, it blocks traffic until it can recheck peer access after the startup hooks. This uses the same firewall tools as an address change. If the check fails, the tunnel stays unready while maintenance retries.

A restored interface needs fresh handshakes. If the previous network is ready and an enabled client still has its assigned address and keys but cannot pass traffic, reconnect that client with its existing profile. After a successful retry, update any profiles whose addresses changed.

If you see **Live access removal is pending**, wg-easy saved the change but could not verify removal of every affected key or confirm that the tunnel is gone. Check the running peers and resolve the reported problem. Maintenance retries the removal. If the application restarts, it reads the pending keys from SQLite and retries before starting a new tunnel. An unrelated routing error can remain after a successful revocation.

### Repair invalid peer settings

If **Interface** reports an invalid endpoint or allowed IP, edit the affected client. Check [Configured peer endpoint](./clients.md#address) and [Server Allowed IPs](./clients.md#server-allowed-ips). Correct or remove invalid entries and save. You can repair one client at a time while the tunnel is down. Check **Interface** again for remaining errors before retrying a restart.

During recovery or access removal, wg-easy can keep a peer's valid addresses and sites while omitting a malformed endpoint or individual invalid site prefixes from newly generated server and hook files. The original values stay in SQLite for repair. Invalid settings can still block startup. A valid hostname stays in the server export during a DNS outage. Maintenance retries the lookup.

### Per-Client Firewall

To limit which destinations a client can reach, turn on **Enable Per-Client Firewall** under **Interface → Traffic Filtering** and save. Edit the client's **Firewall Allowed IPs** to allow specific addresses, networks or ports. These rules also cover services on the VPN server itself. [Firewall examples and defaults](./clients.md#firewall-allowed-ips)

/// warning | Experimental feature

Test access from a client after changing its rules. If wg-easy cannot safely apply the rules, it blocks traffic while it retries.

///

The host and container must support `iptables` and `iptables-restore` for IPv4, plus `ip6tables` and `ip6tables-restore` when IPv6 is enabled. Each enabled family needs the `raw` table, [comment support](../faq.md#warning-extension-comment-revision-0-not-supported-missing-kernel-module) and the conntrack match `-m conntrack --ctstate ESTABLISHED --ctdir REPLY`, even with no clients or routed sites. Only eligible routed sites receive a reply rule.

wg-easy checks these prerequisites before saving a change that enables filtering. If the check fails, the saved and running settings stay unchanged. Restore support for the reported address family and save again.

If an interface or client edit reports **Change saved**, wg-easy committed the edit but could not apply it to the running tunnel. Correct the reported problem. Maintenance retries the saved rules while unsafe traffic stays blocked.

wg-easy also checks each time it starts a filtered tunnel. If a shutdown hook removes support, both the proposed and previous filtered tunnels can fail to start. Restore the reported family's conntrack support and select **Restart Interface**. You can still disable filtering or revoke a client without passing this check. Disabling filtering removes the server-side destination restrictions.

## Hooks

Server hooks run commands when the VPN starts or stops. The default hooks allow clients to reach networks beyond the server. Hooks configured on a client's page run on that device.

Reserve [`WG_INTERFACE`](../advanced/config/optional-config.md#wireguard-interface) exclusively for wg-easy. Finish any tunnel changes before the hook returns. Background jobs or other services that keep modifying the tunnel are unsupported. wg-easy rechecks the network after hooks run and verifies the interface before reporting it ready. You are responsible for undoing changes your hooks make outside the tunnel.

- **PreUp** runs before startup. **PostUp** runs after wg-easy sets up the interface, default routes and any per-client firewall rules. With per-client filtering enabled, wg-easy blocks incoming tunnel traffic until PostUp finishes and wg-easy verifies the peers and their firewall rules. A route to a client's network may still be waiting for a conflict to clear.
- **PreDown** runs before shutdown. **PostDown** runs afterward.

A shutdown hook can change a prerequisite for the new interface, such as the [listen port](#change-the-listen-port). A retry skips shutdown commands already completed for the same interface. A restored tunnel is a new instance and has its own shutdown hooks. See [When a change needs attention](#when-a-change-needs-attention).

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

Each new tunnel with server hooks gets a private configuration file named after the interface, such as `wg0.conf`. Read it using `"$CONFIG_FILE"` in all four hooks. Use explicit paths for other files in `/etc/wireguard`. Never infer the public directory from the parent of `$CONFIG_FILE`.

- `PreUp` and `PostUp` see the proposed network, including any new client addresses.
- `PreDown` and `PostDown` use the commands, routing table and configured MTU saved at startup. With automatic MTU, `$MTU` stays empty. wg-easy refreshes the file with verified peer changes, including those that succeeded during a partial update. Edits to the commands take effect on the next tunnel.

The private file contains keys and has mode `0600`. wg-easy removes it when hooks and recovery no longer need it. Leave it intact. If `PreDown` deletes it, `PostDown` still receives the private path on retry, even when the public export exists.

The public server export can already reflect saved pools, port and device while a restart is pending. Client addresses in that file and in downloads stay at their saved values until wg-easy verifies the replacement and publishes the new assignments together.

Existing `wg-quick` hooks can still use `%i`, `$INTERFACE`, `$TABLE`, `$MTU`, `$CONFIG_FILE`, `cmd`, `get_fwmark` and Bash extended globs. For new hooks, use the placeholders above. To read the active firewall mark, run `wg show {{interface}} fwmark` or `awg show {{interface}} fwmark` for AmneziaWG.

### If a hook fails

If startup fails after `PreUp` succeeds and before `PostUp` runs, wg-easy removes the incomplete tunnel and pauses automatic retries. Check for changes `PreUp` made outside the tunnel, such as a host firewall rule. Undo those changes, correct the startup error, and select **Restart Interface** to run `PreUp` again.

If `PreDown` exits with an error, wg-easy records the failure, removes the interface and runs any configured `PostDown`. Write `PostDown` so it can also run after a partially completed `PreDown`. When the manager exits, shutdown hooks share an eight-second deadline. If it expires during a hook, inspect and undo any partial changes. A `PostDown` that never started stays pending for the next recovery. Recovery runs the command saved when that tunnel started. Before selecting **Restart Interface**, inspect that command and its effects. Edits under **Hooks** apply to the next tunnel. After recovery, check **Interface** for a remaining hook failure and acknowledge it with another restart once you have checked its effects.

The app waits up to five minutes for each tunnel-manager request, including time spent running hooks. If a request times out, the app ends the manager process and starts recovery from the saved settings. A hook interrupted by the timeout may require manual recovery.

The admin panel stays available when a failed or interrupted hook leaves the VPN down. An inspection hold survives container restarts and upgrades from older hook failure records. Check the hook named under **Interface**, undo any partial changes it made, and correct the command under **Hooks**. Then select **Restart Interface**. If the error mentions the configuration volume, check that wg-easy can write to the whole `/etc/wireguard` folder before retrying.

The Go manager records hook progress and failures in `/etc/wireguard/.wg-easy/go-hooks-<interface>`. Leave this journal intact. Only **Restart Interface** can acknowledge an inspection hold. A completed shutdown command or one with an unknown outcome will not run again for that generation.

An older development image may have left `.wg-easy/failed-post-up`. A missing or empty file is clear. If wg-easy cannot match a nonempty marker to a Go journal or archive, inspect the hook effects before acknowledging it. If a shutdown hook changed the marker, or the file exceeds 4096 bytes and wg-easy cannot verify it after teardown, inspect again before selecting **Restart Interface** a second time.

If the hook supervisor stopped before confirming completion, a hook process may still be running. Stop any surviving hook processes and inspect their effects before selecting **Restart Interface**. The restart stays blocked while a process holds the hook's inherited lock. Check for daemons that closed their inherited file descriptors as well. Automatic recovery waits for your acknowledgement.

If recovery reports a different network namespace, return wg-easy to the original namespace so it can finish teardown. If that namespace is gone, or you have removed its remaining interface, routes, firewall rules and hook effects yourself, select **Restart Interface** to start in the current namespace. wg-easy saves the original teardown record under `/etc/wireguard/.wg-easy/retired-wg-easy-*` for inspection. When the generation still has down-hook configuration, the matching `.conf` file preserves it. A generation already held for inspection can have just the retired record.

The retired `.conf` can contain the server private key and peer preshared keys. Protect volume backups containing it with the same access controls and retention policy as the live VPN configuration. The Go manager can run in the current namespace while an archive exists. Keep the retired record and matching `.conf` until you have verified cleanup in the old namespace. After you remove the archive, an older marker may need inspection.

For [rollback to a development image](../advanced/migrate/from-development-to-15.6.md#rolling-back-to-a-development-image), stop wg-easy cleanly and verify that the interface, routes, firewall rules and hook effects are gone. Restore the matching image and complete backup taken with the old instance stopped. Keep access blocked until you have checked and reapplied later revocations and key changes.

If recovery reports that the interface is not the expected VPN tunnel, inspect it with `ip -d link show dev <interface>`. A saved recovery record must match the interface. An untracked userspace daemon, another device type or a different interface group can also block startup. Have the other service release the name or [choose a different one](../advanced/config/optional-config.md#wireguard-interface). Reserve the name even when the previous instance has stopped. wg-easy can recreate a kernel VPN in the default group without a recovery record.
