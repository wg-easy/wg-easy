package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

// PreserveLegacyDownConfig protects an older journal's public input before
// replacing the export. Never recreate a missing private input from it.
func (j *HookJournal) PreserveLegacyDownConfig(record *HookRecord) error {
	if record.PrivateHookConfig {
		return nil
	}
	name := record.Name
	dir, err := j.openDownConfigs()
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	if saved, err := durableSnapshot(dir, name+".conf"); err != nil {
		return err
	} else if saved {
		return nil
	}
	file := name + ".conf"
	f, err := j.openExport(file)
	if err != nil {
		return err
	}
	return writeAtomic(dir, j.owner, file, f)
}

func (j *HookJournal) openExport(file string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(filepath.Dir(j.Name()), file), os.O_RDONLY|ownerOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if info.IsDir() {
		return nil, errors.Join(syscall.EISDIR, f.Close())
	}
	if !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("cannot preserve non-regular configuration %s", file), f.Close())
	}
	return f, nil
}

// WithdrawDownPeers retains the original interface and cleanup commands
// when recovery removes all unconfirmed grants. A new worker has no SQLite
// snapshot for this generation, only the manager's rendered configuration.
func (j *HookJournal) WithdrawDownPeers(r *HookRecord) error {
	return j.RetainDownPeers(r, nil)
}

func (j *HookJournal) openDownConfig(r *HookRecord) (*os.File, error) {
	dir, err := j.downConfigDir(r)
	if err != nil {
		return nil, err
	}
	if dir == filepath.Dir(j.Name()) {
		return j.openExport(r.Name + ".conf")
	}
	return openPrivate(filepath.Join(dir, r.Name+".conf"), false)
}

// RetainDownPeers filters the generation's existing hook input. Even if it
// still uses the public export, publish changes only to the private file.
func (j *HookJournal) RetainDownPeers(r *HookRecord, keep func(string) bool) error {
	f, err := j.openDownConfig(r)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EISDIR) {
		return nil // No peer data. PreDown can repair a blocked export.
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

// SelectDownConfig also pins an older journal's private input at its first
// down checkpoint. PreDown may remove it before PostDown is retried.
func (j *HookJournal) SelectDownConfig(r *HookRecord) (string, error) {
	dir, err := j.downConfigDir(r)
	if err == nil && r.Phase == HookReady && dir == j.HookConfigDir() {
		r.PrivateHookConfig = true
	}
	return dir, err
}

func (j *HookJournal) downConfigDir(r *HookRecord) (string, error) {
	saved, err := j.hasHookConfig(r.Name)
	if err != nil {
		return "", err
	}
	if saved || r.PrivateHookConfig {
		return j.HookConfigDir(), nil
	}
	return filepath.Dir(j.Name()), nil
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

// The application runs one interface per volume. After a clean stop its hook
// journal is gone, but its last observation still applies after WG_INTERFACE
// changes. Older versions can have snapshots under several former names.
func (j *HookJournal) RestoreLearned(name, namespace string) (map[string]netip.AddrPort, error) {
	entries, err := os.ReadDir(j.path)
	if err != nil {
		return nil, err
	}
	var newest string
	var written time.Time
	var hints map[string]netip.AddrPort
	var obsolete []string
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
		if newest == "" || info.ModTime().After(written) || (info.ModTime().Equal(written) && old == name) {
			newest, written, hints = old, info.ModTime(), peers
		}
		if old != name {
			obsolete = append(obsolete, old)
		}
	}
	// Publish before removing any older copy. A failed start can retry under
	// this name or another name. An empty later generation cannot resurrect
	// a stale observation under a previous name.
	if newest != "" && newest != name {
		if err := j.SaveLearned(name, LearnedEndpoints{Namespace: namespace, Peers: hints}); err != nil {
			return nil, err
		}
	}
	for _, old := range obsolete {
		if err := os.Remove(filepath.Join(j.path, learnedPrefix+old)); err != nil {
			return nil, err
		}
	}
	// A retry may see no obsolete names after a failed directory sync.
	return hints, j.Sync()
}

func (j *HookJournal) ReadLearned(name, namespace string) (map[string]netip.AddrPort, error) {
	file, err := openPrivate(filepath.Join(j.path, learnedPrefix+name), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record LearnedEndpoints
	if err := errors.Join(json.NewDecoder(file).Decode(&record), file.Close()); err != nil {
		return nil, err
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
