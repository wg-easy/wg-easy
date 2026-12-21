#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export E2E_RUN_DIR
E2E_RUN_DIR="$(mktemp -d "${TMPDIR:-/tmp}/wg-easy-e2e.XXXXXX")"

cleanup() {
  local marker
  for marker in "$E2E_RUN_DIR"/wg-easy-e2e-*; do
    [[ -f "$marker" ]] || continue
    docker compose --env-file /dev/null -f "$repo_root/docker-compose.test.yml" --profile '*' \
      -p "${marker##*/}" down --volumes --remove-orphans >/dev/null 2>&1 || true
  done
  rm -rf "$E2E_RUN_DIR"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ "${E2E_SKIP_BUILD:-}" != 1 ]]; then
  docker build -t "${E2E_IMAGE:-wg-easy-e2e:local}" "$repo_root"
fi

cd "$repo_root/src"
pnpm exec playwright test "$@"
