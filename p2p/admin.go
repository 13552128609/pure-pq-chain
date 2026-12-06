package p2p

import (
	"errors"
	"strings"
)

// PeerInfo describes one connected peer (for the admin API).
type PeerInfo struct {
	ID      string `json:"id,omitempty"` // node ID; empty for public (anonymous) links
	Addr    string `json:"addr"`
	Trusted bool   `json:"trusted"`
	Inbound bool   `json:"inbound"`
	Head    uint64 `json:"head"`
	Oldest  uint64 `json:"oldest"`
}

// NodeID returns this node's identity.
func (s *Server) NodeID() NodeID { return s.cfg.NodeKey.Address() }

// TrustedLinks reports whether a PSK is configured.
func (s *Server) TrustedLinks() bool { return s.cfg.PSK != nil }

// PeersInfo returns a snapshot of the connected peers.
func (s *Server) PeersInfo() []PeerInfo {
	out := []PeerInfo{}
	for _, p := range s.Peers() {
		pi := PeerInfo{Addr: p.addr.String(), Trusted: p.trusted, Inbound: p.inbound, Head: p.head.Load(), Oldest: p.oldest.Load()}
		if p.trusted {
			pi.ID = p.id.Hex()
		}
		out = append(out, pi)
	}
	return out
}

// AddPeer starts keeping a connection to sp ("host:port" or "0xID@host:port"),
// like a --peers entry given at start-up. A trusted peer's ID is added to the
// local trusted-link allowlist.
func (s *Server) AddPeer(sp StaticPeer) error {
	if s.ctx == nil || s.ctx.Err() != nil {
		return errors.New("p2p server not running")
	}
	if sp.Trusted && s.cfg.PSK == nil {
		return errors.New("trusted peer requires --psk-file")
	}
	key := strings.ToLower(sp.Addr)
	s.mu.Lock()
	if s.dialing[key] {
		s.mu.Unlock()
		return errors.New("already connecting to " + sp.Addr)
	}
	s.dialing[key] = true
	s.mu.Unlock()
	if sp.Trusted {
		s.allowMu.Lock()
		s.allowed[sp.ID] = true
		s.allowMu.Unlock()
	}
	s.wg.Add(1)
	go s.dialLoop(sp)
	return nil
}
