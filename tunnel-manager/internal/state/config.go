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
)

var ErrConfigBusy = errors.New("configuration file is busy")

// WriteConfig publishes the rendered server file before PreUp can read it.
func (o *Owner) WriteConfig(name, contents string) error {
	if !o.Held() {
		return errors.New("writing a configuration file requires the volume lease")
	}
	dir, err := os.Open(o.Dir)
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	err = writeAtomic(dir, o.id, name+".conf", io.NopCloser(strings.NewReader(contents)))
	if errors.Is(err, syscall.EBUSY) {
		return fmt.Errorf("%w. Mount %s as a writable directory so wg-easy can replace %s.conf atomically: %w", ErrConfigBusy, o.Dir, name, err)
	}
	return err
}

const downConfigs = "down-configs"

func hasDownConfig(dir *os.File, name string) (bool, error) {
	f, err := openPrivate(filepath.Join(fdPath(dir), name+".conf"), false)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, f.Close()
}

func (j *HookJournal) openDownConfigs() (*os.File, error) {
	path := filepath.Join(j.path, downConfigs)
	if err := os.Mkdir(path, 0700); err == nil {
		if err := j.Sync(); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return openPrivate(path, true)
}

// WriteDownConfig publishes the running settings when the public export
// advertises a port or uplink staged for the next explicit restart.
func (j *HookJournal) WriteDownConfig(name, contents string) error {
	dir, err := j.openDownConfigs()
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	return writeAtomic(dir, j.owner, name+".conf", io.NopCloser(strings.NewReader(contents)))
}

// PreserveDownConfig saves the export that was in place before the first
// deferred restart. Later saves can replace the public file any number of times.
func (j *HookJournal) PreserveDownConfig(name string) error {
	dir, err := j.openDownConfigs()
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	if saved, err := hasDownConfig(dir, name); saved || err != nil {
		return err
	}
	file := name + ".conf"
	f, err := os.OpenFile(filepath.Join(filepath.Dir(j.Name()), file), os.O_RDONLY|ownerOpenFlags, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	if !info.Mode().IsRegular() {
		return errors.Join(fmt.Errorf("cannot preserve non-regular configuration %s", file), f.Close())
	}
	return writeAtomic(dir, j.owner, file, f)
}

// DownConfigDir keeps the original basename for commands such as wg-quick strip.
func (j *HookJournal) DownConfigDir(name string) (string, error) {
	public := filepath.Dir(j.Name())
	dir, err := openPrivate(filepath.Join(j.path, downConfigs), true)
	if errors.Is(err, fs.ErrNotExist) {
		return public, nil
	}
	if err != nil {
		return "", err
	}
	defer closeDirectory(dir)
	if saved, err := hasDownConfig(dir, name); !saved || err != nil {
		return public, err
	}
	return filepath.Join(j.Name(), downConfigs), nil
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
	if err := os.Remove(filepath.Join(fdPath(dir), name+".conf")); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return dir.Sync()
}

func fdPath(f *os.File) string {
	return fmt.Sprintf("/proc/self/fd/%d", f.Fd())
}

// writeAtomic takes ownership of contents and closes it before publishing.
func writeAtomic(dir *os.File, owner, name string, contents io.ReadCloser) error {
	path := fdPath(dir)
	f, err := os.CreateTemp(path, ".go-tmp-"+owner+"-*")
	if err != nil {
		return errors.Join(err, contents.Close())
	}
	_, err = io.Copy(f, contents)
	err = errors.Join(err, contents.Close())
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(path, name))
	}
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return dir.Sync()
}

// Keep passive peer addresses across teardown while routes depend on them.
// The files are private to the volume and the addresses belong to a network namespace.
type LearnedEndpoints struct {
	Namespace string                    `json:"namespace"`
	Peers     map[string]netip.AddrPort `json:"peers"`
}

func (j *HookJournal) ReadLearned(name, namespace string) (map[string]netip.AddrPort, error) {
	file, err := openPrivate(filepath.Join(j.path, "go-learned-"+name), false)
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
	file := "go-learned-" + name
	if len(record.Peers) == 0 {
		if err := os.Remove(filepath.Join(j.path, file)); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return j.Sync()
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writeAtomic(j.File, j.owner, file, io.NopCloser(bytes.NewReader(data)))
}
