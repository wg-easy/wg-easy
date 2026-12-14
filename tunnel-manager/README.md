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

### Lifecycle and recovery

The [TypeScript lifecycle](../src/server/features/vpn/lifecycle.ts) owns the SQLite transaction and serializes changes. Go keeps the running link, its settings and its cleanup checkpoints together in a [generation](internal/network/manager.go). A new interface with the same name can be a different generation. The journal stores its namespace, index and link group so recovery can verify ownership.

| Operation | What happens to the serving interface |
| --- | --- |
| Save peers, firewall rules or ordinary site routes | Apply compatible changes live. Revocations still apply when another setting is pending. |
| Change managed default families or their table, or request a driver reset that needs a fresh interface | Save the proposal and report that a restart is required. Maintenance does not restart a healthy tunnel to apply it. |
| Restart | Check the proposal, run the old generation's shutdown hooks and return a single-use startup ticket. |
| Recover after interruption | Verify any completed address plan before cleaning up the previous generation. Resume from its recorded hook phase. |

A warm restart and a cold start that renumbers clients use the same [startup plan](internal/network/replacement.go). During `tunnel.prepare`, Go checks the proposal and keeps the selected driver, endpoints and routes with it. A warm proposal becomes eligible for activation only after teardown finishes. TypeScript rereads SQLite after the down hooks. If the snapshot still matches, `tunnel.start` consumes the single-use ticket. An ordinary cold start without renumbering can run the startup steps directly.

The ticket expires with the manager. A separate address plan identifies the proposed SQLite changes across a lost reply. Go records the plan only after startup succeeds and it verifies the serving link. TypeScript publishes the new addresses in one transaction against the matching snapshot. A [live update](internal/network/apply.go), [access change](internal/network/filtering.go) or restoration cannot confirm a proposed renumbering.

### After a failed restart

Go reports what survived. The [application state](../src/server/features/vpn/tunnelState.ts) determines what maintenance should do next.

| Result | What maintenance can do |
| --- | --- |
| `retained` | Keep the original generation. A completed PreDown can leave it unready until restart. |
| `restored` | Keep the previous settings on a new generation. Leave staged changes for an explicit restart. |
| `syncRequired` | Retry the live update using the serving port and address pools. A later rejection cannot clear outstanding work. |
| `recovery` without a pending sync | Retry startup. Keep the last known settings for revocations and ask Go whether a link is ready. |
| Hook requires inspection | Wait for an administrator to acknowledge the failure with an explicit restart. |

The [hook journal](internal/network/hook_transition.go) records a command in flight before launch and checkpoints the outcome. Recovery can retry a command that never launched. An unknown outcome requires inspection. A check cannot reserve a host resource, and a hook can change it. After deletion, Go attempts restoration for proposal-specific failures when the previous settings are still usable. A shared resource failure can prevent restoration.

### Adding a startup prerequisite

1. Locate its first consumer in [`startSteps`](internal/network/transition.go). Pair the probe with the [operation](internal/network/startup.go) that uses it. Keep the real operation fallible.
2. Identify which hooks can change the prerequisite. Check it before teardown when possible, then recheck it after PreDown and PostDown as appropriate. For example, a changed port must be available at all three boundaries. The old listener can still own an unchanged port until deletion.
3. Extend the [phase tests](internal/network/transition_test.go). The [Linux failure tests](internal/network/startup_fault_linux_test.go) inject errors around each startup step. The [hook tests](internal/network/hook_transition_test.go) exercise both journal writes.
4. Exercise each relevant down hook changing the prerequisite in the [packaged recovery tests](../src/test/e2e/recovery.spec.ts). After rejection, check the SQLite addresses, live peers, generation identity, readiness and hook count. Reject again, correct the prerequisite and verify the retry.

## Custom deployments

Mount the whole `/etc/wireguard` folder with write access. It holds the server configuration and the records wg-easy uses to recover after a crash. [How to recover after a failed or interrupted hook](../docs/content/guides/admin.md#if-a-hook-fails)

wg-easy assumes exclusive control of the VPN interface selected by `WG_INTERFACE` (default `wg0`). Its lifecycle hooks can configure the interface while they run. Independent programs that reconfigure, delete or replace the interface while wg-easy runs are unsupported, including programs left running by a hook. On startup wg-easy can replace an existing kernel VPN tunnel with that name or a userspace tunnel identified by its generation record. Stop any previous untracked userspace tunnel before starting wg-easy. Use a distinct name for each tunnel sharing a network namespace or userspace socket directory.

wg-easy installs routes with protocol 242 and metric 1 for IPv4 or 1024 for IPv6. Use a different protocol for routes managed by another service. Linux removes routes through the VPN interface when it is deleted. Have the service recreate those routes after each tunnel restart. On IPv6, Linux can still delete a route whose MTU changed after wg-easy's final ownership check if the prefix, table, interface, priority and protocol still match.

In a shared network namespace, wg-easy checks the tunnel generation before each route or address write and stops the batch if it detects a change. Linux takes a numeric interface index for the write. If another network manager deletes the tunnel and explicitly reuses its index between the check and the write, that individual write can reach the replacement.

The manager resolves each peer hostname once per settings snapshot. A lookup has up to 15 seconds, and all lookups together have up to one minute.

For automatic default routes, the container needs `iptables` for IPv4 and `ip6tables` for IPv6. The standard image includes both. The manager tries the kernel driver first. When the kernel operation is unsupported, it falls back to userspace. To enable that fallback, expose `/dev/net/tun` and put `wireguard-go` or `amneziawg-go` on `PATH`. [Driver startup](internal/supervisor/process_linux.go)
