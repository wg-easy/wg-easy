package vpn

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

// DeviceSettings describe the saved WireGuard or AmneziaWG device configuration.
type DeviceSettings struct {
	PrivateKey string           `json:"privateKey"`
	ListenPort uint16           `json:"listenPort"`
	Amnezia    *AmneziaSettings `json:"amnezia,omitempty"`
}

// Peer carries the saved settings of one enabled peer.
type Peer struct {
	ID           int
	PublicKey    string
	PreSharedKey *string
	AllowedIPs   []netip.Prefix
	Endpoint     *string

	// One saved snapshot uses the same DNS answer for its MTU check and write.
	resolved *endpointResolution
}

type desiredPeer struct {
	key      wgtypes.Key
	psk      wgtypes.Key
	prefixes []netip.Prefix // Unique, masked and sorted for comparison with live AllowedIPs.
	endpoint *Peer
	live     *wgtypes.Peer // Set when preparing an update to an existing peer.
}

type desiredPeerSet struct {
	ordered []desiredPeer
	byKey   map[wgtypes.Key]*desiredPeer
	owners  map[netip.Prefix]wgtypes.Key
}

type peerScope int

const (
	fullPeerConfig peerScope = iota
	peerAccessOnly
)

type PeerConfigError string

func (e PeerConfigError) Error() string { return string(e) }

func (p Peer) invalid(index int, problem string) error {
	if p.ID > 0 {
		return PeerConfigError(fmt.Sprintf("client %d %s", p.ID, problem))
	}
	return PeerConfigError(fmt.Sprintf("peer %d %s", index, problem))
}

func ValidatePeers(peers []Peer) error {
	_, err := desiredPeers(peers, fullPeerConfig)
	return err
}

// ValidateWireGuard checks the device and peer settings before a running
// interface is taken down. AmneziaWG options are checked against the backend.
func (s *DeviceSettings) ValidateWireGuard(peers []Peer) error {
	desired, err := desiredPeers(peers, fullPeerConfig)
	if err != nil {
		return err
	}
	_, _, err = s.validate(desired)
	return err
}

func desiredPeers(peers []Peer, scope peerScope) (*desiredPeerSet, error) {
	if peers == nil {
		return nil, errors.New("peers must be an array")
	}
	desired := &desiredPeerSet{
		ordered: make([]desiredPeer, len(peers)),
		byKey:   make(map[wgtypes.Key]*desiredPeer, len(peers)),
		owners:  make(map[netip.Prefix]wgtypes.Key),
	}
	for i, input := range peers {
		key, err := wgtypes.ParseKey(input.PublicKey)
		if err != nil || key == (wgtypes.Key{}) || desired.byKey[key] != nil {
			return nil, input.invalid(i, "has an invalid or duplicate public key")
		}
		p := &desired.ordered[i]
		p.key = key
		desired.byKey[key] = p
		if input.PreSharedKey != nil {
			p.psk, err = wgtypes.ParseKey(*input.PreSharedKey)
			if err != nil {
				return nil, input.invalid(i, "has an invalid preshared key")
			}
		}
		if input.AllowedIPs == nil {
			return nil, input.invalid(i, "allowedIps must be an array")
		}
		for _, prefix := range input.AllowedIPs {
			if !prefix.IsValid() {
				// A rejected site grants no access. Other revocations and
				// valid ranges can still take effect on the serving link.
				if scope == peerAccessOnly {
					continue
				}
				return nil, input.invalid(i, "has an invalid allowed IP")
			}
			prefix = prefix.Masked()
			if owner, ok := desired.owners[prefix]; ok {
				if owner != key {
					return nil, input.invalid(i, fmt.Sprintf("shares allowed IP %s with another peer", prefix))
				}
				continue
			}
			p.prefixes = append(p.prefixes, prefix)
			desired.owners[prefix] = key
		}
		slices.SortFunc(p.prefixes, netip.Prefix.Compare)
		if scope == fullPeerConfig && input.Endpoint != nil {
			if _, _, err := splitEndpoint(*input.Endpoint); err != nil {
				return nil, input.invalid(i, "has an invalid endpoint")
			}
			p.endpoint = &peers[i]
		}
	}
	return desired, nil
}

func (s *DeviceSettings) validate(peers *desiredPeerSet) (private, public wgtypes.Key, err error) {
	private, err = wgtypes.ParseKey(s.PrivateKey)
	if err != nil || private == (wgtypes.Key{}) {
		return private, public, errors.New("invalid WireGuard private key")
	}
	if s.ListenPort == 0 {
		return private, public, errors.New("device requires a listen port")
	}
	public = private.PublicKey()
	if peers.byKey[public] != nil {
		return private, public, errors.New("device public key cannot be a peer")
	}
	return private, public, nil
}
