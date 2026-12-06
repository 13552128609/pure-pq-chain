package rpcapi

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/wanchain/pure-pq-chain/p2p"
)

// AdminBackend is what the admin namespace needs. It is served only over the
// local IPC socket, whose file permissions (0600) are the access control.
type AdminBackend struct {
	DataDir   string
	Mode      string          // "archive" or "pruned (...)"
	Validator *common.Address // nil on non-validators
	P2P       *p2p.Server     // nil when networking is disabled
}

// NewIPCServer serves every public namespace plus admin_*.
func NewIPCServer(b *Backend, a *AdminBackend) (*rpc.Server, error) {
	srv, err := NewServer(b)
	if err != nil {
		return nil, err
	}
	if err := srv.RegisterName("admin", &AdminAPI{b, a}); err != nil {
		return nil, err
	}
	return srv, nil
}

type AdminAPI struct {
	b *Backend
	a *AdminBackend
}

// Datadir returns the node's data directory.
func (api *AdminAPI) Datadir() string { return api.a.DataDir }

// NodeInfo describes this node.
func (api *AdminAPI) NodeInfo() map[string]interface{} {
	head := api.b.Chain.CurrentBlock()
	info := map[string]interface{}{
		"name":    ClientVersion,
		"chainId": api.b.Chain.Config().ChainID,
		"genesis": api.b.Chain.GetBlockByNumber(0).Hash(),
		"head":    map[string]interface{}{"number": head.Number(), "hash": head.Hash()},
		"oldest":  api.b.Chain.OldestAvailable(),
		"mode":    api.a.Mode,
		"datadir": api.a.DataDir,
	}
	if api.a.Validator != nil {
		info["validator"] = *api.a.Validator
	}
	if p := api.a.P2P; p != nil {
		info["id"] = p.NodeID()
		info["listenAddr"] = p.ListenAddr()
		info["trustedLinks"] = p.TrustedLinks()
		info["peerCount"] = len(p.Peers())
	}
	return info
}

// Peers lists the connected peers.
func (api *AdminAPI) Peers() ([]p2p.PeerInfo, error) {
	if api.a.P2P == nil {
		return nil, errors.New("networking disabled")
	}
	return api.a.P2P.PeersInfo(), nil
}

// AddPeer keeps a connection to "host:port" (public) or "0xNODEID@host:port"
// (trusted link, needs the PSK).
func (api *AdminAPI) AddPeer(url string) (bool, error) {
	if api.a.P2P == nil {
		return false, errors.New("networking disabled")
	}
	sp, err := p2p.ParsePeers(url)
	if err != nil {
		return false, err
	}
	if len(sp) != 1 {
		return false, errors.New("expected exactly one peer")
	}
	if err := api.a.P2P.AddPeer(sp[0]); err != nil {
		return false, err
	}
	return true, nil
}
