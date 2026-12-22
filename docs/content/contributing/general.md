---
title: General Information
---

## Coding Style

Follow the surrounding code style and use the included VS Code settings.
Run `pnpm lint` from `src` before submitting changes.

## Tests

Use the Node.js version specified in `.node-version` and the Go toolchain specified in `tunnel-manager/go.mod`. The lifecycle tests build a local Go worker and run Bash hooks in temporary directories. From the repository root, install dependencies and run the application unit tests.

```sh
cd src
pnpm install
pnpm test:unit
```

Run `pnpm test:upgrade` from `src` with both historical Git commits (`53d7a04d` and `0acec790`) available locally. The runner uses Git and tar to extract each server into a private temporary directory. It uses the installed dependencies to generate SQLite databases, temporary keys and profile digests, then runs the current application and Go simulator against fresh copies. On Linux the tests exercise the production volume lease. The network namespace remnants are simulated.

Browser tests cover setup, login, client management, VPN connectivity, and restarts.
They require Docker Compose v2.20.2 or newer and WireGuard support in Docker's Linux kernel.
Still in `src`, run:

```sh
pnpm exec playwright install chromium
pnpm test:e2e
```

The tests build the app and clean up their containers and data afterward. To rerun tests against the same image after a test-only edit, use `E2E_SKIP_BUILD=1 pnpm test:e2e`. Rebuild after changing application or tunnel manager code. CI runs four Playwright shards with one worker each so Docker network changes in another test cannot interrupt a browser session.
To inspect a failure, run `pnpm exec playwright show-report` from `src`.

Before pushing a tunnel change, run the portable checks from the repository root. The command vets both Linux builds, runs Go and application tests, and simulates failures during startup and live access removal. It also compiles temporary versions of the Go code with known regressions and verifies that the tests catch each one. Your working tree stays unchanged.

```sh
node scripts/test-tunnel.mjs
```

For the Linux network tests, run `bash scripts/test-network.sh` from the repository root after `pnpm test:e2e` builds the image. Set `E2E_IMAGE` to use another local build. The script compiles the current network tests for the image architecture. It requires a Linux Docker host with WireGuard, `/dev/net/tun` and seccomp support. The containers use `CAP_NET_ADMIN` and `CAP_SYS_ADMIN` to create isolated VPN interfaces. Only the group that needs private mounts runs with mount access. CI repeats selected cases on a host with both kernel drivers disabled.

### Testing a packaged upgrade and rollback

Run these checks from the repository root with Docker Compose v2, kernel WireGuard, `/dev/net/tun`, IPv4 and IPv6 filtering, and the historical commit available locally. The first command builds the native TypeScript image. The test runner builds the current image and creates disposable volumes and networks.

```sh
git archive 0acec790 | docker build -t wg-easy-e2e:native -
cd src
E2E_NATIVE_IMAGE=wg-easy-e2e:native E2E_WG_DRIVER=kernel pnpm test:e2e handoff.spec.ts lifecycleReference.spec.ts lifecycleModel.spec.ts linuxTunnel.spec.ts
```

The two native tests run only with `E2E_NATIVE_IMAGE` set and a kernel WireGuard interface. They keep the same network namespace across a clean upgrade and rollback, an interrupted native teardown and a failed native shutdown hook. Check that Go can inspect older markers without writing new ones. The [development rollback](../advanced/migrate/from-15.5-to-15.6.md#rolling-back-to-a-development-image) test backs up the stopped native volume, verifies interface and filter cleanup after a clean Go stop, then restores that backup with the matching native image. In a real deployment, reapply any subsequent revocations and key rotations before allowing traffic. A separate test installs the unmarked rules left by the shell-based development image in both IP families and checks the [documented cleanup](../advanced/migrate/from-15.5-to-15.6.md#wg-quick-and-awg-quick-development-image-cleanup).

The gateway traffic tests exercise WireGuard with a PreDown conflict and AmneziaWG with a PostDown conflict. They compare the serving interface, SQLite assignments, downloads, standalone CLI QR output and health after both rejections and a corrected retry. After cutover, a third client sends traffic through the gateway peer to verify the default route. A restored server needs fresh peer handshakes. The test clients connect directly to the new listener because the test network has no public port forwarder.

`E2E_WG_DRIVER` checks the driver Linux selected. To exercise userspace WireGuard, use a separate runner without kernel WireGuard. AmneziaWG uses its kernel driver when available and the bundled userspace daemon otherwise.

### Replaying tunnel lifecycle failures

Both the simulated host and packaged Linux tests run restart sequences through the application queue and the Go controller. The two adapters share the `listener` and `gateway` cases. Each down hook can occupy the proposed UDP port or install a competing IPv4 default in table 600. A separate `early` case occupies the port before PreDown. The model requires two rejections before releasing the resource. Seed 12 retries in the same process and seed 13 retries after a process exit.

After each action the model checks both client addresses through a separate SQLite connection, the number of committed IPv4 assignments, the downloaded profile, the serving interface identity, gateway prefixes, peer grants, port, health and hook count. If PreDown blocks the replacement, the original interface must survive. If PostDown blocks only the replacement, the previous network must return on a new generation. A missing resource shared by both networks can leave the tunnel down. The model checks for an absent link in that case. The second rejection must preserve the state left by the first.

The simulator runs all eight resources with both seeds at `early`, `preDown` and `postDown`. Each history mixes the restart with a second proposal, key rotation, expiry and maintenance. After every action it compares the key and enabled flag in SQLite with the expected grants, even while the device has no peer.

The gateway histories restage the pool and port between rejections, keeping the competing route in table 600. After correction, expiry withdraws the peer while the managed default waits for a restart. Seed 12 uses kernel WireGuard. Seed 13 uses userspace WireGuard for the early conflict, userspace AmneziaWG for PreDown and kernel AmneziaWG for PostDown. The early case has no down hook that could release the route.

For the first four resources below, seed 13 also disables the peer through a separate SQLite connection inside the hook. After repair, the model exercises a failed endpoint write or a lost site update acknowledgement while another subnet is pending.

| Resource   | Fault and independent observation                                                                                                                                                              |
| ---------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `driver`   | Kernel support disappears and the fallback cannot open TUN. Restore kernel support for the retry.                                                                                              |
| `export`   | A directory occupies the public configuration path. Restore the original file and check that publication happens once.                                                                         |
| `socket`   | A foreign file blocks the other driver’s staging directory. Its inode and contents must survive rejection.                                                                                     |
| `firewall` | IPv6 chain deletion fails, or the restore tool disappears after deletion. Inspect both families’ INPUT and FORWARD rules.                                                                      |
| `mtu`      | An IPv4 path selected by the staged port becomes too narrow. Check the original MTU and the new MTU after repair.                                                                              |
| `dns`      | The endpoint loses its DNS answer. A warm restart already in a down hook must finish with its checked address. The next two restarts fail. Repair DNS and check the new address on the device. |

On failure, the test reports the first violated guarantee and the shortest sequence it reproduced within its replay budget. It prints only safe values or counts for the failed check. An observation error appears as `unknown`, separate from a confirmed `absent` link. Run these commands from `src` with the reported seed, phase, resource and comma-separated actions. Omit `WG_LIFECYCLE_REPLAY` to regenerate the sequence. Omit `WG_LIFECYCLE_PHASE` to exercise all applicable phases.

```sh
WG_LIFECYCLE_SEED=12 WG_LIFECYCLE_PHASE=preDown WG_LIFECYCLE_RESOURCE=listener WG_LIFECYCLE_REPLAY=save,restart,disable pnpm test:unit test/unit/lifecycleModel.spec.ts
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_PHASE=preDown WG_LIFECYCLE_RESOURCE=listener WG_LIFECYCLE_REPLAY=save,restart,release,restart,restage,lostRotation,lostRevoke,maintain,maintain,enable pnpm test:unit test/unit/lifecycleModel.spec.ts
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_PHASE=postDown WG_LIFECYCLE_RESOURCE=export WG_LIFECYCLE_REPLAY=save,restart,restart,release,interrupt pnpm test:unit test/unit/lifecycleModel.spec.ts
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_PHASE=preDown WG_LIFECYCLE_RESOURCE=gateway WG_LIFECYCLE_REPLAY=save,failSync,restart,maintain,rotate,restage,restart,release,interrupt,expire,enable pnpm test:unit test/unit/lifecycleModel.spec.ts
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_PHASE=postDown WG_LIFECYCLE_RESOURCE=gateway WG_LIFECYCLE_REPLAY=save,restart,restart,release,interrupt pnpm test:e2e lifecycleModel.spec.ts
```

For a live failure that must remain pending through a rejected restart, run the following replay. It checks that maintenance clears the live error while the new subnet stays staged.

```sh
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_RESOURCE=listener WG_LIFECYCLE_REPLAY=save,failSync,restart,maintain,release,restart pnpm test:unit test/unit/lifecycleModel.spec.ts
```

Both adapters support `save`, `restart`, `release` and `interrupt`. Listener replays also support `disable` and `enable`. On the simulator, keep the gateway peer enabled until correction so the proposed default remains in conflict. The simulator also supports `restage`, `rotate`, `expire` and `maintain`. Six longer listener sequences per hook use the Go worker built with `-tags=simhost` to exercise these failures.

| Actions                                                                                   | What to check                                                                                                                                                    |
| ----------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `beforeWrite,maintain`                                                                    | The endpoint changes only on retry.                                                                                                                              |
| `lostAck,maintain`                                                                        | The device already has the new site grant when the write reports an error.                                                                                       |
| `lostRotation,lostRevoke,maintain,maintain,enable`                                        | After a lost rotation acknowledgement and a lost removal reply, the first retry proves absence. The second can publish. Re-enabling grants only the current key. |
| `armCheckpoint,restart,checkpoint,maintain` or `armCheckpoint,restart,checkpoint,restart` | A later generation runs PreDown once. Maintenance or an explicit restart retries the failed journal write without repeating the hook.                            |

Keep a reduced regression with the seed and actions. Replay the corresponding scenario on Linux with the packaged application for driver, kernel and ownership checks.

## Documentation

To edit a page online, select `edge` in the version dropdown and click the edit button.

To preview local changes, start Docker and run this from the repository root:

```sh
pnpm docs:preview
```

Open <http://localhost:8080>. The preview reloads when you save changes.
