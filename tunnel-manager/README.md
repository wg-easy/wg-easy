# Tunnel manager

The tunnel manager is the part of wg-easy that runs the VPN on Linux. It comes with the container and starts automatically. To configure your VPN, use the [admin panel](../docs/content/guides/admin.md).

When you add a laptop in the dashboard, wg-easy saves its settings in SQLite. The manager adds its public key and VPN addresses to the running WireGuard or AmneziaWG interface so it can connect. The manager also sets up routes and firewall rules and runs your startup and shutdown hooks.

## Working on the manager

To test and build it from the repository root, run

```sh
cd tunnel-manager
go test ./...
go build -o tunnel-manager ./cmd/manager
```

The network tests create real VPN interfaces in isolated Linux networks. They need `CAP_NET_ADMIN` and `CAP_SYS_ADMIN`. The CI workflow shows how to run them in Docker. [CI commands](../.github/workflows/test.yml)

The TypeScript backend validates proposed settings before committing them and checks saved settings before startup or a live update. The manager checks the running driver, routes, ports, and firewall capabilities on the host.

To trace a dashboard change, start where the app sends the settings, then follow the request into Go. [TypeScript caller](../src/server/features/vpn/tunnelManager.ts) → [Go request handler](internal/api/server.go) → [Live tunnel update](internal/network/apply.go)

## Custom deployments

Mount the whole `/etc/wireguard` folder with write access. It holds the server configuration and the records wg-easy uses to recover after a crash. [How to recover after a failed or interrupted hook](../docs/content/guides/admin.md#if-a-hook-fails)

wg-easy assumes exclusive control of the VPN interface selected by `WG_INTERFACE` (default `wg0`). Its lifecycle hooks can configure the interface while they run. Independent programs that reconfigure, delete or replace the interface while wg-easy runs are unsupported, including programs left running by a hook. On startup wg-easy can replace an existing kernel VPN tunnel with that name or a userspace tunnel identified by its generation record. Stop any previous untracked userspace tunnel before starting wg-easy. Use a distinct name for each tunnel sharing a network namespace or userspace socket directory.

wg-easy installs routes with protocol 242 and metric 1 for IPv4 or 1024 for IPv6. Use a different protocol for routes managed by another service. Linux removes routes through the VPN interface when it is deleted. Have the service recreate those routes after each tunnel restart. On IPv6, Linux can still delete a route whose MTU changed after wg-easy's final ownership check if the prefix, table, interface, priority and protocol still match.

In a shared network namespace, wg-easy checks the tunnel generation before each route or address write and stops the batch if it detects a change. Linux takes a numeric interface index for the write. If another network manager deletes the tunnel and explicitly reuses its index between the check and the write, that individual write can reach the replacement.

The manager resolves each peer hostname once per settings snapshot. A lookup has up to 15 seconds, and all lookups together have up to one minute.

For automatic default routes, the container needs `iptables` for IPv4 and `ip6tables` for IPv6. The standard image includes both. The manager tries the kernel driver first. When the kernel operation is unsupported, it falls back to userspace. To enable that fallback, expose `/dev/net/tun` and put `wireguard-go` or `amneziawg-go` on `PATH`. [Driver startup](internal/supervisor/process_linux.go)
