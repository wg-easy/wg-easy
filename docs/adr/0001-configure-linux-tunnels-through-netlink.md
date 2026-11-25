# Configure Linux tunnels through netlink

The Go tunnel manager will configure links, addresses, routes, and policy rules through route netlink, kernel WireGuard devices and peers through generic netlink, and wg-easy’s nftables rules through netfilter netlink. Using the kernel interfaces directly removes command construction and CLI output parsing from these configuration paths.

Node will start one long-lived Go process in the same container and communicate with it over private standard input and output. TypeScript will own SQLite and supply the desired configuration. Go will own the whole host-side lifecycle, including peer changes, firewall updates, hook execution, and recovery, so one component can coordinate a change that succeeds only in part. The manager will configure kernel AmneziaWG through its generic netlink family and preserve the WireGuard and AmneziaWG userspace backends through their control sockets.

For a live peer or firewall edit, Node sends the complete desired peer list and per-client firewall policy. Go compares them with the live tunnel and applies the differences. This lets Node repeat an update after losing the reply and lets Go coordinate revocation with filtering. Staged interface settings take effect at startup or an explicit interface restart.

If Go can apply only part of a valid, saved edit, SQLite retains the edit and the admin panel shows what is pending. Go applies peer revocations even if an unrelated peer’s endpoint fails to resolve. Recoverable failures retry automatically using the latest saved configuration, so a newer edit supersedes a failed one. Interrupted server hooks follow the [crash recovery decision](0003-tear-down-the-tunnel-after-a-process-crash.md).

The documented operator behavior is the compatibility baseline. A substantial implementation simplification can justify a specific change after its operator impact is considered.
