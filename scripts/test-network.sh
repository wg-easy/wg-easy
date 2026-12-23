#!/usr/bin/env bash
set -euo pipefail

# Use the runtime image built by test-e2e.sh, but compile the current Go tests
# for its Linux architecture even when running from macOS.
cd "$(dirname "${BASH_SOURCE[0]}")/../tunnel-manager"
image="${E2E_IMAGE:-wg-easy-e2e:local}"
driver="${E2E_WG_DRIVER:-kernel}"
case "$driver" in
  kernel|userspace) ;;
  *) echo "Expected E2E_WG_DRIVER=kernel or userspace" >&2; exit 1 ;;
esac
arch="$(docker image inspect --format '{{.Architecture}}' "$image")"
dir="$(mktemp -d "${TMPDIR:-/tmp}/wg-easy-network.XXXXXX")"
trap 'rm -rf "$dir"' EXIT
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -c -o "$dir/network.test" ./internal/network
binary="$dir/network.test:/network.test:ro"
tests=$(docker run --rm --network none -v "$binary" "$image" /network.test -test.list='^Test')

network_test() {
  local selector=$1
  shift
  docker run --rm --network none --cap-add NET_ADMIN --cap-add SYS_ADMIN "$@" \
    -e E2E_WG_DRIVER="$driver" \
    --device /dev/net/tun --sysctl net.ipv4.conf.all.src_valid_mark=1 \
    -v "$binary" "$image" iptables-backend /network.test -test.v "$selector"
}

test_names() {
  # A stale -test.run selector silently drops the renamed test.
  local name
  for name in "$@"; do
    if ! grep -Fxq "$name" <<< "$tests"; then
      echo "Unknown network test $name" >&2
      return 1
    fi
  done
  local IFS='|'
  printf '^(%s)$' "$*"
}

if [[ "$driver" == userspace ]]; then
  # CI repeats these cases with both kernel modules disabled on the host.
  userspace_tests=$(test_names \
    TestDirectAndPreparedDrivers TestPreparedStartReportsDriverInspectionFailure \
    TestDaemonReadiness TestColdEndpointZonesMatchStartup \
    TestAmneziaCapabilityPreflight TestAmneziaSignaturePreflight \
    TestRecoverInterruptedReplacementProbe TestReplacementProbeRecoversRefusedSocket \
    TestRestartRechecksUserspaceExecutable TestRestartRequiresTUNCreation \
    TestActivationReleasesPartiallyCreatedTUN TestAutomaticMTUUsesScopedEndpointUplink \
    TestRestartChecksScopedEndpointInterface TestPoolUsesTransportEndpointScope \
    TestAutomaticSiteWithScopedEndpointPolicy TestRestartChecksStagedListenPort \
    TestListenPortTakenAfterPreparation TestReplacementPortOccupiedDuringDownHook \
    TestDeletionInvalidatesPortCheck)
  network_test "-test.run=$userspace_tests" -e WG_TEST_DENY_MOUNT=1
else
  # On non-Linux hosts the portable Go suite cannot run the Linux-only
  # cancellation and routing tests. Run them here without NET_ADMIN.
  for package in firewall netlinkctx policy; do
    GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -c -o "$dir/$package.test" "./internal/$package"
    docker run --rm --network none -v "$dir/$package.test:/check.test:ro" "$image" /check.test -test.v
  done

  # Only these cases mount procfs or bind-mount test paths. Deny mount(2) for
  # everything else even on hosts without Docker's default AppArmor profile.
  mount_tests=$(test_names \
    TestColdConfigExportTarget TestDownHookChangesDriver TestPoolLocalRoutes \
    TestColdPoolWithMultipathUplinks TestNumericPoolUplinkSurvival \
    TestAutomaticMTUFallbackNexthops TestRestartChecksGatewaySourceMark \
    TestRestartChecksNewLinkIPv6 TestRestartPreservesTunnelWhenPreDownRemovesEndpointZone \
    TestRestartChecksUserspaceSocketMounts)
  network_test "-test.skip=$mount_tests" -e WG_TEST_DENY_MOUNT=1
  network_test "-test.run=$mount_tests" --security-opt apparmor=unconfined
fi
