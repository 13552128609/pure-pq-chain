package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common/math"
)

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

func TestMainnetRequiresBond(t *testing.T) {
	g := &Genesis{ChainID: 8888}
	if err := CheckNetworkGenesis("mainnet", g); err == nil {
		t.Fatal("mainnet genesis without a bond accepted")
	}
	g.Rewards = &RewardParams{ValidatorBond: (*math.HexOrDecimal256)(big.NewInt(1))}
	if err := CheckNetworkGenesis("mainnet", g); err != nil {
		t.Fatal(err)
	}
	if err := CheckNetworkGenesis("testnet", &Genesis{ChainID: 9999}); err != nil {
		t.Fatalf("testnet without bond: %v", err)
	}
	if err := CheckNetworkGenesis("mainnet", &Genesis{ChainID: 9999}); err == nil {
		t.Fatal("wrong chain id accepted")
	}
}
