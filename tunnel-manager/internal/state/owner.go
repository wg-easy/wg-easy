// Package state stores tunnel-manager ownership data on the configuration volume.
package state

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	stateDir  = ".wg-easy"
	ownerFile = "go-link-owner"
)

// Owner holds the exclusive lease for a single configuration volume.
type Owner struct {
	Dir  string
	file *os.File
	id   string
}

func (o *Owner) Held() bool { return o.file != nil }

func (o *Owner) Close() error {
	if o.file == nil {
		return nil
	}
	err := o.file.Close()
	o.file = nil
	o.id = ""
	return err
}

// Claim takes the volume lease before assigning an owner ID for the hook journal.
func (o *Owner) Claim() (string, error) {
	if o.file != nil {
		return o.id, nil
	}
	f, err := openOwnerFile(o.Dir)
	if err != nil {
		return "", err
	}
	id, err := loadOrClaimOwnerID(f)
	if err != nil {
		return id, errors.Join(err, f.Close())
	}
	o.id, o.file = id, f
	return id, nil
}

func loadOrClaimOwnerID(f *os.File) (string, error) {
	stat, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("unsafe tunnel owner file %s", ownerFile)
	}
	if err := lockFile(f); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		var random [16]byte
		rand.Read(random[:])
		data = []byte(hex.EncodeToString(random[:]))
		if _, err := f.WriteAt(data, 0); err != nil {
			return "", err
		}
		if err := f.Sync(); err != nil {
			return "", err
		}
	}
	if decoded, err := hex.DecodeString(string(data)); err != nil || len(decoded) != 16 {
		return "", fmt.Errorf("invalid tunnel owner in %s", ownerFile)
	}
	return string(data), nil
}
