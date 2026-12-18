//go:build linux || simhost

package firewall

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
)

type table struct {
	name string
	ipv6 bool
}

var parents = []string{"INPUT", "FORWARD"}

func tables(name string, ipv6 bool) []table {
	families := []table{{name: name}}
	if ipv6 {
		families = append(families, table{name: name, ipv6: true})
	}
	return families
}

func (t table) binary() string {
	if t.ipv6 {
		return "ip6tables"
	}
	return "iptables"
}

func (t table) chain() string { return "WG_CLIENTS_" + t.name }

func (t table) guard() []string {
	return []string{"-i", t.name, "-m", "comment", "--comment", "wg-easy rebuild " + t.name, "-j", "DROP"}
}

func (t table) outboundGuard() []string {
	return []string{"-o", t.name, "-m", "comment", "--comment", "wg-easy rebuild " + t.name, "-j", "DROP"}
}

func (t table) jump() []string { return []string{"-i", t.name, "-j", t.chain()} }

func (t table) run(ctx context.Context, args ...string) (string, error) {
	return command(ctx, t.binary(), "", args...)
}

// xtables escapes quotes and backslashes in comments with a backslash.
// Translate those two escapes to the quoting understood by encoding/csv.
var ruleEscapes = strings.NewReplacer(`\\`, `\`, `\"`, `""`)

// Only compare rules in our fixed format. Foreign rules still occupy a
// position, even if their quoted arguments use syntax we don't recognize.
func ruleArgs(line string) []string {
	r := csv.NewReader(strings.NewReader(ruleEscapes.Replace(line)))
	r.Comma = ' '
	args, err := r.Read()
	if err != nil {
		return nil
	}
	return args
}

// Keep the rules in iptables order and decode arguments only for chains we inspect.
type filterListing struct {
	declared map[string]bool
	rules    map[string][]string
}

func (t table) list(ctx context.Context, chain ...string) (filterListing, error) {
	out, err := t.run(ctx, append([]string{"-S"}, chain...)...)
	if err != nil {
		return filterListing{}, err
	}
	listing := filterListing{declared: make(map[string]bool), rules: make(map[string][]string)}
	for line := range strings.SplitSeq(out, "\n") {
		op, rest, _ := strings.Cut(line, " ")
		switch op {
		case "-N":
			listing.declared[rest] = true
		case "-A":
			if chain, args, ok := strings.Cut(rest, " "); ok {
				listing.rules[chain] = append(listing.rules[chain], args)
			}
		}
	}
	return listing, nil
}

func matchesRule(line string, spec []string) bool {
	return slices.Equal(ruleArgs(line), spec)
}

// A hook or interrupted rebuild can leave several copies of the same rule.
func countRule(rules []string, spec []string) int {
	count := 0
	for _, rule := range rules {
		if matchesRule(rule, spec) {
			count++
		}
	}
	return count
}

func Guard(ctx context.Context, name string, ipv6 bool) error {
	for _, t := range tables(name, ipv6) {
		listing, err := t.list(ctx)
		if err != nil {
			return err
		}
		batch := newFilterBatch()
		t.placeGuards(batch, listing)
		if err := batch.restore(ctx, t); err != nil {
			return err
		}
		installed, err := t.list(ctx)
		if err != nil {
			return err
		}
		if err := t.checkGuards(installed); err != nil {
			return err
		}
	}
	return nil
}

const ownerPrefix = "WG_OWNER_"

// A private, unreferenced chain pins the public chain across hook edits. The
// kernel will not delete the public chain as long as this reference survives.
func anchor(id uint64) string {
	return fmt.Sprintf(ownerPrefix+"%016x", id)
}

func (t table) ownsChain(listing filterListing, id uint64) bool {
	rules := listing.rules[anchor(id)]
	return id != 0 && len(rules) == 1 && matchesRule(rules[0], []string{"-j", t.chain()})
}

// A matching anchor proves ownership. Either chain name on its own is a conflict.
func (t table) checkOwnership(listing filterListing, id uint64) (bool, error) {
	if t.ownsChain(listing, id) {
		return true, nil
	}
	if listing.declared[t.chain()] || (id != 0 && listing.declared[anchor(id)]) {
		err := fmt.Errorf("%s filter chain %s conflicts with an existing chain whose ownership cannot be verified", t.binary(), t.chain())
		// The old managers left unmarked chains. Their jump patterns can
		// suggest a cleanup guide, but cannot establish ownership.
		rules := listing.rules[t.chain()]
		if len(rules) > 0 && matchesRule(rules[len(rules)-1], []string{"-j", "DROP"}) &&
			countRule(listing.rules["FORWARD"], t.jump()) == 1 {
			// A different Go generation can have the same two jumps.
			for parent, refs := range listing.rules {
				if strings.HasPrefix(parent, ownerPrefix) && countRule(refs, []string{"-j", t.chain()}) > 0 {
					return false, err
				}
			}
			switch countRule(listing.rules["INPUT"], t.jump()) {
			case 0:
				return false, fmt.Errorf("%w. Version 15.5 can leave these rules after shutdown. See shared network namespace cleanup in the 15.5 to 15.6 upgrade guide", err)
			case 1:
				return false, fmt.Errorf("%w. INPUT and FORWARD both reference this chain. See the wg-quick and awg-quick development image cleanup instructions in the 15.5 to 15.6 upgrade guide", err)
			}
		}
		return false, err
	}
	return false, nil
}

// Use one ownership observation for the selected operation, including
// the restore tool that a removal will need after the link is gone.
func (t table) check(ctx context.Context, id uint64) (filterListing, bool, error) {
	for _, binary := range []string{t.binary(), t.binary() + "-restore"} {
		if err := checkTool(binary); err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				err = fmt.Errorf("%w: install %s on the host system", ErrMissingTool, binary)
			}
			return filterListing{}, false, err
		}
	}
	listing, err := t.list(ctx)
	if err != nil {
		return filterListing{}, false, err
	}
	owned, err := t.checkOwnership(listing, id)
	return listing, owned, err
}

// Check both filter tables before recording a cleanup obligation. A missing
// binary on first enable therefore cannot prevent a later unfiltered start.
func Check(ctx context.Context, name string, ipv6 bool, id uint64) error {
	for _, t := range tables(name, ipv6) {
		if _, _, err := t.check(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// CheckRemoval compares the kernel's chain reference counts with the jumps
// Remove will detach. The nft backend can accept -X in a --test batch even
// when committing the same deletion would fail with EBUSY.
func CheckRemoval(ctx context.Context, name string, ipv6 bool, id uint64) error {
	for _, t := range tables(name, ipv6) {
		listing, owned, err := t.check(ctx, id)
		if err != nil {
			return err
		}
		if !owned {
			continue
		}
		jumps := 1 // The private ownership chain jumps to the public chain.
		for _, parent := range parents {
			jumps += countRule(listing.rules[parent], t.jump())
		}
		for chain, want := range map[string]int{t.chain(): jumps, anchor(id): 0} {
			out, err := t.run(ctx, "-n", "-L", chain)
			if err != nil {
				return err
			}
			header := fmt.Sprintf("Chain %s (%d references)", chain, want)
			if !slices.Contains(strings.Split(out, "\n"), header) {
				return fmt.Errorf("%s cannot verify removal of all references to %s", t.binary(), chain)
			}
		}
		if err := t.removalBatch(listing, id).restore(ctx, t, "--test"); err != nil {
			return err
		}
	}
	return nil
}

// CheckRules asks the configured restore backend to validate the same guards
// and client rules as startup. A nil config checks only the guards used before PreUp.
func CheckRules(ctx context.Context, name string, ipv6 bool, cfg *Config) error {
	for _, t := range tables(name, ipv6) {
		batch := newFilterBatch()
		// Guard-only starts also depend on being able to inspect both
		// families, even when no client chain belongs to this generation.
		if cfg == nil {
			if _, err := t.list(ctx); err != nil {
				return err
			}
		} else {
			rules, err := cfg.rules(name, t.ipv6)
			if err != nil {
				return err
			}
			// A chain declaration works for both a cold start and an existing
			// serving chain. --test discards the entire restore transaction.
			fmt.Fprintf(&batch.text, ":%s - [0:0]\n", t.chain())
			t.placePolicy(batch, rules, filterListing{})
		}
		t.placeGuards(batch, filterListing{})
		if err := batch.restore(ctx, t, "--test"); err != nil {
			return err
		}
	}
	return nil
}

// Matches also detects out-of-band changes and guards left by a failed update.
// Any unreadable or unrecognized rule set goes through the guarded path.
func Matches(ctx context.Context, name string, ipv6 bool, id uint64, cfg *Config) bool {
	return checkPolicy(ctx, name, ipv6, id, cfg, false) == nil
}

// Inspect the committed chains before releasing either family or running
// PostUp, and again after release before reporting a serving policy.
func checkPolicy(ctx context.Context, name string, ipv6 bool, id uint64, cfg *Config, guarded bool) error {
	for _, t := range tables(name, ipv6) {
		want, err := cfg.rules(name, t.ipv6)
		if err != nil {
			return err
		}
		listing, err := t.list(ctx)
		if err != nil {
			return err
		}
		if !t.ownsChain(listing, id) || !slices.EqualFunc(listing.rules[t.chain()], want, matchesRule) {
			return fmt.Errorf("%s cannot verify owned policy in %s", t.binary(), t.chain())
		}
		if guarded {
			if err := t.checkGuards(listing); err != nil {
				return err
			}
		}
		for _, parent := range []string{"OUTPUT", "FORWARD"} {
			if countRule(listing.rules[parent], t.outboundGuard()) != 0 {
				return fmt.Errorf("%s unexpected outbound guard in %s", t.binary(), parent)
			}
		}
		for _, parent := range parents {
			if !t.attached(listing.rules[parent]) {
				return fmt.Errorf("%s cannot verify %s jump to %s", t.binary(), parent, t.chain())
			}
		}
	}
	return nil
}

// Consume each leading guard from the listing so the caller can inspect
// the jumps that will be exposed on release.
func (t table) checkGuards(listing filterListing) error {
	take := func(chain string, rule []string) bool {
		lines := listing.rules[chain]
		if len(lines) == 0 || !matchesRule(lines[0], rule) {
			return false
		}
		listing.rules[chain] = lines[1:]
		return true
	}
	if !take("INPUT", t.guard()) || !take("FORWARD", t.guard()) ||
		!take("FORWARD", t.outboundGuard()) || !take("OUTPUT", t.outboundGuard()) {
		return fmt.Errorf("%s cannot verify traffic guards for %s", t.binary(), t.name)
	}
	return nil
}

func (t table) attached(lines []string) bool {
	jump, guard := t.jump(), t.guard()
	found := false
	for _, line := range lines {
		rule := ruleArgs(line)
		switch {
		case slices.Equal(rule, jump):
			if found {
				return false
			}
			found = true
		case slices.Equal(rule, guard):
			return false
		case !found:
			// An earlier jump for a different interface cannot intercept
			// this tunnel. A trailing '+' is an xtables interface wildcard.
			if len(rule) < 2 || rule[0] != "-i" || rule[1] == t.name || strings.HasSuffix(rule[1], "+") {
				return false
			}
		}
	}
	return found
}

// Each batch targets a single table in one iptables-restore transaction.
type filterBatch struct {
	text strings.Builder
}

func newFilterBatch() *filterBatch {
	return newTableBatch("filter")
}

func newTableBatch(name string) *filterBatch {
	b := new(filterBatch)
	fmt.Fprintf(&b.text, "*%s\n", name)
	return b
}

func (b *filterBatch) rule(action, chain string, args ...string) {
	fmt.Fprintf(&b.text, "%s %s", action, chain)
	for _, arg := range args {
		b.text.WriteByte(' ')
		// Sanitized client comments can still contain spaces.
		if strings.ContainsRune(arg, ' ') {
			arg = strconv.Quote(arg)
		}
		b.text.WriteString(arg)
	}
	b.text.WriteByte('\n')
}

// Keep locally generated and forwarded traffic away from peers during a
// revocation. Put ingress first so no hook jump can bypass either direction.
func (t table) placeGuards(b *filterBatch, listing filterListing) {
	t.placeOutboundGuards(b, listing)
	for _, parent := range parents {
		guard := t.guard()
		for range countRule(listing.rules[parent], guard) {
			b.rule("-D", parent, guard...)
		}
		b.rule("-I", parent, guard...)
	}
}

func (t table) placeOutboundGuards(b *filterBatch, listing filterListing) {
	for _, parent := range []string{"OUTPUT", "FORWARD"} {
		guard := t.outboundGuard()
		for range countRule(listing.rules[parent], guard) {
			b.rule("-D", parent, guard...)
		}
		b.rule("-I", parent, guard...)
	}
}

func (b *filterBatch) removeJumps(t table, listing filterListing) {
	jump := t.jump()
	for _, parent := range parents {
		for range countRule(listing.rules[parent], jump) {
			b.rule("-D", parent, jump...)
		}
	}
}

func (b *filterBatch) restore(ctx context.Context, t table, options ...string) error {
	b.text.WriteString("COMMIT\n")
	_, err := command(ctx, t.binary()+"-restore", b.text.String(), append([]string{"--noflush"}, options...)...)
	return err
}

// BlockOwned closes an existing generation's filter without a link lookup.
// Each transaction must find both its private reference and its attachment
// to INPUT and FORWARD before changing which packets can pass.
func BlockOwned(session, cleanupCtx context.Context, name string, ipv6 bool, id uint64) error {
	if id == 0 {
		return errors.New("cannot block an unidentified firewall generation")
	}
	var err error
	families := tables(name, ipv6)
	for i, t := range families {
		batch := newFilterBatch()
		chain, owner := t.chain(), anchor(id)
		batch.rule("-D", owner, "-j", chain)
		batch.rule("-A", owner, "-j", chain)
		batch.rule("-F", chain)
		batch.rule("-A", chain, "-j", "DROP")
		for _, parent := range parents {
			batch.rule("-D", parent, t.jump()...)
			batch.rule("-I", parent, t.jump()...)
		}
		// A stuck helper for one family must leave time to block the other.
		graceCtx, release := shutdown.Share(session, cleanupCtx, len(families)-i)
		familyCtx, cancel := context.WithTimeout(graceCtx, 5*time.Second)
		// Reserve time for the ownership-checked restore. Even if listing
		// fails, blocking takes precedence over deduplicating old guards.
		readCtx, finish := shutdown.Share(session, familyCtx, 2)
		listing, readErr := t.list(readCtx)
		finish()
		t.placeOutboundGuards(batch, listing)
		err = errors.Join(err, readErr, batch.restore(familyCtx, t))
		cancel()
		release()
	}
	return err
}

// Apply replaces the rules behind previously installed guards. Both families
// must have complete chains and jumps before either family releases traffic.
func Apply(ctx context.Context, name string, ipv6 bool, id uint64, cfg *Config) error {
	if err := ApplyGuarded(ctx, name, ipv6, id, cfg); err != nil {
		return err
	}
	if err := removeGuards(ctx, tables(name, ipv6)); err != nil {
		return err
	}
	return checkPolicy(ctx, name, ipv6, id, cfg, false)
}

// ApplyGuarded installs both chains and leaves their DROP guards at the head
// of INPUT and FORWARD while startup runs and verifies a PostUp hook.
func ApplyGuarded(ctx context.Context, name string, ipv6 bool, id uint64, cfg *Config) error {
	if id == 0 {
		return errors.New("filtering requires a journaled chain owner")
	}
	for _, t := range tables(name, ipv6) {
		rules, err := cfg.rules(name, t.ipv6)
		if err != nil {
			return err
		}
		chain := t.chain()
		listing, err := t.list(ctx)
		if err != nil {
			return err
		}
		owned, err := t.checkOwnership(listing, id)
		if err != nil {
			return err
		}
		batch := newFilterBatch()
		owner := anchor(id)
		if owned {
			// Assert ownership inside the same transaction as the flush.
			batch.rule("-D", owner, "-j", chain)
			batch.rule("-F", chain)
		} else {
			batch.rule("-N", chain)
			batch.rule("-N", owner)
		}
		batch.rule("-A", owner, "-j", chain)
		t.placePolicy(batch, rules, listing)
		t.placeGuards(batch, listing)
		if err := batch.restore(ctx, t); err != nil {
			return err
		}
	}
	return checkPolicy(ctx, name, ipv6, id, cfg, true)
}

func (t table) placePolicy(batch *filterBatch, rules [][]string, listing filterListing) {
	for _, rule := range rules {
		batch.rule("-A", t.chain(), rule...)
	}
	batch.removeJumps(t, listing)
	for _, parent := range parents {
		batch.rule("-I", parent, t.jump()...)
	}
}

// ReleaseGuards removes only the temporary bidirectional drop rules.
// An unfiltered address change never owns a client chain.
func ReleaseGuards(ctx context.Context, name string, ipv6 bool) error {
	families := tables(name, ipv6)
	if err := removeGuards(ctx, families); err != nil {
		return err
	}
	for _, t := range families {
		listing, err := t.list(ctx)
		if err != nil {
			return err
		}
		for _, parent := range []string{"INPUT", "FORWARD", "OUTPUT"} {
			if countRule(listing.rules[parent], t.guard())+countRule(listing.rules[parent], t.outboundGuard()) != 0 {
				return fmt.Errorf("%s traffic guard for %s survived release", t.binary(), name)
			}
		}
	}
	return nil
}

func removeGuards(ctx context.Context, families []table) error {
	for _, t := range families {
		listing, err := t.list(ctx)
		if err != nil {
			return err
		}
		batch := newFilterBatch()
		for _, parent := range []string{"INPUT", "FORWARD", "OUTPUT"} {
			for _, guard := range [][]string{t.guard(), t.outboundGuard()} {
				for range countRule(listing.rules[parent], guard) {
					batch.rule("-D", parent, guard...)
				}
			}
		}
		if err := batch.restore(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

// Use the very same detachments in the pre-deletion dry run and cleanup.
func (t table) removalBatch(listing filterListing, id uint64) *filterBatch {
	batch := newFilterBatch()
	chain, owner := t.chain(), anchor(id)
	batch.removeJumps(t, listing)
	// A foreign reference causes deletion to fail. Roll back the flush
	// and detachments along with it so the referencing policy stays intact.
	batch.rule("-D", owner, "-j", chain)
	batch.rule("-X", owner)
	batch.rule("-F", chain)
	batch.rule("-X", chain)
	return batch
}

// iptables -S emits the built-in selectors before match extensions. Only
// a verified input selector can prove that a foreign rule excludes us.
func (t table) matchesInput(args []string) bool {
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "!", "-f":
		case "-s", "-d", "-o", "-p":
			i++ // Skip the selector value, even if it looks like an option.
		case "-i":
			pattern := args[i+1]
			matches := pattern == t.name || strings.HasSuffix(pattern, "+") && strings.HasPrefix(t.name, strings.TrimSuffix(pattern, "+"))
			return matches != (i > 0 && args[i-1] == "!")
		default:
			return true
		}
	}
	return true
}

// A host dispatcher may still reach an unverified chain. Follow both jumps
// and gotos, excluding only rules whose input selector rules out the tunnel.
func (t table) referencesTunnel(listing filterListing, parent string, seen map[string]bool) bool {
	if seen[parent] {
		return false
	}
	seen[parent] = true
	for _, rule := range listing.rules[parent] {
		args := ruleArgs(rule)
		if args == nil {
			// An unrecognized match cannot prove a trailing jump harmless.
			fields := strings.Fields(rule)
			if len(fields) >= 2 {
				args = fields[len(fields)-2:]
			}
		}
		// A jump to a user chain has no target options. Match arguments
		// can themselves be "-i" or "-j", including for unknown extensions.
		if len(args) < 2 || args[len(args)-2] != "-j" && args[len(args)-2] != "-g" {
			continue
		}
		target := args[len(args)-1]
		input := t.matchesInput(args[:len(args)-2])
		if input && target != "" && (target == t.chain() || t.referencesTunnel(listing, target, seen)) {
			return true
		}
	}
	return false
}

func Remove(ctx context.Context, name string, ipv6 bool, id uint64) error {
	if err := RemoveGuarded(ctx, name, ipv6, id); err != nil {
		return err
	}
	return removeGuards(ctx, tables(name, ipv6))
}

// RemoveGuarded removes the client policy without releasing any existing
// packet guards. A restoration can disable filtering before confirming grants.
func RemoveGuarded(ctx context.Context, name string, ipv6 bool, id uint64) error {
	for _, t := range tables(name, ipv6) {
		listing, err := t.list(ctx)
		if err != nil {
			return err
		}
		if !t.ownsChain(listing, id) {
			if id == 0 && listing.declared[t.chain()] {
				return fmt.Errorf("inspect and remove the legacy %s chain %s before retrying cleanup: the old journal cannot verify its owner", t.binary(), t.chain())
			}
			seen := make(map[string]bool)
			for _, parent := range parents {
				if t.referencesTunnel(listing, parent, seen) {
					return fmt.Errorf("inspect the %s jump from %s to %s before retrying cleanup: chain ownership cannot be verified", t.binary(), parent, t.chain())
				}
			}
			continue
		}
		batch := t.removalBatch(listing, id)
		if err := batch.restore(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

var probeName = regexp.MustCompile("^WG_CT_[A-Z2-7]{16}$")

func replyMatch() []string {
	return []string{"-m", "conntrack", "--ctstate", "ESTABLISHED", "--ctdir", "REPLY", "-j", "ACCEPT"}
}

// Recover only the recorded random chain. Delete the exact match and the
// chain together so an operator's new rule or reference cancels both.
func RecoverReply(ctx context.Context, family, chain string) error {
	if !probeName.MatchString(chain) || (family != "IPv4" && family != "IPv6") {
		return errors.New("invalid routed reply cleanup record")
	}
	t := table{ipv6: family == "IPv6"}
	listing, err := t.list(ctx)
	if err != nil || !listing.declared[chain] {
		return err
	}
	batch := newFilterBatch()
	if len(listing.rules[chain]) > 0 {
		batch.rule("-D", chain, replyMatch()...)
	}
	batch.rule("-X", chain)
	return batch.restore(ctx, t)
}

// Record the exact cleanup obligation before creating the chain. Even a
// disconnect followed by a failed journal write must leave a retry possible.
func CheckReply(ctx, cleanupCtx context.Context, family string, record func(string) error) error {
	if family != "IPv4" && family != "IPv6" {
		return fmt.Errorf("invalid routed reply family %q", family)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	t := table{ipv6: family == "IPv6"}
	chain := "WG_CT_" + rand.Text()[:16]
	listing, err := t.list(ctx)
	if err != nil {
		return err
	}
	if listing.declared[chain] {
		return fmt.Errorf("probe chain %s is already in use", chain)
	}
	if err := record(chain); err != nil {
		return err
	}
	withContextError := func(ctx context.Context, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			return errors.Join(err, ctxErr)
		}
		return err
	}
	runCleanup := func(parent context.Context, remove func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		err := remove(ctx)
		// iptables exit 4 includes transient xtables lock contention. Retry
		// only the chain we created, inside the original cleanup deadline.
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 4 && ctx.Err() == nil {
			err = remove(ctx)
		}
		return withContextError(ctx, err)
	}
	cleanup := func(remove func(context.Context) error) error {
		if ctx.Err() == nil {
			if err := runCleanup(ctx, remove); err == nil || ctx.Err() == nil {
				return err
			}
		}
		return runCleanup(cleanupCtx, remove)
	}
	if _, err := t.run(ctx, "-N", chain); err != nil {
		// An interrupted command may already have created the empty chain. -X
		// only removes an empty, unreferenced chain. Leave a reported name
		// collision alone.
		exit, exited := errors.AsType[*exec.ExitError](err)
		if (exited && exit.ExitCode() == -1) || errors.Is(err, ctx.Err()) || errors.Is(err, exec.ErrWaitDelay) {
			deleteErr := cleanup(func(ctx context.Context) error {
				listing, err := t.list(ctx)
				if err != nil || !listing.declared[chain] {
					return err
				}
				_, err = t.run(ctx, "-X", chain)
				return err
			})
			if deleteErr != nil {
				return withContextError(ctx, errors.Join(err, deleteErr))
			}
		}
		return withContextError(ctx, errors.Join(err, record("")))
	}
	_, matchErr := t.run(ctx, append([]string{"-A", chain}, replyMatch()...)...)
	deleteErr := cleanup(func(ctx context.Context) error { return RecoverReply(ctx, family, chain) })
	if deleteErr == nil {
		deleteErr = record("")
	}
	if err := withContextError(ctx, errors.Join(matchErr, deleteErr)); err != nil {
		return fmt.Errorf("could not verify %s conntrack support with %s: %w", family, t.binary(), err)
	}
	return nil
}
