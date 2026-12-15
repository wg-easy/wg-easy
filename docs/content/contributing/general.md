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

CI runs six seeded sequences through the application queue and the Go controller over the same stdio interface as the container. A test worker built with `-tags=simhost` simulates host resources. After every action the model compares the expected network with the simulated device, a separate SQLite connection, a downloaded profile, health and hook effects. The packaged tests replay the short sequences for seeds 12 and 13 against SQLite and Linux. Even seeds trigger a port conflict in PreDown. Odd seeds trigger it in PostDown.

On failure, the test reports the first violated guarantee, expected and actual state, and the shortest sequence it reproduced within its replay budget. Run these commands from `src` with the reported seed and comma-separated actions. Omit `WG_LIFECYCLE_REPLAY` to regenerate the sequence.

```sh
WG_LIFECYCLE_SEED=12 WG_LIFECYCLE_REPLAY=save,restart,disable pnpm test:unit test/unit/lifecycleModel.spec.ts
WG_LIFECYCLE_SEED=12 pnpm test:e2e lifecycleModel.spec.ts
```

For a live failure that must remain pending through a rejected restart, run the following replay. It checks that maintenance clears the live error while the new subnet stays staged.

```sh
WG_LIFECYCLE_SEED=13 WG_LIFECYCLE_REPLAY=save,failSync,restart,maintain,release,restart pnpm test:unit test/unit/lifecycleModel.spec.ts
```

The packaged sequence supports `save`, `restart`, `disable`, `enable`, `release` and `interrupt`. The longer simulated sequences also restage settings, rotate and expire keys and exercise these failures.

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
