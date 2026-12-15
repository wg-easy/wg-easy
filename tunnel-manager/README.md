# Tunnel manager

The tunnel manager is the part of wg-easy that runs the VPN on Linux. It comes with the container and starts automatically. To configure your VPN, use the [admin panel](../docs/content/guides/admin.md).

When you add a laptop in the dashboard, wg-easy saves its settings in SQLite. The manager adds its public key and VPN addresses to the running WireGuard or AmneziaWG interface so it can connect. The manager also sets up routes and firewall rules and runs your startup and shutdown hooks.

## Working on the manager

To test and build it from the repository root, run

```sh
cd tunnel-manager
go test ./...
go test -tags=simhost ./internal/api
go build -o tunnel-manager ./cmd/manager
```

The tagged API tests exercise reconciliation requests against a simulated host. The network tests create real VPN interfaces in isolated Linux networks. They need `CAP_NET_ADMIN` and `CAP_SYS_ADMIN`. The CI workflow shows how to run them in Docker. [CI commands](../.github/workflows/test.yml)

The TypeScript backend validates proposed settings before committing them and checks saved settings before startup or a live update. The manager checks the running driver, routes, ports, and firewall capabilities on the host.

To trace a dashboard change, start where the app sends the settings, then follow the request into Go. [TypeScript caller](../src/server/features/vpn/tunnelManager.ts) → [Go request handler](internal/api/server.go) → [Controller](internal/network/controller.go) → [Live tunnel update](internal/network/apply.go)

### Lifecycle and recovery

The [TypeScript lifecycle](../src/server/features/vpn/lifecycle.ts) serializes mutations, checks authorization, validates saved data and repairs, evaluates expiry and owns SQLite transactions. It releases SQLite before hooks run. The [Go controller](internal/network/controller.go) owns the running tunnel and decides what can safely happen next. A [generation](internal/network/manager.go) is one instance of an interface from creation through cleanup.

| Operation | What happens to the serving interface |
| --- | --- |
| Save peers, firewall rules or ordinary site routes | Apply compatible changes live. Revocations still apply when another setting is pending. |
| Change managed default families or their table, or request a driver reset that needs a fresh interface | Save the proposal and report that a restart is required. Maintenance does not restart a healthy tunnel to apply it. |
| Restart | Check the proposal, run the old generation's shutdown hooks and request a fresh SQLite snapshot. |
| Recover after interruption | Verify any completed address plan before cleaning up the previous generation. Resume from its recorded hook phase. |

The application begins `tunnel.reconcile` with `boot`, `save`, `revoke`, `restart` or `maintain`. Go selects work from the intent and the last verified state in `first` and `after`. When the worker needs data it returns a request with a single-use token. The application answers that request using a short transaction, then resumes the same intent with the token. Only an explicit `restart` can acknowledge an inspection hold. Readiness and peer statistics use separate read-only calls.

A warm restart and a cold start that renumbers clients use the same [startup plan](internal/network/replacement.go). Go accepts both proposals through `tunnel.reconcile`. It keeps the selected driver, endpoints, routes and single-use ticket with the proposal. After preparation, TypeScript rereads SQLite and answers the snapshot request with a fresh fingerprint. The [activation controller](internal/network/activation.go) checks the fingerprint before spending the ticket, even when the addresses stay the same. A cold start without renumbering or routed reply checks runs the startup steps directly.

If PreDown blocks the proposal and the original generation survives, [reconciliation](internal/network/reconcile.go) requests current grants. TypeScript reads SQLite again and answers with the single-use token from that request. Go rechecks the serving identity and listener, enforces the grants and reports the original rejection together with the latest observation. The link stays unready until a corrected restart, which skips the completed hook.

The ticket expires with the manager session. A separate address plan fingerprints the proposed SQLite changes. After every startup, Go verifies the owned link, gateway prefixes, listener and peer grants. TypeScript checks the saved snapshot again after up hooks. For a renumber, Go records the plan, required gateway prefixes and a digest of the observed configuration in the existing journal. Go then requests publication. TypeScript recomputes the plan, verifies the fingerprint, updates the addresses and checks the resulting rows in one transaction. Each response carries a token valid only for that request and session. It withholds readiness until publication succeeds. A [live update](internal/network/apply.go), [access change](internal/network/filtering.go) or restoration cannot confirm a proposed renumbering.

After a lost reply or failed transaction, [publication recovery](internal/network/publication.go) checks the journal against the live generation before cleanup. Go requests publication again through `tunnel.reconcile`. TypeScript compares the original fingerprint and, for a managed generation, the expected post-commit fingerprint. An exact match for the latter needs no writes. Go consumes the journal proof on acknowledgement and requests a live sync for a reusable generation.

If the saved snapshot or live grants have changed, Go withdraws the discarded managed grants before shutdown hooks. A failed device read leaves recovery pending. An inherited tunnel goes through normal cleanup after the publication decision. Older records without a proof remain recoverable and cannot authorize publication. These checks do not make Linux, hook effects and SQLite one atomic operation.

### Reading a lifecycle outcome

Both successful and failed lifecycle replies identify the operation and report the observed generation. `retained` means the same generation survived, `restored` means the previous network was recreated and `started` identifies a new start. `absent` requires a successful observation. `unknown` includes failed reads and identity mismatches. Neither the name nor a reused interface index establishes continuity.

Readiness, access confirmation, pending live work, restart requirements and inspection holds are separate facts. A completed PreDown can leave a retained link unready. A verified start can still have a site route pending. The [controller](internal/network/controller.go) uses the [latest observation](internal/network/lifecycle.go) to decide what to do on the next intent, including after an access-only update. The [application](../src/server/features/vpn/tunnelState.ts) presents that result. HTTP status, error text and the routing or transport diagnostic only explain the result.

| Go action | Maintenance behavior |
| --- | --- |
| `routes` | Maintain routes on the serving link. Leave staged changes pending. |
| `sync` | Retry live work on the serving network. A later rejected restart cannot clear it. |
| `rebuild` | Recreate the previous network with current grants after a failed live change or a blocked replacement. Its port, pools and transport stay in effect. |
| `recover` | Reconcile incomplete work and start from saved settings if recovery is still needed. Invalid saved settings wait for repair. |
| `hold` | Wait for explicit administrator acknowledgement. A process restart cannot clear the hold. |

For revocations, TypeScript includes earlier keys from incomplete rotations. Go checks the targeted keys against a fresh peer observation on the verified generation or confirms that the relevant tunnel is gone. A down link or failed observation cannot prove removal. An unrelated export or route error can coexist with confirmed removal.

The public server export can include staged fields. The [shutdown snapshot](internal/network/apply.go) retains the cleanup table and configured MTU from when the hooks were armed. After a partial update, Go checks peer changes, transport, endpoints and site routes against the device and host before refreshing that file. If verification fails it can preserve the previous snapshot. A rejected restart can still require a fresh SQLite read. After PreDown, TypeScript supplies current grants to the retained generation. If PostDown blocks only the proposal, Go can recreate the previous network with current grants and newly expanded hook templates. Go requests fresh grants again after restoration hooks. If restoration must wait (`restorePending`), a later maintenance intent can request the data needed to rebuild.

### Recovery and compatibility

The [hook journal](internal/network/hook_transition.go) records a command in flight before launch. The same manager can retry a failed checkpoint while it knows the result, including when a rename was visible before directory sync failed. A command known never to have launched can be retried. An uncertain command requires inspection. Shutdown closes stdin to cancel active work before draining the application queue. Unfinished cleanup remains in the journal for the next manager.

[Recovery](internal/network/hooks.go) verifies namespace, link group, index, protocol and any required private userspace socket identity. Older Go records may identify the link by its ownership alternate name. A missing AmneziaWG flag denotes WireGuard. Preserve legacy hook failure markers and the explicit acknowledgement path. Only after recorded generations are recovered can migration adopt an untracked kernel VPN on the configured name. An untracked userspace tunnel needs operator intervention.

### Adding a prerequisite

1. Find the first [teardown](internal/network/hooks.go) or [startup](internal/network/startup.go) operation that uses the resource. Add a `prerequisite` to that step’s `requires` in [`lifecycleSteps`](internal/network/transition.go). Put the host probe in `check`, the startup observation in `verify` when applicable, and list only earlier hooks that may supply the resource in `handoff`. Work from the remaining commands after expansion. A check cannot reserve a resource, so verify the real effect too.
2. Recheck volatile facts after the relevant hooks and link deletion. For example, export needs a replaceable target before PreUp, while IPv6 assignment can use a default repaired by PreUp. Report whether a blocker affects the proposal alone or also prevents restoration. Keep recovery decisions in Go.
3. Extend the [phase tests](internal/network/transition_test.go) and run the [teardown](internal/network/teardown_fault_linux_test.go), [startup](internal/network/startup_fault_linux_test.go) and [checkpoint](internal/network/hook_transition_test.go) fault cases. Cover failure after a successful probe and recovery by a fresh manager.
4. Run both the real controller and the [seeded model](../src/test/helpers/lifecycleModel.ts) against the [simulated host](../src/test/helpers/simulatedHost.ts). Add raw observations and effects behind the `simhost` build tag. Leave generation classification, restart admission and publication to the production controller. [Replay instructions](../docs/content/contributing/general.md#replaying-tunnel-lifecycle-failures)
5. Use [`restartScenario`](../src/test/e2e/restartScenario.ts) in the [packaged tests](../src/test/e2e/recovery.spec.ts). Include a passing control, an early blocker, changes by each relevant down hook, any supported repair by a later hook, two rejections and a corrected retry. Compare SQLite and downloads with the exact peer grants, port, namespace, index, group, health and hook count.

For a review finding, record the first broken guarantee and turn the smallest reproducing sequence into a regression at that boundary. The [lifecycle model](../src/test/helpers/lifecycleModel.ts) reports the seed and reduced replay. If the behavior is outside the ownership contract, document the limit and keep a passing control for the closest supported case. For example, [link batch tests](internal/network/link_batch_linux_test.go) check that a detected generation change stops further writes. The remaining index-reuse race is documented below.

## Custom deployments

Mount the whole `/etc/wireguard` folder with write access. It holds the server configuration and the records wg-easy uses to recover after a crash. [How to recover after a failed or interrupted hook](../docs/content/guides/admin.md#if-a-hook-fails)

wg-easy assumes exclusive control of the VPN interface selected by `WG_INTERFACE` (default `wg0`). Its lifecycle hooks can configure the interface while they run. Independent programs that reconfigure, delete or replace the interface while wg-easy runs are unsupported, including programs left running by a hook. On startup wg-easy can replace an existing kernel VPN tunnel with that name or a userspace tunnel identified by its generation record. Stop any previous untracked userspace tunnel before starting wg-easy. Use a distinct name for each tunnel sharing a network namespace or userspace socket directory.

wg-easy installs routes with protocol 242 and metric 1 for IPv4 or 1024 for IPv6. Use a different protocol for routes managed by another service. Linux removes routes through the VPN interface when it is deleted. Have the service recreate those routes after each tunnel restart. On IPv6, Linux can still delete a route whose MTU changed after wg-easy's final ownership check if the prefix, table, interface, priority and protocol still match.

In a shared network namespace, wg-easy checks the tunnel generation before each route or address write and stops the batch if it detects a change. Linux takes a numeric interface index for the write. If another network manager deletes the tunnel and explicitly reuses its index between the check and the write, that individual write can reach the replacement.

The manager resolves each peer hostname once per settings snapshot. A lookup has up to 15 seconds, and all lookups together have up to one minute.

For automatic default routes, the container needs `iptables` for IPv4 and `ip6tables` for IPv6. The standard image includes both. The manager tries the kernel driver first. When the kernel operation is unsupported, it falls back to userspace. To enable that fallback, expose `/dev/net/tun` and put `wireguard-go` or `amneziawg-go` on `PATH`. [Driver startup](internal/supervisor/process_linux.go)
