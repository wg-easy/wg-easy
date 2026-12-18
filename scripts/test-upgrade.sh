#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../src"
export WG_UPGRADE_DIR
WG_UPGRADE_DIR="$(mktemp -d "${TMPDIR:-/tmp}/wg-upgrade.XXXXXX")"
trap 'rm -rf "$WG_UPGRADE_DIR"' EXIT

# Run each repository, migrator and profile generator with its own aliases.
# Neither snapshot needs Nuxt's generated tsconfig or a deployed volume.
seed() {
  local manager="$1" revision="$2" snapshot="$WG_UPGRADE_DIR/$1"
  mkdir -p "$snapshot/test/unit"
  git -C .. archive "$revision:src" server shared package.json vitest.config.ts \
    ':(exclude)**/*.env' ':(exclude)server/tsconfig.json' | tar -xf - -C "$snapshot"
  ln -s "$PWD/node_modules" "$snapshot/node_modules"
  cp test/upgrade/seed.js "$snapshot/test/unit/seed.spec.ts"
  (
    cd "$snapshot"
    WG_PREVIOUS_MANAGER="$manager" node_modules/.bin/vitest run --project unit --coverage.enabled=false
  )
}

seed quick 53d7a04da19a5d3c051bd0c2d0895cf4eb0c30d9
seed native 0acec7907a9d7d2a01f598d053b91ccfa0dac609
node_modules/.bin/vitest run --project upgrade --coverage.enabled=false "$@"
