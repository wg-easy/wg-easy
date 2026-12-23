#!/usr/bin/env bash
# Exercise the public Vitest CLI with the real compiler, SQLite and manager.
set -Eeuo pipefail
trap 'echo "Simulator check failed at line $LINENO" >&2' ERR

cd "$(dirname "${BASH_SOURCE[0]}")/../src"
probe="$(mktemp -d "${TMPDIR:-/tmp}/wg-runner.XXXXXX")"
trap 'rm -rf "$probe"' EXIT

GO_BINARY="$(command -v go)"
export GO_BINARY
export PATH="$probe:$PATH"
cat > "$probe/go" <<'PROBE'
#!/usr/bin/env bash
set -euo pipefail
if [[ $1 != build ]]; then exec "$GO_BINARY" "$@"; fi
args=("$@")
while [[ $1 != -o ]]; do shift; done
echo "$2" >> "$WG_PROBE.builds"
if [[ ${WG_PROBE_FAIL:-} == yes ]]; then
  touch "$2"
  echo "simulator build failed on purpose" >&2
  exit 1
fi
"$GO_BINARY" "${args[@]}"
mv "$2" "$2.real"
cat > "$2" <<'LAUNCH'
#!/usr/bin/env bash
set -euo pipefail
test -s "$WG_TEST_HOST/wg-easy.db"
echo "$WG_TEST_HOST" >> "$WG_PROBE.hosts"
echo "$PPID" >> "$WG_PROBE.workers"
exec "$0.real" "$@"
LAUNCH
chmod +x "$2"
PROBE
chmod +x "$probe/go"

run_unit_tests() {
  pnpm test:unit --coverage.enabled=false --maxWorkers=2 "$@"
}

check_build_cleanup() {
  test "$(wc -l < "$1.builds")" -eq 1
  test ! -e "$(dirname "$(cat "$1.builds")")"
}

WG_PROBE="$probe/unrelated" run_unit_tests tunnelKind.spec.ts
test ! -e "$probe/unrelated.builds"

focused=(portAdmission.spec.ts -t 'rejects a busy port twice')
if WG_PROBE="$probe/failed" WG_PROBE_FAIL=yes run_unit_tests "${focused[@]}" > "$probe/error" 2>&1; then
  echo "Expected the simulator build to fail" >&2
  exit 1
fi
if ! grep -Fq 'simulator build failed on purpose' "$probe/error"; then
  cat "$probe/error" >&2
  exit 1
fi
check_build_cleanup "$probe/failed"

# One manager crashes and recovers in parallel with a separate busy-port test.
# A second invocation builds and cleans up its own copy at the same time.
WG_PROBE="$probe/focused" run_unit_tests "${focused[@]}" &
pid=$!
WG_PROBE="$probe/parallel" run_unit_tests portAdmission.spec.ts lifecycleModel.spec.ts \
  -t 'rejects a busy port twice|holds uncertain PreDown'
wait "$pid"
check_build_cleanup "$probe/focused"
check_build_cleanup "$probe/parallel"
test "$(sort -u "$probe"/*.builds | wc -l)" -eq 3
test "$(sort -u "$probe/parallel.workers" | wc -l)" -eq 2
test "$(sort -u "$probe"/*.hosts | wc -l)" -eq 3
while read -r host; do test ! -e "$host"; done < <(cat "$probe"/*.hosts)
