package network

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// AccessProof describes exactly which public keys a device observation verified.
// The proof covers peer membership only. Publication requires its own journal proof.
type AccessProof struct {
	Kind        string `json:"kind"`
	Fingerprint string `json:"fingerprint"`
}

// The two sets have opposite meanings, so include the scope in the hash.
// Both sides sort canonical base64 as ASCII.
func (a attempt) accessProof(generation Generation, err error) (bool, *AccessProof) {
	if !a.confirmAccess(generation, err) {
		return false, nil
	}
	kind := "peers"
	var keys []string
	switch {
	case a.revoked != nil:
		kind = "removed"
		for key := range a.revoked {
			keys = append(keys, key.String())
		}
	case generation == Absent:
		// An absent link can confirm a targeted removal, never a peer update.
		return true, nil
	default:
		for _, peer := range a.device.Peers {
			keys = append(keys, peer.PublicKey.String())
		}
	}
	slices.Sort(keys)
	sum := sha256.Sum256([]byte(kind + "\n" + strings.Join(keys, "\n")))
	return true, &AccessProof{Kind: kind, Fingerprint: hex.EncodeToString(sum[:])}
}
