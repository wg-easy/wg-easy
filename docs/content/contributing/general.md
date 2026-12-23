---
title: General Information
---

## Coding Style

Follow the surrounding code style and use the included VS Code settings.
Run `pnpm lint` from `src` before submitting changes.

## Tests

Use the Node.js version in `.node-version` and the Go version in `tunnel-manager/go.mod`. Lifecycle tests build a local Go worker and run Bash hooks in temporary directories.

From the repository root, install dependencies and run the unit tests:

```sh
cd src
pnpm install
pnpm test:unit
```

Browser tests cover setup, login, client management, VPN connectivity, and restarts.
Use Docker Compose v2.20.2 or newer on a Linux Docker host with WireGuard, `/dev/net/tun` and IPv4 and IPv6 filtering.
Still in `src`, run:

```sh
pnpm exec playwright install chromium
pnpm test:e2e
```

The tests build the app and clean up their containers and data afterward.
To inspect a failure, run `pnpm exec playwright show-report` from `src`.
After a test-only edit, reuse the image with `E2E_SKIP_BUILD=1 pnpm test:e2e`. Rebuild after changing application or tunnel manager code.

Add tests for meaningful behavior and regressions. CI runs both suites on pull requests.

### Choosing tunnel checks

Run these checks from the repository root after installing dependencies.

- For local changes, `node scripts/test-tunnel.mjs` vets both Linux builds, runs Go tests with and without the simulated host and runs the application unit suite.
- Before pushing, use `node scripts/test-tunnel.mjs --full` to include mutation checks. Each selected test must pass on the original code and fail at the intended assertion when a temporary Go overlay introduces a known regression.
- For simulator build sharing, recovery and cleanup across concurrent runs, use `bash scripts/test-simulator.sh`.
- For Linux networking, run `bash scripts/test-network.sh` after the browser tests build the image, or set `E2E_IMAGE` to another local build. The Docker host needs WireGuard, `/dev/net/tun` and seccomp. Containers use `CAP_NET_ADMIN` and `CAP_SYS_ADMIN` for isolated VPN interfaces. To test userspace fallback, set `E2E_WG_DRIVER=userspace` on a host with both kernel drivers disabled.

To focus on one simulator case, pass its file and test name to Vitest. For seeded failures, use the [replay commands](#replaying-tunnel-lifecycle-failures).

```sh
(cd src && pnpm test:unit --coverage.enabled=false test/unit/portAdmission.spec.ts -t 'rejects a busy port twice')
```

When adding a recovery test, interrupt the recovery itself. Try a failure before link creation, when only the journal exists, and another after creation, when the link may survive. Change a peer while recovery is pending, clear the fault and run maintenance. Compare the reported status with the actual listener and peers.

For upgrade regressions, check the old release's write path before choosing test data. For example, v15 accepted invalid IP prefixes inside a list but still required the list to be an array. Test repairs one client at a time and verify that each save preserves the other clients' settings.

### Testing a packaged upgrade and rollback

Run `pnpm test:upgrade` from `src` to check historical databases and profiles against the simulator. The runner needs Git, tar and both commits (`53d7a04d` and `0acec790`) locally. Linux also exercises the production volume lease.

For a packaged upgrade and rollback, start at the repository root with the browser prerequisites, kernel WireGuard and commit `0acec790` available locally.

```sh
git archive 0acec790 | docker build -t wg-easy-e2e:native -
cd src
E2E_NATIVE_IMAGE=wg-easy-e2e:native E2E_WG_DRIVER=kernel pnpm test:e2e handoff.spec.ts lifecycleReference.spec.ts lifecycleModel.spec.ts linuxTunnel.spec.ts
```

The native tests require `E2E_NATIVE_IMAGE` and kernel WireGuard. They exercise [development rollback](../advanced/migrate/from-15.5-to-15.6.md#rolling-back-to-a-development-image) and interrupted shutdown in a shared network namespace. A separate test checks [cleanup of shell-based development images](../advanced/migrate/from-15.5-to-15.6.md#wg-quick-and-awg-quick-development-image-cleanup).

### Replaying tunnel lifecycle failures

Each sequence stops at the first failure. The report identifies the failed guarantee and gives safe expected and observed values or counts. An assertion failure shows `actual=failed`. If a read fails (`actual=unknown`), check the test environment. Only a successful observation can confirm an `absent` interface.

Run the matching command from `src` with the reported seed, conflict phase and resource. Copy the comma-separated actions after `replay=` into `WG_LIFECYCLE_REPLAY`, including the failing action. Omit `WG_LIFECYCLE_REPLAY` to regenerate the full sequence from the seed after a fix. Omit `WG_LIFECYCLE_PHASE` to run all applicable phases.

**Simulated host.** Use the unit suite for longer histories and simulated faults. This prefix reproduces two [rejected restarts](../guides/admin.md#when-a-change-needs-attention) and a corrected retry after a listener conflict in PreDown.

```sh
WG_LIFECYCLE_SEED=12 WG_LIFECYCLE_PHASE=preDown WG_LIFECYCLE_RESOURCE=listener WG_LIFECYCLE_REPLAY=save,failSync,restart,maintain,disable,restart,release,restart pnpm test:unit --coverage.enabled=false test/unit/lifecycleModel.spec.ts -t 'lifecycle sequence'
```

**Packaged Linux.** Use the browser test setup for listener and gateway conflicts. This prefix triggers a gateway conflict in PostDown, releases the route and retries in a fresh process.

```sh
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_PHASE=postDown WG_LIFECYCLE_RESOURCE=gateway WG_LIFECYCLE_REPLAY=save,restart,restart,release,interrupt pnpm test:e2e lifecycleModel.spec.ts
```

## Documentation

To edit a page online, select `edge` in the version dropdown and click the edit button.

To preview local changes, start Docker and run this from the repository root:

```sh
pnpm docs:preview
```

Open <http://localhost:8080>. The preview reloads when you save changes.
