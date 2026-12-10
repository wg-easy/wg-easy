package api

import (
	"context"
	"net/netip"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

type peerStat struct {
	PublicKey         string          `json:"publicKey"`
	Endpoint          *netip.AddrPort `json:"endpoint"`
	LatestHandshakeAt *int64          `json:"latestHandshakeAt"`
	TransferRx        uint64          `json:"transferRx"`
	TransferTx        uint64          `json:"transferTx"`
}

func readPeerStats(ctx context.Context, manager *network.Manager, name string) ([]peerStat, error) {
	peers, err := manager.PeerStats(ctx, name)
	if err != nil {
		return nil, err
	}
	result := make([]peerStat, len(peers))
	for i, peer := range peers {
		result[i] = peerStat{
			PublicKey: peer.PublicKey.String(), Endpoint: peer.Endpoint,
			LatestHandshakeAt: peer.LatestHandshakeAt,
			TransferRx:        peer.TransferRx, TransferTx: peer.TransferTx,
		}
	}
	return result, nil
}
