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

Browser tests cover setup, login, client management, VPN connectivity, and restarts.
They require Docker Compose v2 and WireGuard support in Docker's Linux kernel.
Still in `src`, run:

```sh
pnpm exec playwright install chromium
pnpm test:e2e
```

The tests build the app and clean up their containers and data afterward.
To inspect a failure, run `pnpm exec playwright show-report` from `src`.

From the repository root, run the Go tests and the simulated host API tests.

```sh
go -C tunnel-manager test ./...
go -C tunnel-manager test -tags=simhost ./internal/api
```

The Linux network tests need `CAP_NET_ADMIN` and `CAP_SYS_ADMIN` to create isolated VPN interfaces. CI runs these tests on pull requests.

### Replaying tunnel lifecycle failures

Both the simulated host and packaged Linux tests run restart sequences through the application queue and the Go controller. The two adapters share the `listener` and `gateway` cases. Each down hook can occupy the proposed UDP port or install a competing IPv4 default in table 600. A separate `early` case occupies the port before PreDown. The model requires two rejections before releasing the resource. Seed 12 retries in the same process and seed 13 retries after a process exit.

After each action the model checks both client addresses through a separate SQLite connection, the number of committed IPv4 assignments, the downloaded profile, the serving interface identity, gateway prefixes, peer grants, port, health and hook count. If PreDown blocks the replacement, the original interface must survive. If PostDown blocks only the replacement, the previous network must return on a new generation. A missing resource shared by both networks can leave the tunnel down. The model checks for an absent link in that case. The second rejection must preserve the state left by the first.

The simulator runs all eight resources with both seeds at `early`, `preDown` and `postDown`. Its early gateway case has no down hook that might release the route. The remaining six resources below use the same timing matrix. For the first four, seed 13 also disables the peer through a separate SQLite connection inside the hook. Check that the retained or newly started generation honors the change.

| Resource | Fault and independent observation |
| --- | --- |
| `driver` | Kernel support disappears and the fallback cannot open TUN. Restore kernel support for the retry. |
| `export` | A directory occupies the public configuration path. Restore the original file and check that publication happens once. |
| `socket` | A foreign file blocks the other driver’s staging directory. Its inode and contents must survive rejection. |
| `firewall` | IPv6 chain deletion fails, or the restore tool disappears after deletion. Inspect both families’ INPUT and FORWARD rules. |
| `mtu` | An IPv4 path selected by the staged port becomes too narrow. Check the original MTU and the new MTU after repair. |
| `dns` | The endpoint loses its DNS answer. A warm restart already in a down hook must finish with its checked address. The next two restarts fail. Repair DNS and check the new address on the device. |

On failure, the test reports the first violated guarantee, expected and actual state, and the shortest sequence it reproduced within its replay budget. Run these commands from `src` with the reported seed, phase, resource and comma-separated actions. Omit `WG_LIFECYCLE_REPLAY` to regenerate the sequence. Omit `WG_LIFECYCLE_PHASE` to exercise all applicable phases.

```sh
WG_LIFECYCLE_SEED=12 WG_LIFECYCLE_PHASE=preDown WG_LIFECYCLE_RESOURCE=listener WG_LIFECYCLE_REPLAY=save,restart,disable pnpm test:unit test/unit/lifecycleModel.spec.ts
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_PHASE=postDown WG_LIFECYCLE_RESOURCE=export WG_LIFECYCLE_REPLAY=save,restart,restart,release,interrupt pnpm test:unit test/unit/lifecycleModel.spec.ts
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_PHASE=postDown WG_LIFECYCLE_RESOURCE=gateway WG_LIFECYCLE_REPLAY=save,restart,restart,release,interrupt pnpm test:e2e lifecycleModel.spec.ts
```

For a live failure that must remain pending through a rejected restart, run the following replay. It checks that maintenance clears the live error while the new subnet stays staged.

```sh
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_RESOURCE=listener WG_LIFECYCLE_REPLAY=save,failSync,restart,maintain,release,restart pnpm test:unit test/unit/lifecycleModel.spec.ts
```

All resources support `save`, `restart`, `release` and `interrupt`. The peer must stay enabled in gateway replays to keep its proposed default route. Listener replays also support `disable` and `enable`. Six longer listener sequences per hook use the Go worker built with `-tags=simhost` to restage settings, rotate and expire keys and exercise these failures.

| Actions | What to check |
| --- | --- |
| `beforeWrite,maintain` | The endpoint changes only on retry. |
| `lostAck,maintain` | The device already has the new site grant when the write reports an error. |
| `armCheckpoint,restart,checkpoint,maintain` or `armCheckpoint,restart,checkpoint,restart` | A later generation runs PreDown once. Maintenance or an explicit restart retries the failed journal write without repeating the hook. |

Keep a reduced regression with the seed and actions. Replay the corresponding scenario on Linux with the packaged application for driver, kernel and ownership checks.

## Documentation

To edit a page online, select `edge` in the version dropdown and click the edit button.

To preview local changes, start Docker and run this from the repository root:

```sh
pnpm docs:preview
```

Open <http://localhost:8080>. The preview reloads when you save changes.
