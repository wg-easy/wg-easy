# Tunnel manager

The tunnel manager is the part of wg-easy that runs the VPN on Linux. It comes with the container and starts automatically. To configure your VPN, use the [admin panel](../docs/content/guides/admin.md).

When you add a laptop in the dashboard, wg-easy saves its settings in SQLite. The manager adds its public key and VPN addresses to the running WireGuard or AmneziaWG interface so it can connect. The manager also sets up routes and firewall rules and runs your startup and shutdown hooks.

## Working on the manager

To test and build it from the repository root, run

```sh
cd tunnel-manager
go test ./...
go test -tags=simhost ./...
go build -o tunnel-manager ./cmd/manager
```

The tagged tests exercise reconciliation, teardown and daemon cleanup against a simulated host. Before pushing a lifecycle change, run [the local checks](#reviewing-a-lifecycle-change). The separate [Linux network tests](../scripts/test-network.sh) create real VPN interfaces in isolated networks. They need `CAP_NET_ADMIN` and `CAP_SYS_ADMIN`.

The TypeScript backend validates proposed settings before committing them and checks saved settings before startup or a live update. When enabling filtering, it combines the firewall checks with any applicable AmneziaWG checks in one manager request outside the SQLite write transaction. It verifies the snapshot again before committing. Go checks established-reply conntrack support for IPv4 and enabled IPv6 before enablement and on every filtered start, including restoration and rebuild. Client edits run once under the current permissions in a single transaction. Live rule installation still has to succeed before the manager releases the packet guards.

To trace a dashboard change, start where the app sends the settings, then follow the request into Go. [TypeScript caller](../src/server/features/vpn/lifecycle.ts) → [Reconciliation adapter](../src/server/features/vpn/tunnelReconcile.ts) → [Go request handler](internal/api/server.go) → [Controller](internal/network/controller.go) → [Save planner](internal/network/planner.go) → [Live tunnel update](internal/network/apply.go)

Define shared tunnel fields in [`Settings`](internal/network/config.go). Only startup proposals can carry allocation data. When adding a field, decide what can change during withdrawal, a live save and a rebuild. Update the [settings coverage check](internal/network/planner_test.go) and test the result through reconciliation.

### Lifecycle and recovery

The [TypeScript lifecycle](../src/server/features/vpn/lifecycle.ts) serializes mutations, checks authorization, validates saved data and repairs, evaluates expiry and owns SQLite transactions. It releases SQLite before hooks run. The [Go controller](internal/network/controller.go) owns the running tunnel and decides what can safely happen next. A [generation](internal/network/manager.go) is one instance of an interface from creation through cleanup.

| Operation | What happens to the serving interface |
| --- | --- |
| Save peers, firewall rules or ordinary site routes | Apply compatible changes live. |
| Change the server MTU alone | Apply live, including a return to automatic detection. |
| Disable, delete or expire a peer | Withdraw its keys, recompute retained grants, filtering and site ownership, and preserve the serving transport. An unrelated live failure still needs its own retry. |
| Change the effective AmneziaWG S4 padding or request a driver reset that needs a fresh interface | Keep the serving transport and MTU together. Check new endpoints against that transport until restart. |
| Change the listener, uplink, pools, server hooks, managed default families or their table | Stage the change. Maintenance leaves a healthy tunnel in place. |
| Restart | Check the proposal, run the old generation's shutdown hooks and request a fresh SQLite snapshot. |
| Recover after interruption | Verify any completed address plan before cleaning up the previous generation. Resume from its recorded hook phase. |

The application calls [`reconcileTunnel`](../src/server/features/vpn/tunnelReconcile.ts) once with `boot`, `save`, `revoke`, `restart` or `maintain`. [The decision function](internal/network/decision.go) takes the controller state, intent and latest event and returns the new state and one command. [The executor](internal/network/controller.go) runs the command and reports what happened. When a command needs application data, the worker yields a single-use token. The adapter calls the matching SQLite reader and returns the token with the answer. Only a verified start or journal proof can request a publication transaction. A lost session leaves the operation unconfirmed. Only an explicit `restart` can acknowledge an inspection hold. Readiness and peer statistics use separate read-only calls.

The [decision tests](internal/network/decision_test.go) exercise scheduling without a host. They cover the intent and maintenance action together, the precedence of holds and pending work, and the difference between preparing a plan, verifying a generation and acknowledging publication. When adding an effect, keep the choice of the next command in `decide`. Host code supplies the observations, including failures.

A warm restart and a cold start that filters traffic or renumbers clients use the same [startup plan](internal/network/replacement.go). Go accepts both proposals through `tunnel.reconcile`. Only the pending reconciliation holds the proposed configuration, selected driver, checked endpoints, routes and snapshot fingerprint. After preparation, TypeScript rereads SQLite and answers the snapshot request with a fresh fingerprint. In the [controller](internal/network/controller.go), `Reconcile` and `accepts` check the reply against its session, interface, intent, request token and expected answer type. An unrelated or malformed reply leaves the request open. [`resumeActivation`](internal/network/activation.go) compares the fingerprints and ends the activation if they differ, even when the addresses stay the same. An unfiltered cold start without renumbering runs the startup steps directly.

When a [busy listener, conflicting route or unavailable routing policy](../src/test/unit/gatewayAdmission.spec.ts) blocks replacement before teardown, Go updates only peer credentials, source ownership and filtering on the verified serving link. The server key, endpoints, transport, MTU and routes stay in place. A separate access or export error must preserve the original rejection.

If PreDown blocks the proposal and the original generation survives, Go records the completed hook and the need for packet guards in one write. [Reconciliation](internal/network/reconcile.go) requests current grants. TypeScript reads SQLite again and answers with the single-use token from that request. Go rechecks the serving identity and listener, enforces the grants and reports the original rejection together with the latest observation. The link stays unready until a corrected restart, which skips the completed hook.

Cancellation or session loss discards the prepared plan. The next reconciliation resumes journaled cleanup and prepares from fresh settings. Go marks a proposed generation as unpublished in the hook journal before configuring its peers. After startup, Go verifies the link, gateway prefixes, listener and grants, then records the gateway prefixes and a digest of the observed configuration. TypeScript checks the saved snapshot again after the startup hooks.

Each proposal carries one source `fingerprint`. For a renumber, TypeScript also computes `publishedFingerprint` from the rows it expects to save. Only then does Go use the source fingerprint as the `addressPlan` ID. TypeScript recomputes the plan, verifies the fingerprint, updates the addresses and checks the resulting rows in one transaction. Before committing, it calls `tunnel.verifyPublication` with the pending request token. The lifecycle worker rechecks the live generation without consuming that token. Go checks the generation again when it receives the acknowledgement, including for starts without address changes. Only then can the device report public readiness.

A change in peer eligibility also invalidates the plan. Go checks the earliest grant expiry before startup and uses it to bound device writes during startup and restoration. It checks expiry again before acknowledging the generation. When addresses change, bidirectional packet guards stay in place until SQLite commits, even with client filtering disabled. Restoration also holds those guards until the application supplies fresh grants after the hooks. PostUp can insert rules ahead of filter guards, so the manager also blocks incoming traffic in raw PREROUTING and outgoing traffic in mangle POSTROUTING during that hook.

After a lost reply or failed transaction, [publication recovery](internal/network/publication.go) checks the journal against the live generation before cleanup. Go requests publication again through `tunnel.reconcile`. TypeScript compares the original fingerprint and, for a managed generation, the expected post-commit fingerprint. An exact match for the latter needs no writes.

Go consumes the journal proof on acknowledgement and syncs the directory while keeping the peer withdrawal requirement on disk. If the rename succeeded but the sync failed, the same worker can match the full journal and retry the sync. A new worker must withdraw the peers even if shutdown could not write anything.

[Grant confirmation](internal/network/publication.go) follows the same steps for publication, restoration and a retained link after PreDown. Go stages and syncs the new record, then checks the live grants. Publication checks gateways before reading the peers. After releasing packet guards, Go repeats the live checks under the same grant deadline. For a partial update, it checks the exact set of peers observed when preparing the firewall and routes. A new peer waiting for DNS can stay pending while the others resume. Go checks expiry, the session and the supervised daemon's lifetime before renaming the record. Session cancellation and that rename are serialized. Independent Linux changes can still occur after the final observation.

Only a successful rename clears the recorded cleanup obligations. After power loss the previous record can reappear, in which case recovery conservatively withdraws provisional peers or retries guard cleanup. Neither record can replay the SQLite update. If a failed release leaves just one direction or address family open, Go reinstalls the guards. If that fails, it attempts to suspend the link and schedules a rebuild of the previous serving network.

Pending revocations take precedence over a publication retry. When discarding an unpublished generation, Go saves the latest endpoint hints, withdraws unconfirmed peers and verifies their removal before running shutdown hooks. This applies to inherited links and restorations awaiting fresh grants after PostUp. A failed device read leaves recovery pending. Older records without a proof remain recoverable and cannot authorize publication.

During restoration, Go keeps existing packet guards in place while updating the filter and preparing a peer-free fallback for the shutdown file. The earliest expiry in the fresh snapshot bounds guard release. Only a successful refresh clears the withdrawal requirement. The verified shutdown snapshot then replaces the fallback.

### Reading a lifecycle outcome

The [terminal report](internal/network/report.go) appears once, on the last response to an accepted intent. Its `scope` identifies the work to which a diagnostic belongs. For example, a grant refresh after PreDown still reports the restart failure. Go reports the serving port, uplink and pools from the generation it controls. The application uses [the report state](../src/server/features/vpn/tunnelState.ts) to select its cached settings.

On a failed start, `rejection` identifies the serving generation or the proposed network, routing or transport change. A live update or withdrawal can settle just one of these changes. The report lists the routing and transport changes still awaiting restart in `pending`. A committed change to the listener, uplink or pools retires the previous proposal's diagnostic immediately. An independent failure of the serving generation remains until verified publication.

| State | Application behavior |
| --- | --- |
| `previous` | Keep the prior templates. A rejected proposal can leave the original interface in place or restore the same network on a new interface. |
| `updated` | Refresh the live settings cache. Continue using the serving port and pools even if SQLite has a staged change. |
| `published` | Adopt the acknowledged snapshot, including after a managed publication retry. Report any pending route issue independently. |
| `unpublished` | Withhold readiness. Check the activation proof and the exact database snapshot on recovery. |
| `starting`, `repair`, `held` | No published baseline is available. Follow the controller's next action. |

The intermediate verification response describes the physical device. Public health additionally checks a publication flag on that exact device. An active listener alone cannot make a replacement ready. The [publication tests](../src/test/unit/publication.spec.ts) cover failed writes, lost replies, changed settings and fresh observations.

Both successful and failed lifecycle replies identify the operation and report the observed generation. `retained` means the same generation survived, `restored` means the previous network was recreated and `started` identifies a new start. `absent` requires a successful observation. `unknown` includes failed reads and identity mismatches. Neither the name nor a reused interface index establishes continuity.

Readiness, access confirmation, pending live work, restart requirements and inspection holds are separate facts. A completed PreDown can leave a retained link unready. A verified start can still have a site route pending. The [controller](internal/network/controller.go) uses the [latest observation](internal/network/lifecycle.go) to decide what to do on the next intent, including after an access-only update. The [application](../src/server/features/vpn/tunnelState.ts) presents that result. HTTP status, error text and the routing or transport diagnostic only explain the result.

| Go action | Maintenance behavior |
| --- | --- |
| `routes` | Maintain routes on the serving link. Leave staged changes pending. |
| `sync` | Retry live work on the serving network. A later rejected restart cannot clear it. |
| `rebuild` | Recreate the previous network with current grants after a failed live change or a blocked replacement. Its port, pools and transport stay in effect. |
| `recover` | Reconcile incomplete work and start from saved settings if recovery is still needed. Invalid saved settings wait for repair. |
| `hold` | Wait for explicit administrator acknowledgement. A process restart cannot clear the hold. |

Two SQLite reads can agree while the device still has older settings. After a rejected replacement or a grant refresh on a retained or restored generation, the [controller](internal/network/decision.go) requests one live sync unconditionally. This covers edits that [predate the first read](internal/api/device_retry_simhost_test.go) and changes made during hooks. Repeated rejections share the same pending work.

Maintenance reads fresh settings and runs the normal live update on the serving network. A successful full save or publication covering the same work can satisfy the request sooner. [After success](../src/test/unit/portAdmission.spec.ts), a settled pass only maintains routes. An outstanding restart reason, staged settings and inspection holds remain independent.

For an explicit revocation, [the withdrawal path](internal/network/apply.go) sends only retained peers and their recomputed grants to the device. It updates remaining sites on the serving table and retains the current endpoint policy. An ordinary successful withdrawal needs no extra sync. The [planner](internal/network/planner.go) still checks the applied server key digest and configured endpoints for outstanding device edits. [The simulator test](internal/api/serving_simhost_test.go) checks the resulting peer and firewall rules while an unrelated endpoint edit waits for maintenance.

If a normal read fails, [TypeScript](../src/server/features/vpn/tunnelSettings.ts) can supply fallback grants. It drops malformed endpoints and individual invalid site prefixes before sending one validated snapshot to Go for access and generated files. SQLite keeps the original values for [repair](../docs/content/guides/admin.md#repair-invalid-peer-settings). A valid hostname survives a DNS failure in the export. [Withdrawal](internal/api/withdrawal_simhost_test.go) cannot activate a peer waiting for DNS. Unsafe credentials or an invalid access policy can still prevent all fallback grants.

If a peer expires while a save or grant refresh is in flight, the manager [withdraws expired and explicitly revoked keys](internal/network/filtering.go) and verifies their absence. It leaves the public export unchanged. A filtered link stays guarded until fresh settings arrive because a broader site can inherit the removed peer's source addresses. If the manager cannot verify removal, it attempts to suspend the link and schedules a rebuild.

The [withdrawal transaction](../src/server/features/vpn/lifecycle.ts) saves each client ID and possible public key in SQLite alongside the disable, deletion or expiry. [PeerAccess](../src/server/features/vpn/peerAccess.ts) includes earlier keys from unconfirmed rotations and sends them with expiry deadlines. A re-enable supersedes only that client's current key.

Each withdrawal covers all outstanding keys. [Go](internal/network/reconcile.go) fixes the targets when the request starts, even across a rebuild or another grant read. If another client now requests a disputed key, maintenance can apply that grant after removal is confirmed. Invalid legacy keys still require a removal proof, even when none decode.

After an interruption the application retries the batch before requesting cold settings. Go retains the keys for teardown and [filters the original shutdown file](internal/network/config.go) against the device before hooks can reapply its peers. The private copy keeps the interface settings and only peer blocks whose credentials and addresses still match. The journal keeps that path through a PostDown retry, even if PreDown deleted the file.

Go checks those keys against a fresh peer observation on the verified generation or confirms that the relevant tunnel is gone. A down link or failed observation cannot prove removal. An unrelated export or route error can coexist with confirmed removal.

Only a terminal reply can carry an [access proof](internal/network/access_proof.go). The `removed` fingerprint covers the exact keys targeted for removal. The `peers` fingerprint covers the complete set of observed public keys. Both hash the scope and sorted canonical keys. The application compares the proof with the keys it sent before retiring pending work. Missing or mismatched evidence leaves that work pending. The startup check still uses `accessConfirmed`, and address publication separately verifies the journal, gateway prefixes and device configuration.

If PostDown blocks only the proposal, Go can recreate the previous network with current grants and newly expanded hook templates. Go requests fresh grants again after restoration hooks. If restoration must wait (`restorePending`), maintenance requests fresh grants and rebuilds the previous network. Failed proposals and driver probes retain that restoration checkpoint until a generation starts successfully.

### Hook configuration

Each new generation with hooks gets one [private input](internal/state/config.go) at `.wg-easy/down-configs/<interface>.conf` (directory `0700`, file `0600`). Go writes it atomically before the first hook, even when it matches the public export. All four hooks use `"$CONFIG_FILE"`. The journal releases the file after activation for startup-only hooks or after shutdown and recovery finish.

Startup hooks see the proposed network. The public export can include staged server settings, but client addresses in the export and downloads wait for verified publication. The [shutdown snapshot](internal/network/apply.go) retains the cleanup table and configured MTU from when the hooks were armed. After a partial update, Go checks peer changes, transport, endpoints and site routes against the device and host before refreshing that file.

[Recovery of supported older journals](internal/network/recovery_simhost_test.go) can still use the original public input or a previously saved private copy. Once the journal selects the private path, a missing or unusable file never redirects hooks to the public export.

### Recovery and compatibility

After the boot attempt, [maintenance](../src/server/jobs/maintenance.ts) immediately expires clients and one-time links. The first scheduled tick retries recoverable startup failures after one minute. An administrator can restart sooner. A failed hook that requires inspection still waits for an explicit restart.

The [hook journal](internal/network/hook_transition.go) records a command in flight before launch. The same manager can retry a failed checkpoint while it knows the result, including when a rename was visible before directory sync failed. A command known never to have launched can be retried. An uncertain command requires inspection. Shutdown rejects queued mutations that have yet to start and closes stdin to cancel active manager work before draining in-flight operations. Unfinished cleanup remains in the journal for the next manager.

[Recovery](internal/network/hooks.go) matches saved generations by namespace, nonzero link group, index, protocol and any required private userspace socket. Unsupported draft records, including those relying only on an alternate name, block cleanup until the [originating build finishes teardown](../docs/content/advanced/migrate/from-15.5-to-15.6.md#go-development-image). With no record, only recovery of the configured primary name can remove an unmarked kernel VPN (group 0), after all recorded generations have been handled. An untracked TUN may belong to a different daemon and is left alone.

New generations use the Go journal alone. The [legacy marker reader](internal/state/hooks.go) recognizes `failed-post-up` from older development builds. A missing or empty marker is clear. Recovery checks nonempty markers against the active journal or a matching archive. Unexplained or malformed markers require inspection. After shutdown hooks, recovery can clear only the original, unchanged marker. It reads at most 4096 bytes plus one byte to detect overflow, so a larger marker needs a separate acknowledgement after teardown. A marker never proves device ownership.

The Go manager preserves retired records and private shutdown configurations across namespace changes without recreating a marker. Older managers may start over unfinished work. [Development rollback](../docs/content/advanced/migrate/from-15.5-to-15.6.md#rolling-back-to-a-development-image) requires a clean stop, verified host cleanup and the matching image and stopped-volume backup. Review revocations and key changes made since the backup before restoring access.

### Adding a prerequisite

1. Find the first [teardown](internal/network/hooks.go) or [startup](internal/network/startup.go) operation that uses the resource. Add its `prerequisite` to that step’s `requires` in [`lifecycleSteps`](internal/network/transition.go). See the [listener](internal/network/listener.go) and [gateway](internal/network/gateway.go) for examples. Userspace binds during configuration and the kernel binds when the link comes up. Each driver runs only its own probe and verification.
2. Put the probe in `check` and list the earlier hooks that may supply the resource in `handoff`. Admission, teardown and startup walk the same plan. The checkpoints after the PreDown snapshot and PostDown cleanup inspect only the remaining steps. Recovery without a replacement plan checks the remaining teardown steps.
   - If an expanded command can still help, `deferred` can check the requirements that already apply. For instance, PreUp may free a cold listener but a distinct warm port must already be available.
   - Identify whether the blocker also prevents restoration of the previous network.
   - Use `atUse` for a separate check that needs the live interface. Some operations, such as a bind, must acquire the resource themselves. Use `verify` to observe the effect. Recheck facts that PostUp can change in [startup verification](internal/network/startup.go) before the next consumer. The listener and gateway share the device observation used to reconcile routes.
3. Extend the [phase tests](internal/network/transition_test.go) and run the [teardown](internal/network/teardown_fault_linux_test.go), [startup](internal/network/startup_fault_linux_test.go) and [checkpoint](internal/network/hook_transition_test.go) fault cases. Cover failure after a successful probe and recovery by a fresh manager.
4. Run both the real controller and the [seeded model](../src/test/helpers/lifecycleModel.ts) against the [simulated host](../src/test/helpers/simulatedHost.ts). Add raw observations and effects behind the `simhost` build tag. Leave generation classification, restart admission and publication to the production controller. [Replay instructions](../docs/content/contributing/general.md#replaying-tunnel-lifecycle-failures)
5. Use [`restartScenario`](../src/test/e2e/restartScenario.ts) in the [packaged tests](../src/test/e2e/recovery.spec.ts). Include a passing control, an early blocker, changes by each relevant down hook, any supported repair by a later hook, two rejections and a corrected retry. Compare SQLite and downloads with the exact peer grants, port, namespace, index, group, health and hook count.

### Reviewing a lifecycle change

| Scope | Evidence to check |
| --- | --- |
| Required behavior | A staged save leaves a healthy network in place. A rejected proposal preserves the saved addresses. A completed hook runs once per generation. Only a verified start or reverified journal can publish. Only matching evidence confirms a removal. |
| Best effort | A probe cannot reserve a port or route. Check the actual effect and the reported generation when a later operation fails. Restoration needs fresh grants and a usable previous network. A shared blocker can leave the tunnel down. |
| Outside the ownership contract | A second writer modifies or replaces the VPN interface during a batch. Test a change made by a synchronous lifecycle hook instead. |

Start with the invariant the change could break. Record the saved input, the running driver and the first operation that can consume the resource. Use the same evidence for the initial review and for each fix.

| Change | Evidence needed to close the review |
| --- | --- |
| Prerequisite or hook timing | A passing control, an early blocker, a change by each applicable down hook, two rejected attempts and a corrected retry. Check the SQLite addresses and downloaded profile, namespace, index, group, peer set and hook count after each step. |
| Activation or recovery | Pause before acknowledgement and probe public health. Interrupt before and after the SQLite commit. Check for zero committed address changes before publication, one per renumbered client on success and no replay after a lost reply. |
| Peer access | Disable a rotated key with another live change pending. Check exact removal evidence, retained transport, masked site ownership and the subsequent live retry. |
| Observation or host failure | Fail before the effect, after a partial effect and during verification. Check the reported generation and next action. An inconclusive read cannot prove absence. |

After installing dependencies in `src`, run the portable checks from the repository root.

```sh
node scripts/test-tunnel.mjs
```

This runs `go vet` for the Linux driver and simulator even on macOS, then runs the Go tests with and without the simulated host and the complete application unit suite. Vitest builds the simulated manager once per invocation that needs it. See the [focused run and replay instructions](../docs/content/contributing/general.md#tests).

Run `node scripts/test-tunnel.mjs --full` before pushing. CI uses `--full --go-only` because it runs the application suite separately. The [mutation checks](../scripts/test-tunnel.mjs) first require a passing test, then compile a known regression using a temporary Go overlay. The same test must fail at the intended assertion. When refactoring a matched expression, update the corresponding mutation to keep testing the same behavior.

For grant changes, test rejection before hooks, retention after PreDown, and restoration after PostDown. Change a single setting before or after restoration and include an unchanged control. Check immediate peer removal and the next maintenance result separately. Compare the device, public export and [actual hook input](internal/network/stale_grants_simhost_test.go) before maintenance and after worker loss. The [Linux test](internal/network/controller_linux_test.go) checks the host routes in both address families. For simulated write failures, verify the [completed writes before the fault](internal/network/grant_commit_simhost_test.go) and check the packet guards again after retry.

The [publication tests](internal/network/publication_simhost_test.go) change the link, peers or clock during a directory sync retry. For each new checkpoint, test what a fresh worker sees after abrupt process loss and after shutdown with read-only storage. Inspect both the device and the configuration visible to PreDown. The [restoration tests](internal/api/restore_withdrawal_simhost_test.go) repeat that check with filtering on and off, including a failed hook snapshot write. The [application tests](../src/test/unit/publication.spec.ts) abort a real SQLite update and inspect the public file and packet guards before retry.

For changes to grant confirmation, exercise a [retained link](internal/network/grant_commit_simhost_test.go) as well as a replacement. Advance the test clock during staging and after guard release, change a peer during a host read, and fail the second firewall family. Check the journal and the device together. The [guard recovery test](internal/api/guard_recovery_simhost_test.go) follows the next maintenance request through a rebuild and a fresh revocation.

The [failure sweeps](internal/api/effects_simhost_test.go) record the host writes for a filtered start with a default route and for removal of a live peer. They inject a failure before and after each write. Startup must clean up the failed generation. Removal must leave the retired peer absent or the link down. The tests check the removal proof before retrying and verify that service recovers without the retired peer. Use `simhost.Effect` for new simulated writes so the sweeps discover them. Trace only nonsecret details.

For changes to the Linux driver or host interactions, run `pnpm test:e2e test/e2e/lifecycleModel.spec.ts` in `src`, then `bash scripts/test-network.sh` from the repository root using the image it built. The default run also executes Linux firewall, netlink and policy tests in Docker, including on macOS. The [policy test](internal/policy/rules_linux_test.go) compares the walk through uncertain selectors with every concrete flow in a small routing policy. The [replay guide](../docs/content/contributing/general.md#replaying-tunnel-lifecycle-failures) lists the simulated resources and supported Linux cases.

Keep a minimal failing replay for each broken guarantee. Prove that the fault fired at the intended step, then inspect the host and database immediately after failure, before maintenance can repair them. Repeat the same operation after removing the fault. For example, a busy SQLite writer test should observe `SQLITE_BUSY` before releasing the writer. A failed restart should check that the original route, listener and grants survived and count every address write, even if it repeated the previous value.

For browser tests, use [`app.sqlite`](../src/test/e2e/fixtures.ts) for independent fixture writes so routine maintenance can release its lock. To exercise a startup race, pause a hook until the page shows the initial state, release it and check the final notice without reloading. The [recovery tests](../src/test/e2e/recovery.spec.ts) also check that the refresh preserves unsaved edits.

For changes to grant handling, exercise a pending removal on a healthy generation, under a hold, during restoration and after a worker disconnect. Fail the serving settings read and then the fallback grant read. The same retired keys must reach each write. When recovery proves absence, return the proof before requesting a fresh startup snapshot. The application can then clear the pending keys before the next maintenance pass.

Test [application replacement](../src/test/unit/peerWithdrawal.spec.ts) separately from a worker disconnect. Interrupt the edit after commit and again before recording the reply. Reopen SQLite through a new store, inspect the first request and check that a second restart has no work left. The [packaged recovery test](../src/test/e2e/recovery.spec.ts) pauses the manager before deletion so the old kernel link still has the key when the application dies. It checks both the live peers and the configuration seen by PreDown.

For Linux policy changes, compare [the endpoint and MTU rule walks](internal/policy/rules_linux_test.go) on the same rules. Exercise resolved jumps, fallthrough and changing targets. Then compare [preflight with real startup](internal/network/pool_numeric_linux_test.go) for both address families.

When a change can wait for restart, test both directions of the transition. Check the saved export, the configuration used by hooks and the actual device separately. For a routing table change, verify both address families and the firewall sources against the table still in use.

If a probe succeeds and the resource changes afterwards, check the actual operation and the recovery outcome. A new preflight check is useful only when the failure was observable before the first consumer. Document interference outside the ownership contract and test the nearest supported case.

## Custom deployments

Mount the whole `/etc/wireguard` folder with write access. It holds the server configuration and the records wg-easy uses to recover after a crash. [How to recover after a failed or interrupted hook](../docs/content/guides/admin.md#if-a-hook-fails)

wg-easy assumes exclusive control of `WG_INTERFACE` (default `wg0`). Give each tunnel in a shared namespace a distinct name. Lifecycle hooks can configure the interface while they run. Independent writers, including background jobs started by hooks, are unsupported.

wg-easy installs routes with protocol 242 and metric 1 for IPv4 or 1024 for IPv6. Use a different protocol for routes managed by another service. Linux removes routes through the VPN interface when it is deleted. Have the service recreate those routes after each tunnel restart. On IPv6, Linux can still delete a route whose MTU changed after wg-easy's final ownership check if the prefix, table, interface, priority and protocol still match.

The manager checks the generation across hooks and uses the Linux interface index for link changes, addresses, routes and kernel peer batches. A concurrent program that replaces the tunnel and reuses its index can receive writes intended for the tunnel.

The manager resolves each peer hostname once per settings snapshot. A lookup has up to 15 seconds, and all lookups together have up to one minute.

For automatic default routes, the container needs `iptables` for IPv4 and `ip6tables` for IPv6. The standard image includes both. The manager tries the kernel driver first. When the kernel operation is unsupported, it falls back to userspace. To enable that fallback, expose `/dev/net/tun` and put `wireguard-go` or `amneziawg-go` on `PATH`. [Driver startup](internal/supervisor/process_linux.go)

Use the bundled `amneziawg-go` or a compatible modern replacement. The [userspace probe](internal/vpn/userspace.go) expects a fresh daemon to report `h1=1` before configuration. The replacement must also accept the configured settings. Kernel validation uses the module's netlink capabilities independently.
