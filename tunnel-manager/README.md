# Tunnel manager

The tunnel manager starts automatically in the wg-easy container. It runs the WireGuard or AmneziaWG interface on Linux, installs routes and firewall rules, and runs [startup and shutdown hooks](../docs/content/guides/admin.md#hooks). Configure the VPN in the [admin panel](../docs/content/guides/admin.md).

## Working on the manager

Build with `go build -o tunnel-manager ./cmd/manager` from `tunnel-manager`. See the contributor guide for [prerequisites and checks](../docs/content/contributing/general.md#tests).

The [TypeScript lifecycle](../src/server/features/vpn/lifecycle.ts) serializes mutations, checks permissions, validates settings, evaluates expiry and owns SQLite transactions. It releases SQLite before hooks run. The [Go controller](internal/network/controller.go) owns the running tunnel and decides which changes are safe. A generation is one instance of an interface from creation through cleanup.

### Lifecycle and recovery

| Change                                                                           | Effect on the serving interface                                                                         |
| -------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| Compatible peer, firewall, site route or MTU edits                               | Apply live, including a return to automatic MTU detection.                                              |
| Peer disabled, deleted or expired                                                | Withdraw its keys and recompute retained grants, filtering and site ownership on the serving transport. |
| Effective AmneziaWG S4 padding change or driver reset requiring a new interface  | Keep the serving transport and MTU together until restart. Check new endpoints against that transport.  |
| Listener, uplink, pools, server hooks, managed default families or routing table | Stage until restart. Maintenance leaves a healthy tunnel in place.                                      |

A restart checks the proposal before teardown and requests fresh settings after shutdown hooks. A successful probe cannot reserve a port or route. Go rechecks prerequisites that hooks can change and verifies the result on the device.

- When an early check blocks replacement, Go enforces current access on the verified serving network and defers unrelated edits. An unrelated access or export error must preserve the original rejection.
- If PreDown blocks replacement and the original generation survives, Go refreshes access but the link stays unready. A corrected restart skips the completed hook.
- If PostDown blocks only the replacement, Go can restore the previous network on a new generation. It requests fresh grants after restoration hooks. A shared blocker can leave the tunnel down.

The [lifecycle report](internal/network/report.go) distinguishes a retained generation, a restored network and a new start. A failed read or identity mismatch means `unknown`. Only a successful observation can establish `absent`. Readiness, confirmed access, pending live work, [restart requirements and inspection holds](../docs/content/guides/admin.md#when-a-change-needs-attention) are independent.

Repeated restart rejections on a retained or restored network need just one successful live update. [Maintenance](../src/server/jobs/maintenance.ts) retries live work on the serving network and rebuilds the previous network with fresh grants if restoration must wait. A successful withdrawal alone needs no extra sync and cannot clear unrelated work.

### Address publication

The application can publish client addresses only after a verified start or after [recovery verifies the journal against the live generation](internal/network/publication.go). Go checks the generation, listener, gateway prefixes and grants. [TypeScript](../src/server/features/vpn/tunnelReconcile.ts) checks the saved snapshot and commits the address plan in one transaction. Changed settings or expired grants invalidate the plan. A lost reply leaves the operation unconfirmed. Recovery checks the saved rows before cleanup and skips an already committed update.

Bidirectional packet guards protect renumbering until SQLite commits, even without client filtering. Restoration keeps guards until fresh grants arrive after hooks. Filtered starts also require established-reply conntrack support and successful rule installation. Go rechecks live grants after releasing guards. Public readiness requires acknowledgement on the verified generation.

### Peer access

The application records each [withdrawal](../src/server/features/vpn/peerAccess.ts) in SQLite with the disable, deletion or expiry, including keys from unconfirmed rotations. Re-enabling a peer supersedes only its current key. Pending withdrawals survive process loss and take precedence over publication retries and cold startup.

Go checks outstanding keys on the verified generation or confirms the tunnel is gone. A down link cannot prove removal. To confirm access changes, the application requires a terminal [access proof](internal/network/access_proof.go) matching the exact removal targets or the complete peer set. If removal cannot be verified, Go attempts to suspend the link and schedules a rebuild.

Go enforces expiry during live updates and filters the shutdown configuration so hooks cannot reinstate retired keys. [Fallback grants](../src/server/features/vpn/tunnelSettings.ts) can omit malformed endpoints and invalid site prefixes while preserving the original values in SQLite for [repair](../docs/content/guides/admin.md#repair-invalid-peer-settings). Unsafe credentials or access policies can block all fallback grants.

### Hook configuration

Each generation with hooks gets a [private input](internal/state/config.go) at `.wg-easy/down-configs/<interface>.conf` (directory `0700`, file `0600`). All four hooks use `"$CONFIG_FILE"`. Startup hooks see the proposed network. The shutdown snapshot retains the original cleanup table and configured MTU and includes verified peer updates. Once the journal selects the private path, a missing file cannot redirect hooks to the public export.

The public export can include staged server settings. Client addresses in the export and downloads wait for verified publication.

### Recovery and compatibility

The [hook journal](internal/network/hook_transition.go) records a command in flight before launch. The same manager can retry a checkpoint while it knows the result. Recovery resumes unfinished cleanup without repeating completed hooks. An uncertain command requires [inspection and explicit restart](../docs/content/guides/admin.md#if-a-hook-fails). Maintenance and process restarts cannot clear the hold.

[Recovery](internal/network/hooks.go) matches the namespace, nonzero link group, index, protocol and any required private userspace socket. Only after resolving recorded generations can recovery remove an unmarked kernel VPN on the configured primary name. It leaves untracked TUN devices alone. Unsupported journals require [teardown by the originating build](../docs/content/advanced/migrate/from-development-to-15.6.md#go-development-image).

The manager reads legacy `failed-post-up` markers and creates none. Unexplained or malformed markers require inspection. A marker never proves ownership. Older managers may start over unfinished work. [Development rollback](../docs/content/advanced/migrate/from-development-to-15.6.md#rolling-back-to-a-development-image) requires a clean stop, verified host cleanup and the matching image and stopped-volume backup. Review revocations and key changes made since the backup before restoring access.

## Testing the tunnel manager

Start with the [app dependencies and browser prerequisites](../docs/content/contributing/general.md#tests). From the repository root, choose the check that covers your change.

- `node scripts/test-tunnel.mjs --full` runs the Go and application suites and checks whether the tests catch specific regressions introduced with temporary Go overlays.
- `bash scripts/test-simulator.sh` checks concurrent simulator builds, recovery and cleanup.
- `bash scripts/test-network.sh` runs Linux networking tests against the browser test image or a local build named by `E2E_IMAGE`. The host needs seccomp. Test containers use `CAP_NET_ADMIN` and `CAP_SYS_ADMIN`. To test userspace fallback, disable both kernel drivers on the test host and set `E2E_WG_DRIVER=userspace`.

### Upgrade and rollback tests

Run `pnpm test:upgrade` in `src/` with Git, tar and a checkout containing `53d7a04d` (shell) and `0acec790` (TypeScript). The tests create databases and profiles with those development builds and load them with the current manager. Linux also exercises the volume lease.

To test a packaged TypeScript upgrade, interrupted shutdown and rollback with kernel WireGuard, run from the repository root.

```sh
git archive 0acec790 | docker build -t wg-easy-e2e:native -
cd src
E2E_NATIVE_IMAGE=wg-easy-e2e:native E2E_WG_DRIVER=kernel pnpm test:e2e handoff.spec.ts
```

### Replaying tunnel lifecycle failures

From `src/`, use the seed, phase and resource in the failure report. Copy the actions after `replay=` through the failing action. Omit `WG_LIFECYCLE_REPLAY` to run the whole sequence or `WG_LIFECYCLE_PHASE` to try every applicable phase. If the report says `actual=unknown`, the test could not read the state. Check the test environment first.

The first example runs on the simulator. The second uses the browser test setup on Linux.

```sh
WG_LIFECYCLE_SEED=12 WG_LIFECYCLE_PHASE=preDown WG_LIFECYCLE_RESOURCE=listener WG_LIFECYCLE_REPLAY=save,failSync,restart,maintain,disable,restart,release,restart pnpm test:unit --coverage.enabled=false test/unit/lifecycleModel.spec.ts -t 'lifecycle sequence'

WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_PHASE=postDown WG_LIFECYCLE_RESOURCE=gateway WG_LIFECYCLE_REPLAY=save,restart,restart,release,interrupt pnpm test:e2e lifecycleModel.spec.ts
```

## Custom deployments

Mount the whole `/etc/wireguard` folder with write access. It holds the server configuration and the records wg-easy uses to recover after a crash. [How to recover after a failed or interrupted hook](../docs/content/guides/admin.md#if-a-hook-fails)

wg-easy assumes exclusive control of `WG_INTERFACE` (default `wg0`). Give each tunnel in a shared namespace a distinct name. Lifecycle hooks can configure the interface while they run. Independent writers, including background jobs started by hooks, are unsupported.

wg-easy installs routes with protocol 242 and metric 1 for IPv4 or 1024 for IPv6. Use a different protocol for routes managed by another service. Linux removes routes through the VPN interface when it is deleted. Have the service recreate those routes after each tunnel restart. On IPv6, Linux can still delete a route whose MTU changed after wg-easy's final ownership check if the prefix, table, interface, priority and protocol still match.

The manager checks the generation across hooks and uses the Linux interface index for link changes, addresses, routes and kernel peer batches. A concurrent program that replaces the tunnel and reuses its index can receive writes intended for the tunnel.

The manager resolves each peer hostname once per settings snapshot. A lookup has up to 15 seconds, and all lookups together have up to one minute.

For automatic default routes, the container needs `iptables` for IPv4 and `ip6tables` for IPv6. The standard image includes both. The manager tries the kernel driver first. When the kernel operation is unsupported, it falls back to userspace. To enable that fallback, expose `/dev/net/tun` and put `wireguard-go` or `amneziawg-go` on `PATH`. [Driver startup](internal/supervisor/process_linux.go)

Use the bundled `amneziawg-go` or a compatible modern replacement. The [userspace probe](internal/vpn/userspace.go) expects a fresh daemon to report `h1=1` before configuration. The replacement must also accept the configured settings. Kernel validation uses the module's netlink capabilities independently.
