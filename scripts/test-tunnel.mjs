import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { parseArgs } from 'node:util';

const root = resolve(import.meta.dirname, '..');
const cwd = join(root, 'tunnel-manager');
const { values } = parseArgs({
  options: {
    full: { type: 'boolean' },
    'go-only': { type: 'boolean' },
  },
});

// A macOS run otherwise never even compiles the netlink implementation.
for (const tags of [[], ['-tags=simhost']]) {
  execFileSync('go', ['vet', ...tags, './...'], {
    cwd,
    env: { ...process.env, GOOS: 'linux', CGO_ENABLED: '0' },
    stdio: 'inherit',
  });
}
execFileSync('go', ['test', './...'], { cwd, stdio: 'inherit' });
// Use the simulator run as the passing control for every mutation.
const mutations = [
  {
    file: 'api/server.go',
    from: 'handoff.pending = req',
    to: '// drop the undelivered request',
    test: 'api/TestWithdrawalDuringHandoff/revoke',
    diagnostic: 'lost decoded withdrawal at shutdown',
  },
  {
    file: 'network/hooks.go',
    from: 'link.Name != name || link.group != 0 || !vpn.ValidKind(link.Kind)',
    to: 'link.Name != name || !vpn.ValidKind(link.Kind)',
    test: 'network/TestRecoveryPreservesOtherGeneration/wireguard',
    diagnostic: "recovery claimed another installation's tunnel",
  },
  {
    file: 'network/hooks.go',
    from: 'current != nil && !current.SameHold(marker)',
    to: 'current != nil && marker == nil',
    test: 'network/TestRecoveryInspectsMarkerChangedByPostDown/manual_changed_matching_marker',
    diagnostic: 'new inspection marker ignored',
  },
  {
    file: 'network/controller.go',
    from: 'g.retire(p.revoked)',
    to: '// forget the committed removal while awaiting SQLite',
    test: 'network/TestPendingWithdrawalAtDisconnect/reenable=false',
    diagnostic: 'shutdown hook received the wrong grant after disconnect',
  },
  {
    file: 'network/decision.go',
    from: 'if e.invalid || r.revoked != nil {',
    to: 'if e.invalid {',
    test: 'api/TestServingReadFailureContainsRetiredPeer/revoke-failure',
    diagnostic: 'skipped fallback after failed serving read',
  },
  {
    file: 'network/planner.go',
    from: 'if s.RoutingTable == "off" && effective.id == 0 {',
    to: 'if s.RoutingTable == "off" {',
    test: 'network/TestPendingDefaultGrants/auto-to-off',
    diagnostic: 'unexpected IPv6 default grant',
  },
  {
    file: 'network/planner.go',
    from: 'base.table.id != 0 || !owns(prefix)',
    to: 'base.table.id == 0 || !owns(prefix)',
    test: 'network/TestPendingDefaultGrants/off-to-auto',
    diagnostic: 'unexpected IPv4 default grant',
  },
  {
    file: 'network/decision.go',
    from: 'e.step.input() == requestGrants',
    to: 'e.step == fallbackGrants || e.step == restrict',
    test: 'api/TestRestorationLiveChange/unchanged',
    diagnostic: 'restore ignored pending live work',
  },
  {
    file: 'network/decision.go',
    from: 'e.step.input() == requestGrants',
    to: 'e.step.input() == requestGrants && e.step != fallbackGrants',
    test: 'api/TestAccessRetryUsesServingConfig/fallback-unchanged',
    diagnostic: 'access update lost pending live work',
  },
  {
    file: 'network/apply.go',
    from: 'a.retryLive = u.needsDeviceUpdate(g)',
    to: 'a.retryLive = true',
    test: 'api/TestAccessRetryUsesServingConfig/withdraw-unchanged',
    diagnostic: 'ordinary withdrawal scheduled a sync',
  },
  {
    file: 'network/planner.go',
    from: ' || u.live.keyDigest() != g.base.keyDigest',
    to: '',
    test: 'api/TestAccessRetryUsesServingConfig/withdraw-key',
    diagnostic: 'access update lost pending live work',
  },
  {
    file: 'network/planner.go',
    from: '!ok || previous != endpoint',
    to: '!ok || (false && previous != endpoint)',
    test: 'api/TestAccessRetryUsesServingConfig/withdraw-endpoint',
    diagnostic: 'access update lost pending live work',
  },
  {
    file: 'network/filtering.go',
    from: 'm.generation(name).link.routePlan.retainEndpointPolicy(device.Peers)',
    to: '',
    test: 'api/TestAccessAfterPeerLoss/lost-endpoint',
    diagnostic: 'peer loss did not schedule a full sync',
  },
  {
    file: 'network/decision.go',
    from: 'rejected := e.step == replace && failedAttempt',
    to: 'rejected := false',
    test: 'api/TestWithdrawalRouteRetry/occupied',
    diagnostic: 'withdrawal left a stale route plan',
  },
  {
    file: 'network/filtering.go',
    from: 'targets[key] = true',
    to: 'targets[key] = false',
    test: 'network/TestStaleServingGrants/access-filter=false',
    diagnostic: 'stale snapshot did not remove only expired and revoked keys',
  },
  {
    file: 'network/filtering.go',
    from: 'maps.Copy(targets, revoked)',
    to: 'maps.Copy(targets, removalTargets{})',
    test: 'network/TestStaleServingGrants/fallback-filter=true',
    diagnostic: 'stale snapshot did not remove only expired and revoked keys',
  },
  {
    file: 'network/filtering.go',
    from: 'return retainDownPeers(j, r, device.Peers)',
    to: 'return nil',
    test: 'network/TestWithdrawalDownConfig/private',
    diagnostic: 'withdrawal left an incorrect shutdown snapshot',
  },
  {
    file: 'network/hooks.go',
    from: 'if r.Phase == state.HookReady && !hasUnpublishedGrants(r) {',
    to: 'if false {',
    test: 'network/TestWithdrawalDownConfig/interrupted-revoke',
    diagnostic: 'received stale peers or changed settings',
  },
  {
    file: 'network/startup_filter.go',
    from: 'return (p.addressPlan != "" || p.restoring) && len(p.next.peers) != 0',
    to: 'return p.addressPlan != "" && *p.next.Firewall.Enabled',
    test: 'network/TestGrantDeadline/acknowledge',
    diagnostic: 'unpublished peers not contained',
  },
  {
    file: 'network/publication.go',
    from: 'runtime.consuming = r',
    to: 'runtime.consuming = nil',
    test: 'network/TestPublicationCheckpoint/renamed',
    diagnostic: 'lost committed generation after rename',
  },
  {
    file: 'network/publication.go',
    from: 'plan, err := m.livePlan(ctx, proof)',
    to: 'plan, err := &StartedPlan{Managed: true}, error(nil)',
    test: 'network/TestPublicationBarrier/link-down',
    diagnostic: 'accepted stale publication after sync',
  },
  {
    file: 'network/publication.go',
    from: 'r.Unpublished = true',
    to: 'r.Unpublished = false',
    test: 'network/TestPublicationBarrier/worker-loss',
    diagnostic: 'unconfirmed peers reached PreDown',
  },
  {
    file: 'network/publication.go',
    from: 'return m.commitGrants(r.Name, deadline, rename)',
    to: 'return rename()',
    test: 'network/TestRetainedGrantCommit/late-expiry',
    diagnostic: 'accepted expired grants after staging',
  },
  {
    file: 'network/publication.go',
    from: 'if err := m.lifetime(name).Err(); err != nil {',
    to: 'if err := m.sessionContext.Err(); err != nil {',
    test: 'network/TestGrantSession/daemon',
    diagnostic: 'unexpected grant commit',
  },
  {
    file: 'network/publication.go',
    from: 'ctx, cancel := grantContext(op, deadline)',
    to: 'ctx, cancel := grantContext(op, 0)',
    test: 'network/TestRetainedGrantCommit/blocked-read',
    diagnostic: 'post-release read outlived the grant deadline',
  },
  {
    file: 'network/filtering.go',
    from: 'g.peers = present',
    to: '_ = present',
    test: 'api/TestPartialGrantRefresh/filter=true',
    diagnostic: 'partial refresh blocked healthy peers',
  },
  {
    file: 'network/hooks.go',
    from: 'g.base.rebuild = true',
    to: 'g.base.rebuild = false',
    test: 'api/TestRebuildAfterFailedGuardRelease/before:ip6tables',
    diagnostic: 'failed guard recovery did not schedule a rebuild',
  },
  {
    file: 'network/filtering.go',
    from: 'if r.revoked != nil && g.runtime.record != nil {',
    to: 'if false {',
    test: 'api/TestWithdrawalLeavesUnresolvedPeerPending/revoke',
    diagnostic: 'withdrawal activated an unresolved peer',
  },
  {
    file: 'network/startup.go',
    from: 'Unpublished: true,',
    to: 'Unpublished: !x.restoring,',
    test: 'api/TestRestorationWithdrawal/filter=false-inherited',
    diagnostic: 'PreDown observed 1 device peers and 1 config peers, want 0',
  },
  {
    file: 'network/filtering.go',
    from: 'if r.Unpublished && r.HasDownHooks() {',
    to: 'if false {',
    test: 'api/TestRestorationWithdrawal/filter=false-blocked-snapshot',
    diagnostic: 'released access before securing the shutdown snapshot',
  },
  {
    file: 'network/activation.go',
    from: 'if err := a.plan.checkGrants(); err != nil {',
    to: 'if err := a.plan.checkGrants(); false {',
    test: 'network/TestGrantDeadline/activate',
    diagnostic: 'expired proposal replaced the previous export',
  },
  {
    file: 'network/replacement.go',
    from: 'confirmed.GrantsExpireAt = x.next.grantDeadline()',
    to: 'confirmed.GrantsExpireAt = 0',
    test: 'network/TestGrantDeadline/acknowledge',
    diagnostic: 'expired proof still accepted',
  },
  {
    file: 'network/apply.go',
    from: 'if err := m.stop(name, resumeRecordedTeardown); err != nil {',
    to: 'if err := error(nil); err != nil {',
    test: 'api/TestMaintenanceResumesInterruptedRestoration/post-up',
    diagnostic: 'maintenance could not resume interrupted restoration',
  },
  {
    file: 'network/reconcile.go',
    from: 'return m.applyAccess(p.reconciliation, *grants)',
    to: 'p.revoked = nil\n\t\treturn m.applyAccess(p.reconciliation, *grants)',
    test: 'api/TestMaintenanceChecksRetiredKeysAcrossRestoration/grants',
    diagnostic: 'accepted a retired key in grants',
  },
  {
    file: 'network/decision.go',
    from: 'return verifyHeld',
    to: 'return skipIntent',
    test: 'network/TestRemovalProofPrecedesStartupSnapshot/held',
    diagnostic: 'expected step',
  },
  {
    file: 'network/activation.go',
    from: '\tif response.Snapshot != a.Fingerprint {',
    to: '\tif false {',
    test: 'api/TestPreparedSnapshot/confirmed',
    diagnostic: 'stale snapshot:',
  },
  {
    file: 'simhost/host.go',
    from: 'if err := apply(); err != nil {',
    to: 'if err := Fault("after:"+name); err != nil { return err }\n\tif err := apply(); err != nil {',
    test: 'api/TestAutomaticMTUAfterLostManualAck/automatic',
    diagnostic: 'expected a manual write followed by rollback',
  },
];

function simulator(args, status) {
  const run = spawnSync('go', ['test', '-tags=simhost', '-json', ...args], {
    cwd,
    encoding: 'utf8',
    maxBuffer: 64 * 1024 * 1024,
  });
  if (run.error) throw run.error;
  const events = run.stdout
    .trim()
    .split('\n')
    .filter(Boolean)
    .map((line) => JSON.parse(line));
  if (run.status !== status) {
    process.stderr.write(run.stderr);
    for (const event of events) {
      if (event.Output) process.stderr.write(event.Output);
    }
    throw new Error('Unexpected simulator test result');
  }
  return events;
}

const passed = new Set();
for (const event of simulator(['./...'], 0)) {
  if (!event.Test && event.Output) process.stdout.write(event.Output);
  if (event.Test && event.Action === 'pass') {
    passed.add(event.Package.split('/').at(-1) + '/' + event.Test);
  }
}

function checkMutation({ test, diagnostic }, overlay) {
  const [pkg, name, subtest] = test.split('/');
  const events = simulator(
    [
      '-count=1',
      '-overlay',
      overlay,
      '-run',
      `^${name}$/^${subtest}$`,
      `./internal/${pkg}`,
    ],
    1
  );
  const target = events.filter((event) => event.Test === `${name}/${subtest}`);
  if (
    target.at(-1)?.Action !== 'fail' ||
    !target.some((event) => event.Output?.includes(diagnostic))
  ) {
    for (const event of events) {
      if (event.Output) process.stderr.write(event.Output);
    }
    throw new Error(`${test} must fail with "${diagnostic}"`);
  }
}

if (values.full) {
  const dir = mkdtempSync(join(tmpdir(), 'wg-mutations-'));
  try {
    for (const change of mutations) {
      const file = join(cwd, 'internal', change.file);
      const source = readFileSync(file, 'utf8');
      if (source.split(change.from).length !== 2) {
        throw new Error(
          `Update the mutation for ${change.test}. Expected one match in ${change.file}`
        );
      }
      const replacement = join(dir, 'mutant.go');
      const overlay = join(dir, 'overlay.json');
      writeFileSync(replacement, source.replace(change.from, change.to));
      writeFileSync(
        overlay,
        JSON.stringify({ Replace: { [file]: replacement } })
      );
      if (!passed.has(change.test)) {
        throw new Error(`${change.test} must pass on the original code`);
      }
      checkMutation(change, overlay);
      console.log(`Detected mutation in ${change.file} with ${change.test}`);
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

// CI runs the entire unit suite separately, including these scenarios.
if (!values['go-only']) {
  execFileSync(
    'pnpm',
    ['test:unit', '--coverage.enabled=false', '--maxWorkers=4'],
    { cwd: join(root, 'src'), stdio: 'inherit' }
  );
}
