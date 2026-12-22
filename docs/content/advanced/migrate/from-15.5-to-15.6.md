---
title: Upgrade from 15.5 to 15.6
---

## Breaking changes

- **Configuration folder.** If you mount only `wg0.conf`, the VPN will fail to start. Mount the whole `/etc/wireguard` folder and give wg-easy write access. Stop the old server before starting its replacement on the same volume. Older versions can still write to the database while the new server is running.
- **Shared network namespaces.** Stop the previous version and run `ip -d link show` in the shared namespace (on the host for `network_mode: host`). wg-easy can remove an existing kernel VPN in the default group on `WG_INTERFACE` (default `wg0`), even without a recovery record. If another service uses the name, [choose a different name](../config/optional-config.md#wireguard-interface) before starting wg-easy.
- **Custom interface names.** If your `WG_INTERFACE` ends in `+`, rename it before updating or wg-easy will fail to start. [How to rename the interface](../config/optional-config.md#wireguard-interface)
- **Userspace drivers.** If the kernel driver is unavailable, expose `/dev/net/tun`. Custom images need `wireguard-go` or the bundled `amneziawg-go` on `PATH`. For AmneziaWG, a compatible modern daemon also works. Replace legacy 1.5 or 2.0 userspace daemons before upgrading. Kernel capabilities are checked separately. This does not require upgrading clients. [AmneziaWG compatibility](../config/amnezia.md)
- **Routing through another VPN device.** If **Routing Table** is `auto` and a peer has `0.0.0.0/0` or `::/0` in **Server Allowed IPs**, check that family's routing rules. wg-easy needs the two priorities immediately before the main table lookup to be free. If either is occupied, startup fails. Higher-priority rules can still send traffic outside the VPN. Update hooks that use the firewall mark as a table ID, since the two values can differ. Custom images need `iptables` for an automatic IPv4 default and `ip6tables` for an automatic IPv6 default, even with per-client filtering disabled. [How to check the selected route and table](../../guides/admin.md#routing-through-a-client)
- **Overlapping peer addresses.** If a peer's **Server Allowed IPs** includes another enabled client's assigned IPv4 `/32` or IPv6 `/128`, wg-quick could send traffic for that address to whichever peer appeared last. wg-easy now sends it to the assigned client. Remove the duplicate host entry from the other peer. [Server Allowed IPs](../../guides/clients.md#server-allowed-ips)
- **Server address in a saved CIDR.** Check the IPv4 and IPv6 values under **Admin Panel → Interface**. For a pool such as `10.8.0.2/24`, 15.5 used `10.8.0.1` as the server address. Version 15.6 uses the explicit `10.8.0.2` and reassigns any client using it on first startup. Give each reassigned client an updated profile, even if you later restore the previous server address. [Keep the previous addresses](#keep-the-previous-server-and-client-addresses)
- **IPv4 backup routes.** wg-easy now installs IPv4 peer routes with metric 1 so Linux can match their priority during cleanup. If a backup route uses the same prefix and table, give it a metric greater than 1 to keep the VPN route preferred.
- **Saved routes and firewall rules.** Before upgrading, enter one numeric IP or CIDR per row in **Server Allowed IPs**, client **Allowed IPs**, and the global defaults. For example, replace `192.0.2.0/255.255.255.0` with `192.0.2.0/24`. Use decimal prefix lengths without leading zeros. Expand aliases and comma-separated lists, remove comments, and replace signed additions or withdrawals with the final routes each peer should own. Each enabled peer always owns its assigned VPN addresses. Move port and protocol restrictions into **Firewall Allowed IPs** and include every destination the client still needs. Remove IPv6 zone IDs such as `%eth0` from routes, firewall rules and the saved IPv6 pool, including on IPv4-only installations. Invalid saved settings can prevent tunnel startup. [Supported firewall rules](../../guides/clients.md#firewall-allowed-ips)
- **Configured peer endpoints.** Use a DNS hostname or dotted-decimal IPv4 address with a numeric UDP port from 1 through 65535, such as `vpn.example.com:51820`. Enclose IPv6 addresses in brackets, as in `[2001:db8::1]:51820`. With userspace AmneziaWG, use a routable endpoint in place of a link-local address with an interface zone such as `[fe80::1%eth0]:51820`. The bundled userspace WireGuard driver displays the configured zone but uses the host route for its first outbound packet. On a host with multiple uplinks, make sure the route to a link-local peer selects the intended interface. Replace aliases containing underscores, named ports and abbreviated or octal IPv4 addresses. Remove spaces and comments. For a roaming peer that initiates the connection, clear a port-zero placeholder. The manager uses the system DNS resolver with bounded timeouts and ignores `WG_ENDPOINT_RESOLUTION_RETRIES`.
- **AmneziaWG signatures and header protection.** Remove inline comments from I1–I5 on the interface, clients and client defaults. Clear unused fields containing placeholders such as `off`. If header protection uses an all-zero key, set a valid nonzero key on the server and devices, or clear the setting on both.
- **Container health checks.** The image sends an HTTP request to `/api/health` on the local TCP or Unix socket and requires status 204. Use a fixed container port (the default is `51821`), even if Docker assigns the published host port dynamically. Supply a custom health check if the listener itself uses a dynamically assigned port or the development server binds to a different address. If Nitro terminates TLS directly, configure an HTTPS check that verifies the server certificate and requires status 204. TLS termination at a reverse proxy can use the bundled check on the container's HTTP listener.
- **Access to services on the VPN gateway.** With per-client filtering enabled, 15.5 filtered forwarded traffic. Version 15.6 also filters traffic from peers to the server itself. Before upgrading, check each affected client's **Firewall Allowed IPs** or inherited **Allowed IPs**. For a gateway at `10.8.0.1`, allow `10.8.0.1:51821/tcp` for peers that need the admin UI on its default port, and `10.8.0.1:53` for peers using its DNS service over TCP and UDP. Use the actual service addresses and ports. If you create a firewall override, include any inherited destinations the client still needs. Test access from those peers after upgrading. [Firewall rules and defaults](../../guides/clients.md#firewall-allowed-ips)
- **Per-client firewall requirements.** If the experimental firewall is enabled, verify that the host and image support `-m conntrack --ctstate ESTABLISHED --ctdir REPLY` for IPv4 and, when enabled, IPv6. Without this match the filtered tunnel cannot start, even with no routed sites. [Firewall requirements and recovery](../../guides/admin.md#per-client-firewall)
- **Per-client filtering in a shared network namespace.** Version 15.5 leaves firewall rules behind when it stops. If the network namespace survives the update, remove the old rules while the tunnel is down. [Shared network namespace cleanup](#shared-network-namespace-cleanup)
- **Temporary firewall rules during renumbering and recovery.** Even with per-client filtering disabled and no default route through a peer, wg-easy blocks traffic in both directions while it commits new client addresses or rechecks peer access on a restored tunnel. Before upgrading, verify that the container can update the `filter` table using `iptables` and `iptables-restore`, plus `ip6tables` and `ip6tables-restore` when IPv6 is enabled. If these rules are required and cannot be installed, wg-easy can reject a restart before stopping the old tunnel or leave the VPN down during startup or recovery.
- **PostUp hooks.** When per-client filtering is enabled, wg-easy blocks incoming tunnel traffic until PostUp finishes and wg-easy verifies the firewall policy. This requires the `raw` table for each enabled IP family. When the temporary rules above protect a tunnel during PostUp, wg-easy blocks both directions and needs both the `raw` and `mangle` tables. Move checks that need a response from a VPN peer out of PostUp and run them after the interface starts.
- **Upgrading from a development image.** [Check which manager needs to finish cleanup](#upgrading-from-a-development-image) before starting 15.6. This includes early builds of the Go manager.
- **Custom server hooks.** Replace private `wg-quick` helpers such as `add_route` with Linux commands. Each hook now runs in its own shell. If you edit a shutdown hook while the VPN is running, the next shutdown still uses the old command. Before upgrading, review AmneziaWG hooks containing `#` inside a word or quotes. Bash can execute the rest of a line that `awg-quick` used to discard. Remove any commands that were meant to stay inactive, or start the comment with a space followed by an unquoted `#`. [Server hook guide](../../guides/admin.md#hooks)
- **Server hook paths.** All four server hooks now read a private file with the usual filename, such as `wg0.conf`. Use `"$CONFIG_FILE"` to read it. If a script uses `dirname "$CONFIG_FILE"` to find other files, give those files explicit paths such as `/etc/wireguard/firewall.sh`. The [public export and hook file](../../guides/admin.md#hooks) can describe different networks.
- **Multiline server hooks.** For both WireGuard and AmneziaWG, 15.5 replaced line breaks with spaces before running a hook. Version 15.6 preserves the line breaks in Bash. If one line ends with a shell comment, a command on the next line that was previously commented out can now run. Before deploying 15.6, review all four server hooks in the old admin panel. Remove or comment out each line you want to keep inactive, and put commands that rely on flattened arguments on a single line.
- **Failed shutdown hooks.** If `PreDown` exited with an error, `wg-quick down` left the interface up. wg-easy records the error, removes the interface and runs any configured `PostDown`. Move any check that must prevent a planned shutdown into the script or service that requests it. [Hook failure recovery](../../guides/admin.md#if-a-hook-fails)
- **Port and MTU changes.** After saving a new VPN port, select **Restart Interface** under **Admin Panel → Interface** to use it. An independent server MTU change applies immediately. With automatic MTU and one known IPv4 WireGuard endpoint on a 1500-byte path, wg-easy selects 1440 bytes. Linux `wg-quick` selected 1420. Set an explicit server MTU if your deployment needs to keep its previous value.
- **AmneziaWG padding.** Changing or clearing `S4` leaves the serving transport and MTU in place until restart. Downloads may already contain the new shared parameters. Distribute updated profiles after a successful restart. With an uncertain firewall mark, [automatic MTU](../../guides/admin.md#automatic-server-mtu) uses the smallest eligible path for padded traffic. If that check fails, verify the path, save an explicit MTU and retry.
- **Keepalive settings.** Version 15.6 accepts whole seconds. If a client or its default uses a fraction such as `1.5`, change it to a whole number when editing that setting.

On the first startup after an AmneziaWG upgrade, Bash runs the saved hooks automatically. For example, `echo office#lan; touch /tmp/ready` previously printed `office` with `awg-quick`. With Bash it prints `office#lan` and also creates `/tmp/ready`. For an unattended update, edit affected hooks in the old image before deploying 15.6.

For a standard installation, keep your existing volume and client profiles and follow the [usual update steps](../../examples/tutorials/basic-installation.md#update-wg-easy). If the upgrade reveals [invalid peer settings](../../guides/admin.md#repair-invalid-peer-settings), repair them in the client editor. Recovery can omit malformed endpoints and site prefixes from the server export while keeping the original values in SQLite. A valid hostname stays in the export even if DNS is unavailable.

## Upgrading from a development image

The development images already supported explicit gateway addresses, private keys held on client devices and filtering traffic to the server. Keep those settings. The 15.5 instructions for changing the gateway and removing a single forwarding rule apply to the release image.

Before deploying 15.6, review all four server hooks in the old admin panel. Record the exact image digest, disable automatic restarts and stop the old instance cleanly. Back up the entire stopped `/etc/wireguard` volume, including `.wg-easy`, and keep the matching image for [rollback](#rolling-back-to-a-development-image). Use one writer at a time. Verify that the previous tunnel stopped and [check the interface name in shared network namespaces](#breaking-changes).

### Shell-based development image

The last `wg-quick` and `awg-quick` revision (`53d7a04d`) saved new client addresses immediately when you changed a CIDR. A stopped server can therefore have newer assignments in SQLite than in its exported configuration. Keep the saved database. If the namespace survives shutdown, follow the [two-jump cleanup instructions](#wg-quick-and-awg-quick-development-image-cleanup).

With userspace AmneziaWG, the shell-based container can exit successfully without running `PreDown` or `PostDown`. Check the expected hook effects, the interface and the remaining rules after stopping that image, including after a rollback. In a shared network namespace, resolve any unfinished cleanup with the owner before starting the replacement.

Check multiline commands and AmneziaWG comments before the first start. Bash preserves line breaks and can execute text that `awg-quick` discarded after a quoted or embedded `#`. Replace private shell helpers. A failing `PreDown` no longer prevents shutdown. Check that `PostDown` can handle partial cleanup. The manager now saves shutdown commands when the tunnel starts. Use [`$CONFIG_FILE` inside hooks](../../guides/admin.md#hooks) because the public export can already contain pending settings.

### Native TypeScript development image

The native manager (`0acec790`) staged a CIDR on save. A restart could write new addresses before startup finished. Check the client addresses in the stopped database. If the first startup stops before verification, wg-easy keeps the incoming assignments. After a successful start, distribute updated profiles to clients whose addresses changed.

A clean stop removes the native generation record and its filtering rules. If wg-easy reports **unfinished Node tunnel teardown**, stop the new instance and let the build that created the record finish cleanup with its original interface name, volume and network namespace. A record for a former name still blocks startup, even when the interface has disappeared. Keep the record until the previous manager clears it. An explicit restart cannot finish this cleanup.

If only a nonempty `.wg-easy/failed-post-up` marker remains, [inspect the interrupted hook](../../guides/admin.md#if-a-hook-fails), undo partial changes and select **Restart Interface** to acknowledge it. An empty file means the native manager cleared the hold. A malformed or oversized marker also requires inspection. Restarting the container does not clear a hold.

### Go development image

Keep the public export and the entire `.wg-easy` directory together. wg-easy resumes supported Go journals without repeating completed shutdown hooks. Older tunnels can still use their original public file during cleanup. If the journal selected a private file, recovery keeps that path even if the file is missing.

Previous Go builds may also have left a `.wg-easy/failed-post-up` marker. wg-easy checks it against the active journal or a matching retired record. If it cannot account for the marker, follow the [hook inspection steps](../../guides/admin.md#if-a-hook-fails). If it reports **unsupported draft tunnel journal**, an early development build left an incompatible record. This includes records that identify the tunnel only by an alternate interface name.

Stop the new instance and keep the journal intact. Run the build that created the record with its original volume, `WG_INTERFACE` and network namespace. Let that build finish cleanup and stop it cleanly before upgrading. Deleting the record can leave hook effects or firewall rules behind and expose an untracked tunnel to removal.

### Rolling back to a development image

Swapping only the image and reusing the upgraded volume is unsupported. Older development builds can start the tunnel and run hooks without recognizing unfinished work in the Go journal.

1. Finish any pending recovery or [hook inspection](../../guides/admin.md#if-a-hook-fails) in 15.6. Record client deletions, disabled and expired clients, permission changes and any keys replaced since the backup.
2. Disable automatic restarts and stop 15.6 cleanly. In each affected network namespace, verify that the interface, managed routes, policy rules and firewall rules are gone. Check for remaining hook effects, including work in [retired generations](../../guides/admin.md#if-a-hook-fails). Resolve any leftovers before starting the older image.
3. Keep a separate copy of the stopped 15.6 volume. Restore the complete **pre-upgrade stopped-volume backup** into an empty volume, including hidden files and their permissions. Use the exact development image that created it.
4. Keep VPN traffic blocked while checking the restored settings. Restoring a backup can reactivate revoked keys. Reapply later revocations, permissions and key rotations, including changed preshared keys. Verify the listener, peer addresses, allowed keys and client profiles before reopening access.

### Verify activation after an upgrade

The shell and TypeScript managers could restart automatically after a gateway change. On a healthy running tunnel, select **Restart Interface** when adding the first or removing the last managed default route in either family, or changing the table of a managed default. This also applies other pending settings. [Switching gateways within the same family and table](../../guides/admin.md#routing-through-a-client) still works live.

After a rejected restart, [check both notices](../../guides/admin.md#when-a-change-needs-attention). wg-easy enforces client permissions immediately on the retained or restored network. **Retrying saved changes** can appear until one live update succeeds, even after several rejections. **Restart required** can remain until you correct the problem and restart the interface.

For API automation, a successful save returns `{ "success": true }`. Read `GET /api/admin/interface` and check `restartRequired`, `pendingFields` and `restartReason`. Check `syncPending` and `syncReason` for pending live work. After `POST /api/admin/interface/restart`, read the status again and check for HTTP 204 from `GET /api/health`. A restored tunnel can be ready on the previous network while the proposed settings still require a restart.

## Rolling back to 15.5

To restore the original 15.5 configuration, back up the entire configuration volume with 15.5 stopped before upgrading. Restoring that backup also restores the client keys and access permissions in effect when it was taken.

If you plan to reuse the 15.6 database with 15.5, make these changes in 15.6 before stopping it.

- Check both saved pools under **Admin Panel → Interface**, including pending CIDR changes. Version 15.5 uses the first address after the network address for the server. With an explicit gateway such as `10.8.0.15/24`, 15.6 can assign `10.8.0.1` to a client. Under **Change CIDR**, enter the network address of each affected IPv4 or IPv6 pool (for example, `10.8.0.0/24` or `fd00::/64`). Keep the subnet and prefix for pools with multiple addresses. For a single-address `/32` or `/128`, choose a larger subnet available for the VPN. Select **Restart Interface** in 15.6 to apply the saved ranges and move any clients using the first host. Update the profile on each device whose address changed and any settings that point to the old gateway.
- If the server uses automatic MTU, set a numeric **MTU** appropriate for your network under **Admin Panel → Interface**. Version 15.5 writes `MTU = null` for an empty setting, which prevents the tunnel from starting.
- For each enabled client without a preshared key, select **Add Preshared Key** in the client editor and update the configuration on its device. Version 15.5 writes `PresharedKey = null` for such a peer, which prevents the whole tunnel from starting. Also add a key to any disabled client you plan to enable later. [Client key actions](../../guides/clients.md#actions)
- For profiles you will generate in 15.5, set a numeric **MTU** in each affected client's **Advanced** settings and under **Admin Panel → Config** for future clients. A blank client MTU produces `MTU = null` in the downloaded profile.
- If a device holds its private key, keep its completed profile and apply any changed settings there, including a new preshared key. For a fresh profile, complete a 15.6 configuration template on the device before rollback. After rollback, 15.5 downloads and QR codes for that client contain `PrivateKey = null`. To use a 15.5 download, open it on the device and replace `null` on the `PrivateKey` line with the matching private key before importing. [How to complete a configuration template](../../guides/clients.md#share-a-configuration)

Before rolling back, inspect and correct any reported hook failure, acknowledge it with **Restart Interface**, and stop the container cleanly. Verify that the interface, managed routes, firewall rules and hook effects have been cleaned up. Version 15.5 uses `wg-quick` or `awg-quick` and can start hooks even while a failure is recorded in the Go journal.

## Keep the previous server and client addresses

For a pool with multiple addresses, 15.5 used the first address after the network address as the server address. If your saved pool already contains the network address or the first host, such as `10.8.0.0/24` or `10.8.0.1/24`, you can keep it. For another host in the same subnet, the 15.5 **Change CIDR** form can renumber clients even when only the host portion changes.

Check manually assigned client addresses before upgrading. Version 15.6 reserves the first and last addresses of each pool. For example, 15.5 allowed a client to use `fd00::ff` in `fd00::/120`. Version 15.6 reassigns that client on first startup even if the pool stays the same. In the 15.5 client editor, move the client to a free address between those endpoints, excluding the server address, and update the device's profile. If you have already upgraded, use the new address shown in the 15.6 client editor.

To keep the 15.5 gateway address, stop 15.5 and back up the entire configuration volume before starting 15.6. Open the volume's `wg-easy.db` with SQLite. Check the saved values, then update only the affected pool to its network address, keeping the prefix length. This example applies to `wg0` with `10.8.0.2/24`. For an affected IPv6 pool, use `ipv6_cidr` and its IPv6 network address.

```sql
SELECT name, ipv4_cidr, ipv6_cidr FROM interfaces_table;
UPDATE interfaces_table SET ipv4_cidr = '10.8.0.0/24'
WHERE name = 'wg0' AND ipv4_cidr = '10.8.0.2/24';
```

Verify the saved CIDRs with the same `SELECT` before starting 15.6. The example keeps `10.8.0.1` on the server and leaves `10.8.0.2` available to its existing client.

## Shared network namespace cleanup

If you used per-client filtering with host networking or another persistent network namespace, stop the old server. Run the following checks as root in that namespace (on the host for `network_mode: host`). Use the same iptables backend (legacy or nft) as the old installation for both inspection and cleanup. Replace `wg0` with the old interface name throughout. Confirm the interface is gone, then inspect the IPv4 filter rules.

```sh
ip link show dev wg0
iptables -S | grep -F WG_CLIENTS_wg0
```

If you see jumps from both `INPUT` and `FORWARD`, check the [development image instructions](#wg-quick-and-awg-quick-development-image-cleanup) below.

Version 15.5 created one jump from `FORWARD` matching `-i wg0 -j WG_CLIENTS_wg0`. The chain contains any enabled clients' ACCEPT rules with `client <id>: <name>` comments, followed by a DROP. It can contain just the DROP if there were no grants. The old rules have no ownership marker. If the chain belongs to this stopped instance and the listed jump is its only reference, remove them together.

```sh
iptables-restore --noflush <<'EOF'
*filter
-D FORWARD -i wg0 -j WG_CLIENTS_wg0
-F WG_CLIENTS_wg0
-X WG_CLIENTS_wg0
COMMIT
EOF
```

If 15.5 stopped before attaching the jump, the chain may have no references. Once you have verified that the unreferenced chain belongs to the stopped instance, omit the `-D FORWARD` line and run the same transaction to flush and delete it.

If IPv6 filtering was enabled, repeat the inspection and cleanup with `ip6tables` and `ip6tables-restore`. Skip families where the old chain is absent. If the ownership is uncertain or another firewall uses the chain, leave it in place and resolve the name conflict with its owner before starting 15.6.

### wg-quick and awg-quick development image cleanup

The shell-based development image can leave an unmarked chain with **two** references in each enabled family. Follow the namespace and backend checks above. Inspect both `iptables -S` and `ip6tables -S` if IPv6 filtering was enabled. Look for an `INPUT` jump and a `FORWARD` jump from the old interface, and client rules ending in `DROP`.

A matching name or rule pattern alone cannot prove ownership. If another service references the chain, a `WG_OWNER_` jump is present or ownership is uncertain, leave the rules intact and resolve the conflict with the owner. Only after confirming that the stopped instance owns the chain and the two jumps below are its only references, remove them together.

```sh
iptables-restore --noflush <<'EOF'
*filter
-D INPUT -i wg0 -j WG_CLIENTS_wg0
-D FORWARD -i wg0 -j WG_CLIENTS_wg0
-F WG_CLIENTS_wg0
-X WG_CLIENTS_wg0
COMMIT
EOF
```

Check ownership independently for IPv6 and use `ip6tables-restore` for that family. Skip any family without the old chain. Inspect each affected table again before starting 15.6 or retrying **Restart Interface**.
