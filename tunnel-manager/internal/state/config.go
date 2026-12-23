package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var ErrConfigBusy = errors.New("configuration file is busy")

// WriteConfig atomically publishes the rendered server file.
func (o *Owner) WriteConfig(name, contents string) error {
	if !o.Held() {
		return errors.New("writing a configuration file requires the volume lease")
	}
	dir, err := os.Open(o.Dir)
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	return o.configWriteError(name, writeAtomic(dir, o.id, name+".conf", io.NopCloser(strings.NewReader(contents))))
}

func (o *Owner) configWriteError(name string, err error) error {
	if errors.Is(err, syscall.EBUSY) {
		return fmt.Errorf("%w. Mount %s as a writable directory so wg-easy can replace %s.conf atomically: %w", ErrConfigBusy, o.Dir, name, err)
	}
	return err
}

const downConfigs = "down-configs"

// CheckHookConfigTarget checks the private directory and replacement
// without creating either. A missing directory needs a writable journal.
func (o *Owner) CheckHookConfigTarget(name string) error {
	j, err := o.openJournal()
	if err != nil {
		return err
	}
	defer j.Release()
	dir, err := openPrivate(filepath.Join(j.path, downConfigs), true)
	if errors.Is(err, fs.ErrNotExist) {
		return checkFileTarget(j.File, j.Name(), downConfigs)
	}
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	return checkFileTarget(dir, j.HookConfigDir(), name+".conf")
}

// Retrying a snapshot or retirement must keep the original file and finish
// a rename whose directory sync failed, even after removing the last peer.
func durableSnapshot(dir *os.File, file string) (bool, error) {
	f, err := openPrivate(filepath.Join(fdPath(dir), file), false)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, errors.Join(f.Close(), syncFile(dir))
}

func (j *HookJournal) openDownConfigs() (*os.File, error) {
	path := filepath.Join(j.path, downConfigs)
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	// A previous attempt can leave the entry visible before Sync succeeds.
	if err := j.Sync(); err != nil {
		return nil, err
	}
	return openPrivate(path, true)
}

// HookConfigDir keeps the usual interface basename for wg-quick strip.
func (j *HookJournal) HookConfigDir() string {
	return filepath.Join(j.Name(), downConfigs)
}

// WriteHookConfig publishes the generation's private hook input.
func (j *HookJournal) WriteHookConfig(name, contents string) error {
	dir, err := j.openDownConfigs()
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	return writeAtomic(dir, j.owner, name+".conf", io.NopCloser(strings.NewReader(contents)))
}

// RefreshPostDownConfig keeps an intentional unlink by PreDown while
// refreshing an existing snapshot on a retained link.
func (j *HookJournal) RefreshPostDownConfig(name, contents string) error {
	if saved, err := j.hasHookConfig(name); err != nil || !saved {
		return err
	}
	return j.WriteHookConfig(name, contents)
}

// WithdrawDownPeers retains the original interface and cleanup commands
// when recovery removes all unconfirmed grants. A new worker has no SQLite
// snapshot for this generation, only the manager's rendered configuration.
func (j *HookJournal) WithdrawDownPeers(r *HookRecord) error {
	return j.RetainDownPeers(r, nil)
}

func (j *HookJournal) openDownConfig(r *HookRecord) (*os.File, error) {
	dir, err := openPrivate(filepath.Join(j.path, downConfigs), true)
	if err != nil {
		return nil, err
	}
	defer closeDirectory(dir)
	return openPrivate(filepath.Join(fdPath(dir), r.Name+".conf"), false)
}

// RetainDownPeers filters the generation's private hook input.
func (j *HookJournal) RetainDownPeers(r *HookRecord, keep func(string) bool) error {
	f, err := j.openDownConfig(r)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // A hook can remove its own input.
	}
	if err != nil {
		return err
	}
	data, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	filtered := filterDownPeers(data, keep)
	if len(filtered) == len(data) {
		return nil
	}
	return j.WriteHookConfig(r.Name, string(filtered))
}

// Keep the original interface and each retained block verbatim, including
// the optional client label immediately before its [Peer] header.
func filterDownPeers(data []byte, keep func(string) bool) []byte {
	out := data[:0]
	start, fields, offset, label := 0, 0, 0, 0
	flush := func(end int) {
		if fields == 0 || keep != nil && keep(string(data[fields:end])) {
			out = append(out, data[start:end]...)
		}
	}
	for line := range bytes.Lines(data) {
		if bytes.Equal(bytes.TrimSpace(line), []byte("[Peer]")) {
			flush(offset - label)
			start, fields = offset-label, offset+len(line)
		}
		label = 0
		if bytes.HasPrefix(line, []byte("# Client: ")) {
			label = len(line)
		}
		offset += len(line)
	}
	flush(len(data))
	return out
}

// CheckHookConfig finishes any pending snapshot sync before shutdown hooks.
// A hook may have intentionally removed its input.
func (j *HookJournal) CheckHookConfig(name string) error {
	_, err := j.hasHookConfig(name)
	return err
}

func (j *HookJournal) hasHookConfig(name string) (bool, error) {
	dir, err := openPrivate(filepath.Join(j.path, downConfigs), true)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer closeDirectory(dir)
	return durableSnapshot(dir, name+".conf")
}

func (j *HookJournal) ClearDownConfig(name string) error {
	dir, err := openPrivate(filepath.Join(j.path, downConfigs), true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	return removeAndSync(dir, name+".conf")
}

// Retry the directory sync even if a previous attempt already unlinked the file.
func removeAndSync(dir *os.File, name string) error {
	if err := os.Remove(filepath.Join(fdPath(dir), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncFile(dir)
}

// writeAtomic takes ownership of contents and closes it before publishing.
func writeAtomic(dir *os.File, owner, name string, contents io.ReadCloser) error {
	if err := replaceAtomic(dir, owner, name, contents, nil); err != nil {
		return err
	}
	return syncFile(dir)
}

// replaceAtomic syncs the file before handing the rename to the caller.
// Callers that require a durable directory entry must also sync dir.
func replaceAtomic(dir *os.File, owner, name string, contents io.ReadCloser, commit func(rename func() error) error) error {
	path := fdPath(dir)
	f, err := os.CreateTemp(path, ".go-tmp-"+owner+"-*")
	if err != nil {
		return errors.Join(err, contents.Close())
	}
	_, err = io.Copy(f, contents)
	err = errors.Join(err, contents.Close())
	if err == nil {
		err = syncFile(f)
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		target := filepath.Join(path, name)
		rename := func() error { return os.Rename(f.Name(), target) }
		if commit != nil {
			err = commit(rename)
		} else {
			err = rename()
		}
	}
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

// Keep passive peer addresses across teardown while routes depend on them.
// The files are private to the volume and the addresses belong to a network namespace.
type LearnedEndpoints struct {
	Namespace string                    `json:"namespace"`
	Peers     map[string]netip.AddrPort `json:"peers"`
}

const learnedPrefix = "go-learned-"

func (j *HookJournal) RestoreLearned(name, namespace string) (map[string]netip.AddrPort, error) {
	selected, err := j.SelectLearned(name, namespace)
	if err != nil {
		return nil, err
	}
	return selected.Peers, selected.Publish(selected.Peers)
}

// A LearnedSelection is valid while the journal is pinned and no hook runs.
// Keep Peers read-only so Publish can compare it with the merged result.
type LearnedSelection struct {
	Peers           map[string]netip.AddrPort
	journal         *HookJournal
	name, namespace string
	migrate         bool
	obsolete        []string
}

// The application runs one interface per volume. After a clean stop its hook
// journal is gone, but its last observation still applies after WG_INTERFACE
// changes. Older versions can have snapshots under several former names.
func (j *HookJournal) SelectLearned(name, namespace string) (*LearnedSelection, error) {
	entries, err := os.ReadDir(j.path)
	if err != nil {
		return nil, err
	}
	selected := &LearnedSelection{journal: j, name: name, namespace: namespace}
	var current map[string]netip.AddrPort
	var written time.Time
	for _, entry := range entries {
		old, ok := strings.CutPrefix(entry.Name(), learnedPrefix)
		if !ok || old == "" {
			continue
		}
		if old != name {
			// A generation still awaiting teardown owns its separate snapshot.
			if _, err := os.Lstat(filepath.Join(j.path, hookPrefix+old)); err == nil {
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		}
		peers, err := j.ReadLearned(old, namespace)
		if err != nil {
			return nil, err
		}
		if peers == nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if selected.Peers == nil || info.ModTime().After(written) || (info.ModTime().Equal(written) && old == name) {
			written, selected.Peers = info.ModTime(), peers
		}
		if old == name {
			current = peers
		} else {
			selected.obsolete = append(selected.obsolete, entry.Name())
		}
	}
	// A newer former snapshot may be an exact copy of the current one.
	selected.migrate = len(selected.obsolete) > 0 && !maps.Equal(current, selected.Peers)
	return selected, nil
}

// Publish makes the final observation durable before retiring former names.
// For an empty result retire former names first, so none can restore a hint
// after the current snapshot disappears.
func (s *LearnedSelection) Publish(peers map[string]netip.AddrPort) error {
	record := LearnedEndpoints{Namespace: s.namespace, Peers: peers}
	if len(peers) == 0 {
		// Even an already visible unlink must be synced before removing
		// the last hint. Without a local selection there is nothing to remove.
		if err := s.retireAndSync(); err != nil || s.Peers == nil {
			return err
		}
		return s.journal.SaveLearned(s.name, record)
	}
	if !s.migrate && maps.Equal(s.Peers, peers) {
		// A previous replacement can be visible before its directory sync.
		if err := s.journal.Sync(); err != nil {
			return err
		}
	} else if err := s.journal.SaveLearned(s.name, record); err != nil {
		return err
	}
	if len(s.obsolete) == 0 {
		return nil
	}
	return s.retireAndSync()
}

func (s *LearnedSelection) retireAndSync() error {
	for _, file := range s.obsolete {
		if err := os.Remove(filepath.Join(s.journal.path, file)); err != nil {
			return err
		}
	}
	return s.journal.Sync()
}

func (j *HookJournal) ReadLearned(name, namespace string) (map[string]netip.AddrPort, error) {
	file, err := openPrivate(filepath.Join(j.path, learnedPrefix+name), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read endpoint snapshot for %s: %w", name, err)
	}
	data, err := io.ReadAll(file)
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, fmt.Errorf("read endpoint snapshot for %s: %w", name, err)
	}
	var record LearnedEndpoints
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("decode endpoint snapshot for %s: %w", name, err)
	}
	if record.Namespace != namespace {
		return nil, nil
	}
	return record.Peers, nil
}

func (j *HookJournal) SaveLearned(name string, record LearnedEndpoints) error {
	file := learnedPrefix + name
	if len(record.Peers) == 0 {
		return removeAndSync(j.File, file)
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writeAtomic(j.File, j.owner, file, io.NopCloser(bytes.NewReader(data)))
}
