---
title: Upgrade from a development image to 15.6
---

Use this guide if you ran a development build between [15.5](./from-15.5-to-15.6.md) and 15.6. The shell and TypeScript builds tested below already supported explicit gateway addresses, device-held keys and filtering traffic to the server. Keep those settings. Follow the notes for the build that last wrote to your volume.

## Before you switch images

1. Record the exact image digest and keep the image for [rollback](#rolling-back-to-a-development-image). A moving tag such as `:edge` can point to a different build later.
2. Pause automatic updates and restarts. Review [server hooks](./from-15.5-to-15.6.md#server-hooks), [firewall requirements](./from-15.5-to-15.6.md#firewall), [routes and endpoints](./from-15.5-to-15.6.md#routes-and-peer-endpoints), [driver requirements](./from-15.5-to-15.6.md#drivers-and-mtu) and any [API scripts](./from-15.5-to-15.6.md#api-and-health-checks).
3. Stop the old instance cleanly. Back up the entire stopped `/etc/wireguard` volume, including hidden files, `.wg-easy` and permissions. Protect the backup like the live keys. Never run two instances on the same volume.
4. In a shared network namespace, run `ip -d link show` and confirm that the old tunnel is gone and the [interface name](../config/optional-config.md#wireguard-interface) is free. wg-easy can remove a kernel VPN in group 0 with that name.
5. Check the notes for the [shell](#shell-based-development-image), [TypeScript](#native-typescript-development-image) or [Go](#go-development-image) manager. Start 15.6 with the same writable volume, then [verify the upgrade](./from-15.5-to-15.6.md#verify-the-upgrade).

If your old manager restarted automatically after a gateway change, update your workflow. In 15.6, [some routing changes require an explicit restart](../../guides/admin.md#routing-through-a-client).

## Shell-based development image

The last shell build (`53d7a04d`) saved new client addresses immediately after a CIDR change. Keep the database even if the exported configuration still shows older addresses.

Review multiline hooks and AmneziaWG comments before startup. With userspace AmneziaWG, the old container can exit successfully without running `PreDown` or `PostDown`. Verify hook effects, the interface and remaining rules after stopping that image, including after a rollback.

### wg-quick and awg-quick development image cleanup

If the network namespace survives shutdown, inspect the old filter rules there as root. Use the same iptables backend as the old image. Substitute the old interface name for `wg0` throughout.

```sh
iptables -S | grep -F WG_CLIENTS_wg0
```

The shell build could leave two jumps, from `INPUT` and `FORWARD`, into a chain ending in DROP. **A matching name or pattern cannot prove ownership.** Leave the rules intact if another service references the chain, a `WG_OWNER_` reference exists or ownership is uncertain.

Only after confirming the old interface is gone, the stopped instance owns the chain and the two jumps below are its only references, remove them together.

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

If IPv6 filtering was enabled, check ownership separately with `ip6tables` and use `ip6tables-restore` for that family. Skip any family without the old chain. Inspect the rules again before starting 15.6 or retrying **Restart Interface**.

## Native TypeScript development image

The TypeScript manager (`0acec790`) saved pending CIDRs and could write new client addresses during a restart that later failed. Check assignments in the stopped database. After a successful 15.6 start, update profiles for any clients whose addresses changed.

A clean stop removes the manager's record and filters. **Unfinished Node tunnel teardown** means a record remains, possibly for an old interface name. Even if the interface is gone, follow [Finish cleanup with the previous build](#finish-cleanup-with-the-previous-build). **Restart Interface** cannot complete a Node teardown.

## Go development image

Keep the public export and the entire `.wg-easy` directory together. Supported journals resume without repeating completed shutdown hooks. Older tunnels may use their public file for cleanup. If the journal selected a private file, recovery keeps that path even if the file is missing.

**Unsupported draft tunnel journal** means the record uses an incompatible format, such as ownership based only on an alternate interface name. Follow the cleanup steps below.

## Finish cleanup with the previous build

For an unfinished Node teardown or unsupported Go journal, stop 15.6. Leave the record intact. Run the exact build that created it with the original volume, `WG_INTERFACE` and network namespace. Let it finish cleanup and stop it cleanly before retrying 15.6. Deleting the record can leave hook effects, firewall rules or an untracked tunnel behind.

Both TypeScript and older Go builds could leave a `.wg-easy/failed-post-up` marker. An empty marker is clear. If wg-easy reports an unexplained, malformed or oversized marker, [inspect the interrupted hook](../../guides/admin.md#if-a-hook-fails), undo partial changes and select **Restart Interface**. Restarting the container cannot acknowledge a hook failure.

## Rolling back to a development image

**Restore the matching pre-upgrade backup.** Reusing the upgraded volume with an older development image is unsupported. It could start the VPN and run hooks while cleanup is still pending.

1. Finish any recovery or [hook inspection](../../guides/admin.md#if-a-hook-fails) in 15.6. Record client deletions, disabled and expired clients, permission changes and key rotations since the backup.
2. Disable automatic restarts and stop 15.6 cleanly. In each affected namespace, verify that the interface, managed routes, policy rules and firewall rules are gone. Resolve any remaining hook effects, including those from retired tunnels.
3. Save a separate copy of the stopped 15.6 volume. Restore the full pre-upgrade backup into an empty volume, including hidden files and permissions. Use the exact development image that created it.
4. Keep VPN traffic blocked while checking the restored settings. Reapply later revocations, permissions and key changes, including preshared keys. Verify the listener, peer addresses, allowed keys and client profiles before reopening access.
