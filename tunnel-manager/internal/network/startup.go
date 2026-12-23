package network

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/netip"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (m *Manager) lifetime(name string) context.Context {
	if p := m.generation(name).runtime.daemon; p != nil {
		return p.Lifetime()
	}
	return context.Background()
}

func (s Startup) startPlan(name string) (*startPlan, error) {
	next, err := s.startConfig(name)
	if err != nil {
		return nil, err
	}
	routes, err := next.routePlan()
	if err != nil {
		return nil, err
	}
	plan := proposalPlan(next, routes, s)
	return &plan, nil
}

// A startup owns all transient resources between create and publication.
// The journal owns recovery across process death. It is released before
// cleanup reopens it, including on an error after a hook has run.
type startup struct {
	startPlan
	m               *Manager
	name, kind      string
	ctx             context.Context
	cancel          context.CancelFunc
	journal         *state.HookJournal
	record          *state.HookRecord
	selection       *state.LearnedSelection
	preUpMark       uint32
	deferred        []netip.Prefix
	finishBroadcast func()
	pendingRoutes   error
	autoMTU         *mtuInputs
	mtuBeforeHook   int
	link            *Status
}

func (m *Manager) executeStart(name, kind string, plan startPlan) (*Status, error) {
	x := startup{m: m, name: name, kind: kind, startPlan: plan}
	return x.execute(lifecycleSteps())
}

func (x *startup) execute(steps lifecyclePlan) (_ *Status, err error) {
	defer func() {
		if x.finishBroadcast != nil {
			x.finishBroadcast()
		}
		if x.journal != nil {
			x.journal.Release()
		}
		if x.cancel != nil {
			x.cancel()
			if err != nil {
				err = errors.Join(err, x.m.Stop(x.name))
			}
		}
	}()
	for _, step := range steps {
		if step.up != nil {
			if err := step.start(x); err != nil {
				return nil, err
			}
		}
	}
	return x.link, nil
}

// A down hook can change the directory entry. Check again at export.
func (a *admission) export() error {
	if err := a.m.owner.CheckConfigTarget(a.name); err != nil {
		return prerequisiteFailure{cause: err, shared: true}
	}
	if a.next.Hooks != (hooks.Commands{}) {
		if err := a.m.owner.CheckHookConfigTarget(a.name); err != nil {
			return prerequisiteFailure{cause: err, shared: true}
		}
	}
	return nil
}

func (x *startup) export() error {
	s := x.next
	if s.Hooks != (hooks.Commands{}) {
		if err := x.journal.WriteHookConfig(x.name, s.startupConfig); err != nil {
			return err
		}
	}
	if x.addressPlan != "" {
		// Only hooks may see a proposal until SQLite commits it.
		return x.m.owner.CheckConfigTarget(x.name)
	}
	return x.m.owner.WriteConfig(x.name, s.publicConfig)
}

func (x *startup) restoreEndpoints() error {
	m, name, s := x.m, x.name, x.next
	namespace, err := networkNamespace()
	if err != nil {
		return err
	}
	record := &state.HookRecord{
		// PostUp can add peers even if the initial set was empty. Down
		// hooks need verified grants independently of the packet guards.
		Unpublished: true,
		GrantGuard:  x.needsGrantGuard(),
		Name:        name,
		Index:       m.generation(name).link.index,
		LinkGroup:   m.generation(name).link.group,
		Namespace:   namespace,
		Env: hooks.Environment{
			Table:       s.RoutingTable,
			MTU:         s.MTU,
			Amnezia:     x.kind == vpn.AmneziaWG,
			DisableIPv6: s.DisableIPv6,
		},
		Filtering: *s.Firewall.Enabled,
		PreDown:   s.Hooks.PreDown,
		PostDown:  s.Hooks.PostDown,
	}

	if record.Filtering || record.GrantGuard && s.Hooks.PostUp != "" {
		record.FilterID = rand.Uint64() | 1
	}

	x.record = record
	return x.selectLearned()
}

// Each up hook can repair or move a snapshot. Keep the selection used for
// route checks until the next hook or publication, including empty starts.
func (x *startup) selectLearned() error {
	selected, err := x.journal.SelectLearned(x.name, x.record.Namespace)
	if err != nil {
		return err
	}
	x.selection = selected
	x.routes.rememberSnapshot(selected.Peers)
	x.m.generation(x.name).link.learned = x.routes.learned
	return nil
}

func (x *startup) preUp() error {
	s := x.next
	if err := x.journal.Save(x.record, state.HookStarting); err != nil {
		return err
	}

	if err := x.guardStartingLink(); err != nil {
		return err
	}
	if s.Hooks.PreUp == "" {
		return nil
	}
	if err := x.m.journalHook(x.ctx, x.journal, x.record, state.HookPreUp, s.Hooks.PreUp); err != nil {
		return err
	}
	if err := x.ctx.Err(); err != nil {
		return err
	}
	if err := x.guardStartingLink(); err != nil {
		return err
	}
	// Restart preflight can reuse the mark supplied by an identical PreUp.
	stats, err := x.m.deviceStats(x.name)
	if err != nil {
		return err
	}
	x.preUpMark = uint32(stats.FirewallMark)
	return x.selectLearned()
}

func (x *startup) installRoutes() error {
	routes, s := x.routes, x.next
	beforePostUp := *routes
	if s.Hooks.PostUp != "" {
		// An existing tunnel route can carry traffic while PostUp installs a
		// more specific route. Reconcile all explicit sites after the hook.
		beforePostUp.explicitSites = nil
	}
	var err error
	x.pendingRoutes, err = x.startRoutes(&beforePostUp)
	if err != nil {
		return err
	}
	// Endpoint MTU detection uses the routes and socket mark installed above.
	x.autoMTU, err = x.m.configureMTU(x.ctx, x.name, s.MTU, s.DisableIPv6, nil)
	return err
}

// Capture automatic MTU before the hook so a deliberate override survives.
// A successful PostUp arms both down hooks before final verification.
func (x *startup) postUp() error {
	if err := x.installFilter(); err != nil {
		return err
	}
	if x.next.Hooks.PostUp == "" {
		return x.m.generation(x.name).checkpointOutcome(x.record, state.HookReady, x.journal.Save)
	}
	if x.record.Env.MTU == 0 {
		link, err := x.m.activeLink(x.name)
		if err != nil {
			return err
		}
		x.mtuBeforeHook = link.MTU
	}
	return x.m.journalHook(x.m.lifetime(x.name), x.journal, x.record, state.HookPostUp, x.next.Hooks.PostUp)
}

func (x *startup) verify() error {
	postUp := x.next.Hooks.PostUp != ""
	if !postUp && len(x.next.peers) == 0 {
		return nil
	}
	if postUp {
		if err := x.checkPostUpSources(); err != nil {
			return err
		}
		// A peer may have roamed before the hook and fallen silent since.
		x.routes.learned = x.m.generation(x.name).link.learned
		if err := x.selectLearned(); err != nil {
			return err
		}
	}
	// Verify the same observation that will drive pool and route writes.
	device, err := x.m.routingStats(x.m.sessionContext, x.name)
	if err != nil {
		return err
	}
	if postUp {
		if err := x.verifyListener(device); err != nil {
			return err
		}
		if err := x.verifyGateway(device); err != nil {
			return err
		}
	}
	if err := x.reconcileRoutes(device); err != nil || !postUp {
		return err
	}
	if x.next.MTU != 0 {
		err = x.m.SetMTU(x.name, x.next.MTU)
	} else {
		// A site conflict can be retried on a serving link. An unusable
		// transport path must fail activation before address publication.
		x.autoMTU, err = x.m.refreshPostUpMTU(x.ctx, x.name, x.next.DisableIPv6, x.mtuBeforeHook)
	}
	if err != nil {
		return err
	}
	return x.installFilter()
}

func (x *startup) publish() error {
	s := x.next
	g := x.m.generation(x.name)
	g.runtime.record = x.record
	link, err := x.m.activeLink(x.name)
	if err != nil {
		return err
	}
	link.PendingRoutes = x.pendingRoutes
	base := configuredTunnel{
		kind:       x.kind,
		network:    s.Network,
		addresses:  s.addresses,
		table:      x.routes.table,
		port:       s.Device.ListenPort,
		keyDigest:  s.keyDigest(),
		amnezia:    s.Device.Amnezia,
		mtu:        s.MTU,
		autoMTU:    x.autoMTU,
		defaults:   x.routes.defaults,
		preUpMark:  x.preUpMark,
		armedHooks: s.Hooks,
	}
	if s.Hooks.PreUp != "" {
		base.preUpDigest = s.preUpDigest()
	}
	// Route verification already saved the nonempty observation. Retire
	// stale hints here even when there were no peers to verify.
	if len(g.link.savedLearned) == 0 {
		if err := x.saveLearned(nil); err != nil {
			return err
		}
	}
	// Renumbering keeps its proposal until the publication checkpoint.
	if x.addressPlan == "" && s.Hooks != (hooks.Commands{}) && !x.record.HasDownHooks() {
		if err := x.journal.ClearDownConfig(x.name); err != nil {
			return err
		}
	}
	// A hook can invalidate the gateways or grants. Verify both before
	// releasing the raw guard, even when no allocation needs publication.
	if err := x.checkGrants(); err != nil {
		return err
	}
	if err := x.confirmActivation(); err != nil {
		return err
	}
	ctx, cancel := grantContext(x.ctx, x.next.grantDeadline())
	defer cancel()
	if err := releasePostUpGuard(ctx, x.journal, x.record); err != nil {
		return err
	}
	if err := x.checkGrants(); err != nil {
		return err
	}
	if x.addressPlan != "" {
		g.runtime.pendingExport = s.publicConfig
	}
	link.AddressPlan = x.record.AddressPlan
	g.base, g.restore = base, nil
	g.runtime.pendingRoutes = x.pendingRoutes != nil
	// Even an empty restoration needs the post-hook grant snapshot.
	x.m.setReady(x.name, !x.restoring)
	x.link = link
	return nil
}
