package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Probes run serially under the volume lease. A failed cleanup must be
// retried before another probe can leave a second chain in this namespace.
type ReplyProbe struct {
	Family string
	Chain  string
}

func probeFile(namespace string) string {
	return fmt.Sprintf("go-reply-probe-%x", sha256.Sum256([]byte(namespace)))
}

func (o *Owner) PendingProbe(namespace string) (*ReplyProbe, error) {
	j, err := o.openJournal()
	if err != nil {
		return nil, err
	}
	defer j.Release()
	file, err := openPrivate(filepath.Join(j.path, probeFile(namespace)), false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var probe ReplyProbe
	if err := errors.Join(json.NewDecoder(file).Decode(&probe), file.Close()); err != nil {
		return nil, err
	}
	return &probe, nil
}

func (o *Owner) SaveProbe(namespace string, probe *ReplyProbe) error {
	j, err := o.openJournal()
	if err != nil {
		return err
	}
	defer j.Release()
	file := probeFile(namespace)
	if probe == nil {
		if err := os.Remove(filepath.Join(j.path, file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return j.Sync()
	}
	data, err := json.Marshal(probe)
	if err != nil {
		return err
	}
	return writeAtomic(j.File, j.owner, file, io.NopCloser(bytes.NewReader(data)))
}
