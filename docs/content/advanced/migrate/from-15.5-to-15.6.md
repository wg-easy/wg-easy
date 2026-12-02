---
title: Upgrade from 15.5 to 15.6
---

## Breaking changes

- **Configuration folder.** If you mount only `wg0.conf`, the VPN will fail to start. Mount the whole `/etc/wireguard` folder and give wg-easy write access.
- **Custom interface names.** If your `WG_INTERFACE` ends in `+`, rename it before updating or wg-easy will fail to start. [How to rename the interface](../config/optional-config.md#wireguard-interface)
- **Routing through another VPN device.** If **Routing Table** is `auto` and a peer has `0.0.0.0/0` or `::/0` in **Server Allowed IPs**, check that family's routing rules. wg-easy needs the two priorities immediately before the main table lookup to be free. If either is occupied, startup fails. Higher-priority rules can still send traffic outside the VPN. Update hooks that use the firewall mark as a table ID, since the two values can differ. Custom images need `iptables` for an automatic IPv4 default and `ip6tables` for an automatic IPv6 default, even with per-client filtering disabled. [How to check the selected route and table](../../guides/admin.md#routing-through-a-client)
- **Overlapping peer addresses.** If a peer's **Server Allowed IPs** includes another enabled client's assigned IPv4 `/32` or IPv6 `/128`, wg-quick could send traffic for that address to whichever peer appeared last. wg-easy now sends it to the assigned client. Remove the duplicate host entry from the other peer. [Server Allowed IPs](../../guides/clients.md#server-allowed-ips)
- **Upgrading from a development image.** If the previous tunnel manager left a hook inspection marker, automatic startup pauses. Inspect the hook's effects and use **Restart Interface** in the admin panel to acknowledge it. This also applies when the interface name has changed.
- **Custom server hooks.** Replace private `wg-quick` helpers such as `add_route` with Linux commands. Each hook now runs in its own shell. If you edit a shutdown hook while the VPN is running, the next shutdown still uses the old command. Before upgrading, review AmneziaWG hooks containing `#` inside a word or quotes. Bash can execute the rest of a line that `awg-quick` used to discard. Remove any commands that were meant to stay inactive, or start the comment with a space followed by an unquoted `#`. [Server hook guide](../../guides/admin.md#hooks)
- **Failed shutdown hooks.** If `PreDown` exited with an error, `wg-quick down` left the interface up. wg-easy records the error, removes the interface and runs any configured `PostDown`. Move any check that must prevent a planned shutdown into the script or service that requests it. [Hook failure recovery](../../guides/admin.md#if-a-hook-fails)
- **Port and MTU changes.** After saving a new VPN port, select **Restart Interface** under **Admin Panel → Interface** to use it. Saving a new server MTU takes effect immediately. With automatic MTU and one known IPv4 WireGuard endpoint on a 1500-byte path, wg-easy selects 1440 bytes. Linux `wg-quick` selected 1420. Set an explicit server MTU if your deployment needs to keep its previous value.
- **Keepalive settings.** Version 15.6 accepts whole seconds. If a client or its default uses a fraction such as `1.5`, change it to a whole number when editing that setting.

If you automate updates from an image that uses `awg-quick`, make any custom hook edits in the old image before deploying 15.6. The first startup runs the saved hooks with Bash.

Before rolling back, inspect and correct any reported hook failure, acknowledge it with **Restart Interface**, and stop the container cleanly. The Go manager writes an inspection marker before running a hook so the previous Node tunnel manager can detect an interruption. Older releases that use `wg-quick` or `awg-quick` can start hooks on rollback even while a failure is recorded.

For a standard installation, keep your existing volume and client profiles and follow the [usual update steps](../../examples/tutorials/basic-installation.md#update-wg-easy).
