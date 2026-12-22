package network

import (
	"context"
	"errors"
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (m *Manager) recoverReplyProbe(ctx context.Context) (string, error) {
	ns, err := networkNamespace()
	if err != nil {
		return "", err
	}
	pending, err := m.owner.PendingProbe(ns)
	if err != nil || pending == nil {
		return ns, err
	}
	if err := firewall.RecoverReply(ctx, pending.Family, pending.Chain); err != nil {
		return "", fmt.Errorf("recover %s probe %s: %w", pending.Family, pending.Chain, err)
	}
	return ns, m.owner.SaveProbe(ns, nil)
}

func (m *Manager) checkReplies(ctx context.Context, filtering, ipv6 bool) error {
	families := firewall.ReplyFamilies(filtering, ipv6)
	if len(families) == 0 {
		return nil
	}
	if _, err := m.owner.Claim(); err != nil {
		return err
	}
	ns, err := m.recoverReplyProbe(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRoutedReply, err)
	}
	for _, family := range families {
		err := firewall.CheckReply(ctx, m.cleanupContext, family, func(chain string) error {
			if chain == "" {
				return m.owner.SaveProbe(ns, nil)
			}
			return m.owner.SaveProbe(ns, &state.ReplyProbe{Family: family, Chain: chain})
		})
		if err != nil {
			return fmt.Errorf("%w: could not verify %s conntrack support: %w", ErrRoutedReply, family, err)
		}
	}
	return nil
}

func (a *admission) servingGuards() error {
	r := a.old
	if r.Phase != state.HookReady || !r.Filtering {
		return nil
	}
	// The serving filter must be guarded before PreDown can run.
	if err := firewall.Check(a.ctx, r.Name, !r.Env.DisableIPv6, r.FilterID); err != nil {
		return proposalBlocker(err)
	}
	return proposalBlocker(firewall.CheckRules(a.ctx, r.Name, !r.Env.DisableIPv6, nil))
}

// PreDown can release operator references. PostDown runs too late.
func (a *admission) filterRemoval() error {
	r := a.old
	if !r.Filtering {
		return nil
	}
	return proposalBlocker(firewall.CheckRemoval(a.ctx, r.Name, !r.Env.DisableIPv6, r.FilterID))
}

func (p startPlan) checkStartFirewall(ctx context.Context, name string, filterID uint64) error {
	s := p.next
	if *s.Firewall.Enabled {
		if err := firewall.Check(ctx, name, !s.DisableIPv6, filterID); err != nil {
			return err
		}
	} else if !p.needsGrantGuard() {
		return nil
	}
	if s.Hooks.PostUp != "" {
		return firewall.CheckPostUpGuard(ctx, name, !s.DisableIPv6, p.needsGrantGuard(), filterID)
	}
	return nil
}

// Renumbering needs a commit. Restoration needs a post-hook refresh.
// Keep both directions closed until the caller confirms current grants.
func (p startPlan) needsGrantGuard() bool {
	return (p.addressPlan != "" || p.restoring) && len(p.next.peers) != 0
}

func (a *admission) guards() error {
	s, old := a.next, a.old
	if !*s.Firewall.Enabled && !a.needsGrantGuard() {
		return nil
	}
	var id uint64
	if old != nil {
		id = old.FilterID
	}
	if err := a.checkStartFirewall(a.ctx, a.name, id); err != nil {
		return proposalBlocker(err)
	}
	return proposalBlocker(firewall.CheckRules(a.ctx, a.name, !s.DisableIPv6, nil))
}

func (x *startup) guards() error {
	return x.checkStartFirewall(x.ctx, x.name, x.record.FilterID)
}

// The first client policy is installed after PreUp and before PostUp.
func (a *admission) clientRules() error {
	if err := a.m.checkReplies(a.ctx, *a.next.Firewall.Enabled, !a.next.DisableIPv6); err != nil {
		return proposalBlocker(err)
	}
	if !*a.next.Firewall.Enabled {
		return nil
	}
	return proposalBlocker(firewall.CheckRules(a.ctx, a.name, !a.next.DisableIPv6, a.next.Firewall))
}

// Both PreUp and PostUp can change the extensions available at installation time.
func (x *startup) clientRules() error {
	return x.m.checkReplies(x.ctx, x.record.Filtering, !x.next.DisableIPv6)
}

func (x *startup) guardStartingLink() error {
	if !x.record.Filtering && !x.record.GrantGuard {
		return nil
	}
	return x.m.guardRecordedLink(x.ctx, x.record)
}

// PostUp can replace the link or reassign a source prefix or preshared key.
// Keep packet guards in place until the saved grants have been verified.
func (x *startup) checkPostUpSources() error {
	if err := x.guardStartingLink(); err != nil || !x.record.Filtering {
		return err
	}
	verified, err := vpn.VerifiedSources(x.ctx, x.m, x.name, x.next.peers)
	if err != nil {
		return err
	}
	if _, reduced := verifiedClients(x.next.Firewall.Clients, verified); reduced {
		return errors.New("PostUp changed WireGuard source ownership required by the saved firewall policy")
	}
	return x.clientRules()
}

func releasePostUpGuard(ctx context.Context, journal *state.HookJournal, record *state.HookRecord) error {
	if !record.PostUpGuard {
		return nil
	}
	if err := firewall.RemovePostUpGuard(ctx, record.Name, !record.Env.DisableIPv6, record.GrantGuard, record.FilterID); err != nil {
		return err
	}
	record.PostUpGuard = false
	return journal.Save(record, record.Phase)
}

func (x *startup) installFilter() error {
	r, s := x.record, x.next
	if !r.Filtering && !r.GrantGuard {
		return nil
	}
	apply := firewall.Apply
	if r.GrantGuard {
		apply = firewall.ApplyGuarded
	}
	if s.Hooks.PostUp != "" && !r.PostUpGuard {
		// A hook can prepend ACCEPT rules ahead of INPUT and FORWARD.
		// Keep an earlier drop until its changes have been reconciled.
		err := firewall.InstallPostUpGuard(x.ctx, x.name, !s.DisableIPv6, r.GrantGuard, r.FilterID, func() error {
			r.PostUpGuard = true
			return x.journal.Save(r, r.Phase)
		})
		if err != nil {
			return err
		}
		apply = firewall.ApplyGuarded
	}
	if !r.Filtering {
		return x.guardStartingLink()
	}
	return apply(x.ctx, x.name, !s.DisableIPv6, r.FilterID, s.Firewall)
}

func (x *teardown) removeFilter() error {
	m, r := x.m, x.record
	if !r.Filtering && !r.GrantGuard {
		return nil
	}
	if err := m.checkLinkGone(r.Name, "firewall cleanup"); err != nil {
		return err
	}
	if err := releasePostUpGuard(m.cleanupContext, x.journal, r); err != nil {
		return err
	}
	if r.Filtering {
		if err := firewall.Remove(m.cleanupContext, r.Name, !r.Env.DisableIPv6, r.FilterID); err != nil {
			return err
		}
	} else if err := firewall.ReleaseGuards(m.cleanupContext, r.Name, !r.Env.DisableIPv6); err != nil {
		return err
	}
	r.Filtering, r.GrantGuard = false, false
	return x.journal.Save(r, r.Phase)
}
