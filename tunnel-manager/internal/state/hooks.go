package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
)

// HookPhase is persisted before a transition so recovery can avoid replaying commands.
type HookPhase string

const (
	HookCreating  HookPhase = "creating"
	HookStarting  HookPhase = "starting"
	HookPreUp     HookPhase = "PreUp"
	HookPreUpDone HookPhase = "pre-up-done"
	HookPostUp    HookPhase = "PostUp"
	HookReady     HookPhase = "ready"
	HookPreDown   HookPhase = "PreDown"
	HookDeleting  HookPhase = "deleting"
	HookPostDown  HookPhase = "PostDown"
	HookHeld      HookPhase = "held"
)

type HookRecord struct {
	Name string `json:"name"`
	// Withdraw provisional grants before down hooks until publication or
	// a post-restoration grant refresh confirms them.
	Unpublished bool `json:"unpublished,omitempty"`
	// Written only after the replacement has finished startup. HookReady
	// alone means PostUp completed and the down hooks are armed.
	AddressPlan    string         `json:"addressPlan,omitempty"`
	AddressProof   string         `json:"addressProof,omitempty"`
	GrantsExpireAt int64          `json:"grantsExpireAt,omitempty"`
	Gateways       []netip.Prefix `json:"gateways,omitempty"`
	// PreDown may unlink its input before PostDown is retried.
	PrivateDownConfig bool `json:"privateDownConfig,omitempty"`

	Owner       string            `json:"owner"`
	Index       int               `json:"index"`
	LinkGroup   uint32            `json:"linkGroup,omitempty"`
	Namespace   string            `json:"namespace"`
	Filtering   bool              `json:"filtering,omitempty"`
	FilterID    uint64            `json:"filterId,omitempty,string"`
	GrantGuard  bool              `json:"grantGuard,omitempty"`
	PostUpGuard bool              `json:"postUpGuard,omitempty"`
	Gateway     *policy.Gateway   `json:"gateway,omitempty"`
	Phase       HookPhase         `json:"phase"`
	Failed      string            `json:"failed,omitempty"`
	PreDown     string            `json:"preDown"`
	PostDown    string            `json:"postDown"`
	Env         hooks.Environment `json:"environment"`
}

// HasDownHooks reports whether a generation has a command to run during teardown.
func (r *HookRecord) HasDownHooks() bool {
	return r != nil && (r.PreDown != "" || r.PostDown != "")
}

const hookPrefix = "go-hooks-"

type HookJournal struct {
	*os.File
	path  string
	owner string
}

func (j *HookJournal) Sync() error { return syncFile(j.File) }

// Release unpins the journal directory after a lifecycle operation.
func (j *HookJournal) Release() { closeDirectory(j.File) }

func closeDirectory(dir io.Closer) {
	if err := dir.Close(); err != nil {
		slog.Warn("close state directory", "error", err)
	}
}

func (o *Owner) OpenHookJournal(ctx context.Context) (*HookJournal, error) {
	return o.OpenRecoveryJournal(ctx, false)
}

func (o *Owner) openJournal() (*HookJournal, error) {
	if !o.Held() {
		return nil, errors.New("reading hook state requires the volume lease")
	}
	// Pin the private directory while operating on its entries.
	d, err := openPrivate(filepath.Join(o.Dir, stateDir), true)
	if err != nil {
		return nil, err
	}
	return &HookJournal{File: d, path: fdPath(d), owner: o.id}, nil
}

// InterruptedPreDown reads only the identities needed to contain a serving
// link. It cannot acknowledge a hook group or advance any journal phase.
func (o *Owner) InterruptedPreDown() ([]*HookRecord, error) {
	j, err := o.openJournal()
	if err != nil {
		return nil, err
	}
	defer j.Release()
	names, err := j.Names()
	if err != nil {
		return nil, err
	}
	var records []*HookRecord
	for _, name := range names {
		r, err := j.Read(name)
		if err != nil {
			return records, err
		}
		if r != nil && r.Phase == HookPreDown {
			records = append(records, r)
		}
	}
	return records, nil
}

func (o *Owner) OpenRecoveryJournal(ctx context.Context, acknowledge bool) (*HookJournal, error) {
	j, err := o.openJournal()
	if err != nil {
		return nil, err
	}
	// A previous manager can die while its supervisor is reaping the hook.
	if err := hooks.WaitForHook(ctx, j.File, acknowledge); err != nil {
		return nil, errors.Join(err, j.Close())
	}
	return j, nil
}

func openPrivate(path string, directory bool) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|ownerOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	if err := checkHookFile(f, directory); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

// The previous Node manager used one volume-wide marker. An empty marker
// means it cleared the failure by truncating the file instead of unlinking it.
const legacyHookMarker = "failed-post-up"

var rollbackGeneration = regexp.MustCompile(`^wg-easy-[\da-f-]{36}$`)

func failedDownHook(hook string) bool {
	return hook == "PreDown" || hook == "PostDown" || hook == "PreDown and PostDown"
}

// RollbackMarker is one observation of the previous manager's hold.
// An invalid payload can block recovery but never identifies a generation.
type RollbackMarker struct {
	invalid    string
	Name       string `json:"name"`
	Generation string `json:"generation"`
	DownHook   string `json:"failedDownHook,omitempty"`
	Retired    bool   `json:"retired,omitempty"` // The Node manager still treats this as a hold.
}

// The Node manager removed its per-interface JSON file only after teardown.
// Its policy tags and link ownership cannot be inferred from a Go journal.
func readJournalEntries(dir *os.File) ([]fs.DirEntry, error) {
	path := fdPath(dir)
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() {
			continue
		}
		file, err := openPrivate(filepath.Join(path, entry.Name()), false)
		if err != nil {
			return nil, err
		}
		var record struct {
			Version int
			Name    string
		}
		err = json.NewDecoder(file).Decode(&record)
		if err := errors.Join(err, file.Close()); err != nil {
			return nil, fmt.Errorf("read previous tunnel record %s: %w", entry.Name(), err)
		}
		if record.Version == 1 && record.Name == name {
			return nil, fmt.Errorf("unfinished Node tunnel teardown for %s: use the previous development image in its original network namespace to finish cleanup before upgrading", name)
		}
	}
	return entries, nil
}

const rollbackMarkerLimit = 4096

// A missing or truncated marker is clear. Any other unreadable payload
// requires inspection and cannot authorize cleanup of a Go generation.
func (j *HookJournal) readRollbackMarker() (*RollbackMarker, error) {
	file, err := openPrivate(filepath.Join(j.path, legacyHookMarker), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, rollbackMarkerLimit+1))
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	var marker RollbackMarker
	if len(data) > rollbackMarkerLimit || json.Unmarshal(data, &marker) != nil ||
		marker.Name == "" || !rollbackGeneration.MatchString(marker.Generation) ||
		marker.DownHook != "" && !failedDownHook(marker.DownHook) {
		return &RollbackMarker{invalid: string(data)}, nil
	}
	return &marker, nil
}

// SameHold cannot acknowledge an oversized marker across teardown. A hook
// could have changed the file beyond the bytes we read.
func (marker *RollbackMarker) SameHold(previous *RollbackMarker) bool {
	return previous != nil && len(marker.invalid) <= rollbackMarkerLimit && *marker == *previous
}

// PendingRollback returns nil for a cleared hold or a verified archive.
// An archive still protects rollback to Node while a new Go tunnel serves.
func (j *HookJournal) PendingRollback() (*RollbackMarker, error) {
	marker, err := j.readRollbackMarker()
	if err != nil {
		return nil, err
	}
	if marker == nil {
		_, err := j.restoreRetiredMarker()
		return nil, err
	}
	if marker.Retired {
		r, err := j.readRecord("retired-"+marker.Generation, "")
		if err != nil {
			return nil, err
		}
		if r != nil && marker.Name == r.Name && marker.Generation == r.generation() {
			return nil, nil
		}
		// After the operator removes the archive, Restart Interface
		// can acknowledge its remaining rollback marker.
	}
	return marker, nil
}

func (j *HookJournal) ClearLegacyHook() error {
	if restored, err := j.restoreRetiredMarker(); restored || err != nil {
		return err
	}
	return removeAndSync(j.File, legacyHookMarker)
}

func (j *HookJournal) restoreRetiredMarker() (bool, error) {
	// A Go generation may finish while another generation's resources in a
	// different namespace are still awaiting operator cleanup. Restore its
	// rollback hold atomically in place of the completed generation's marker.
	entries, err := os.ReadDir(j.path)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "retired-wg-easy-") || strings.HasSuffix(name, ".conf") {
			continue
		}
		r, err := j.readRecord(name, "")
		if err != nil {
			return false, err
		}
		if r == nil {
			continue
		}
		if name != "retired-"+r.generation() {
			return false, fmt.Errorf("invalid retired generation in %s", name)
		}
		return true, j.writeRollbackMarker(r, true)
	}
	return false, nil
}

func (r *HookRecord) generation() string {
	id := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%s/%d/%d", r.Owner, r.Namespace, r.Name, r.Index, r.LinkGroup))
	return fmt.Sprintf("wg-easy-%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:16])
}

// Matches permits only the active generation to complete teardown.
func (marker *RollbackMarker) Matches(r *HookRecord) bool {
	return marker != nil && !marker.Retired && marker.Name == r.Name && marker.Generation == r.generation()
}

// A down hook may have changed the marker since recovery inspected it.
func (j *HookJournal) ClearOwnedRollback(r *HookRecord) error {
	marker, err := j.readRollbackMarker()
	if err != nil || !marker.Matches(r) {
		return err
	}
	return j.ClearLegacyHook()
}

// Keep the previous Node manager's volume-wide inspection hold on rollback.
func (j *HookJournal) MarkLegacyHook(r *HookRecord) error {
	marker, err := j.PendingRollback()
	if err != nil || marker != nil && !marker.Matches(r) {
		return err
	}
	return j.writeRollbackMarker(r, false)
}

func (j *HookJournal) writeRollbackMarker(r *HookRecord, retired bool) error {
	marker := RollbackMarker{Name: r.Name, Generation: r.generation(), Retired: retired}
	if hook := strings.ReplaceAll(r.Failed, " outcome unknown", ""); failedDownHook(hook) {
		marker.DownHook = hook
	}
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	return writeAtomic(j.File, j.owner, legacyHookMarker, io.NopCloser(bytes.NewReader(data)))
}

func (j *HookJournal) Names() ([]string, error) {
	entries, err := os.ReadDir(j.path)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if name, ok := strings.CutPrefix(entry.Name(), hookPrefix); ok {
			names = append(names, name)
		}
	}
	return names, nil
}

// CompletedTeardown reports whether the journal is clear or contains only
// a completed teardown held for inspection. In the latter case the caller
// must still check the recorded name, namespace and index.
func (j *HookJournal) CompletedTeardown() (*HookRecord, bool) {
	entries, err := readJournalEntries(j.File)
	if err != nil {
		return nil, false
	}
	var held *HookRecord
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "retired-wg-easy-") {
			return nil, false
		}
		name, ok := strings.CutPrefix(entry.Name(), hookPrefix)
		if !ok {
			continue
		}
		if held != nil {
			return nil, false
		}
		held, err = j.Read(name)
		if err != nil || held == nil || held.Phase != HookHeld || held.Filtering || held.PostUpGuard || held.GrantGuard || held.Gateway != nil {
			return nil, false
		}
	}
	marker, err := j.readRollbackMarker()
	if held == nil {
		return nil, err == nil && marker == nil
	}
	return held, err == nil && marker.Matches(held)
}

func (j *HookJournal) Read(name string) (*HookRecord, error) {
	return j.readRecord(hookPrefix+name, name)
}

func (j *HookJournal) readRecord(filename, name string) (*HookRecord, error) {
	f, err := openPrivate(filepath.Join(j.path, filename), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r HookRecord
	data, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("decode hook record %s: %w", filename, err)
	}
	if name == "" {
		name = r.Name
	}
	if err := r.validate(name, j.owner); err != nil {
		return nil, err
	}
	return &r, nil
}

// Earlier development builds used alternate names for ownership, allowed
// wildcard interface names and recorded different firewall cleanup rules.
func (r *HookRecord) draft() bool {
	if r.LinkGroup == 0 || strings.HasSuffix(r.Name, "+") || (r.Filtering || r.PostUpGuard) && r.FilterID == 0 {
		return true
	}
	if r.Gateway != nil {
		for _, rule := range r.Gateway.Filters {
			if rule.Kind == "restore-mark" {
				return true
			}
		}
	}
	return false
}

func (r *HookRecord) validate(name, owner string) error {
	if r.Name != name || r.Owner != owner || r.Namespace == "" {
		return fmt.Errorf("invalid hook record for %s", name)
	}
	if r.draft() {
		return fmt.Errorf("unsupported draft tunnel journal for %s: finish cleanup with the originating build in its original network namespace before upgrading", name)
	}
	if r.Phase == HookCreating {
		// The kernel chooses the index when the link is created. This intent
		// can only authorize removal of a link with the recorded group.
		if r.Index != 0 || r.Filtering || r.FilterID != 0 || r.PostUpGuard || r.GrantGuard ||
			r.Gateway != nil || r.HasDownHooks() || r.Failed != "" {
			return fmt.Errorf("invalid link creation record for %s", name)
		}
		return nil
	}
	if r.Index <= 0 {
		return fmt.Errorf("invalid hook record for %s", name)
	}
	switch r.Phase {
	case HookStarting, HookPreUp, HookPreUpDone, HookPostUp, HookReady, HookPreDown, HookDeleting, HookPostDown:
	case HookHeld:
		if r.Failed == "" || r.HasDownHooks() {
			return fmt.Errorf("invalid held hook record for %s", name)
		}
	default:
		return fmt.Errorf("invalid hook phase %q for %s", r.Phase, name)
	}
	return nil
}

func (j *HookJournal) Save(r *HookRecord, phase HookPhase) error {
	next := *r
	next.Phase, next.Owner = phase, j.owner
	if err := next.validate(r.Name, j.owner); err != nil {
		return err
	}
	data, err := json.Marshal(&next)
	if err != nil {
		return err
	}
	if err := writeAtomic(j.File, j.owner, hookPrefix+r.Name, io.NopCloser(bytes.NewReader(data))); err != nil {
		return err
	}
	*r = next
	return nil
}

// ConfirmGrants stages the record before the last grant checks. The caller
// commits by returning the result of rename. A failed check or rename leaves
// the previous cleanup obligations intact. No fallible sync follows commit:
// after power loss the older entry can only add cleanup, never replay a proof.
func (j *HookJournal) ConfirmGrants(r *HookRecord, release bool, commit func(rename func() error) error) error {
	if commit == nil || r.Phase != HookReady || !(r.Unpublished || release && r.GrantGuard) || r.AddressPlan != "" || r.AddressProof != "" {
		return fmt.Errorf("expected pending grants without a startup proof for %s", r.Name)
	}
	if err := r.validate(r.Name, j.owner); err != nil {
		return err
	}
	next := *r
	next.Unpublished = false
	if release {
		next.GrantGuard = false
	}
	data, err := json.Marshal(&next)
	if err != nil {
		return err
	}
	if err := replaceAtomic(j.File, j.owner, hookPrefix+r.Name, io.NopCloser(bytes.NewReader(data)), commit); err != nil {
		return err
	}
	*r = next
	return nil
}

func (j *HookJournal) Remove(name string) error {
	if err := j.ClearDownConfig(name); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(j.path, hookPrefix+name)); err != nil {
		return err
	}
	return j.Sync()
}

// Keep the original teardown instructions when an operator retires a record
// outside its network namespace. A subsequent generation can reuse its name.
func (j *HookJournal) ArchiveTeardown(r *HookRecord) error {
	archive := "retired-" + r.generation()
	if saved, err := durableSnapshot(j.File, archive); saved || err != nil {
		return err
	}
	// Creation can precede the config file, and a held record has finished
	// its down hooks. Otherwise publish any remaining input before the journal.
	if r.Phase != HookCreating && r.Phase != HookHeld {
		saved, err := j.archiveConfig(r, archive+".conf")
		if err != nil {
			return err
		}
		if !saved {
			// A hook may already have removed CONFIG_FILE. Keep its original
			// instructions and make the absence explicit for the operator.
			data, err := json.Marshal(struct {
				*HookRecord
				ConfigMissing bool `json:"configMissing"`
			}{r, true})
			if err != nil {
				return err
			}
			return writeAtomic(j.File, j.owner, archive, io.NopCloser(bytes.NewReader(data)))
		}
	}
	f, err := openPrivate(filepath.Join(j.path, hookPrefix+r.Name), false)
	if err != nil {
		return err
	}
	return writeAtomic(j.File, j.owner, archive, f)
}

func (j *HookJournal) archiveConfig(r *HookRecord, archive string) (bool, error) {
	if saved, err := durableSnapshot(j.File, archive); saved || err != nil {
		return saved, err
	}
	f, err := j.openDownConfig(r)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, writeAtomic(j.File, j.owner, archive, f)
}
