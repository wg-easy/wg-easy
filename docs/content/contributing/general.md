---
title: Development
---

## Run the app

Install Docker with Compose, the Node.js version in `.node-version` and the pnpm version in `package.json`. Start the development server from the repository root.

```sh
pnpm dev
```

Open <http://localhost:51821> and sign in with the test account in [docker-compose.dev.yml](https://github.com/wg-easy/wg-easy/blob/master/docker-compose.dev.yml). Keep the development server private. Compose watches `src/` and rebuilds the container when the tunnel manager changes. Stop it with Ctrl+C.

Use `pnpm cli:dev` from the repository root to try the CLI. For editor support, run `pnpm install` in `src/` to generate Nuxt's types and auto-imports.

## Tests

For app changes, install Go as specified in `tunnel-manager/go.mod` and make sure Bash is available. The unit tests build a local tunnel manager and run hooks in temporary directories.

```sh
cd src
pnpm install
pnpm test:unit
pnpm lint
pnpm typecheck
pnpm format:check
```

To run one file, use `pnpm test:unit --coverage.enabled=false test/unit/clientPagination.spec.ts`. Add a test that reproduces the problem when fixing a bug.

### Browser tests

Use a Linux Docker host with WireGuard, `/dev/net/tun`, IPv4 and IPv6 filtering, and Docker Compose 2.20.2 or newer. Run the following commands in `src/`.

```sh
pnpm exec playwright install chromium
pnpm test:e2e
```

The tests build the image and clean up their containers and data. Open a failure report with `pnpm exec playwright show-report`. After editing only the tests, reuse the image with `E2E_SKIP_BUILD=1 pnpm test:e2e`.

### Tunnel manager

From the repository root, run `node scripts/test-tunnel.mjs` to check the Go builds, run the Go tests with and without the simulated host, and run the app's unit tests. Add `--full` for the mutation checks used in CI.

For Linux networking, upgrade tests and reproducing a failed run, see [Testing the tunnel manager](https://github.com/wg-easy/wg-easy/blob/master/tunnel-manager/README.md#testing-the-tunnel-manager).

## Documentation

Edit the Markdown files in `docs/content/`. To edit on GitHub, select **edge** in the docs version menu and use the edit button on the page.

With Docker running, start the preview from the repository root.

```sh
pnpm docs:preview
```

Open <http://localhost:8080>. The preview reloads as you save. To check formatting, run `pnpm install` and `pnpm format:check:docs` at the repository root.
