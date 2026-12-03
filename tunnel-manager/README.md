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

wg-easy manages the VPN interface selected by `WG_INTERFACE` (default `wg0`). On startup it tears down any existing VPN tunnel with that name before applying the saved configuration. Use a distinct name for each tunnel sharing a network namespace.

wg-easy installs routes with protocol 242. Use a different protocol for routes managed by another service. Linux can still delete a route replaced between wg-easy's final ownership check and deletion. IPv4 treats priority zero as a wildcard during deletion. IPv6 ignores changes to route metrics such as MTU when the prefix, table, interface, priority and protocol match.

For automatic default routes, the container needs `iptables` for IPv4 and `ip6tables` for IPv6. The standard image includes both. To use a userspace driver, expose `/dev/net/tun` and put `wireguard-go` or `amneziawg-go` on `PATH`. [Driver startup](internal/supervisor/process_linux.go)
