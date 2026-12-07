package core

import "testing"

func TestNetworks(t *testing.T) {
	for name, want := range map[string]uint64{"devnet": 7777, "testnet": 9999, "mainnet": 8888, "MainNet": 8888} {
		if id, err := NetworkChainID(name); err != nil || id != want {
			t.Errorf("%s: %d %v, want %d", name, id, err, want)
		}
	}
	if _, err := NetworkChainID("foo"); err == nil {
		t.Error("unknown network accepted")
	}
	if NetworkName(9999) != "testnet" || NetworkName(1) != "" {
		t.Error("NetworkName")
	}
	if CheckNetwork("mainnet", 8888) != nil || CheckNetwork("mainnet", 7777) == nil {
		t.Error("CheckNetwork")
	}
}
