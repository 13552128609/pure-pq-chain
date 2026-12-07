package main

import (
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core"
)

func TestAddAllocs(t *testing.T) {
	a := common.HexToAddress("0x2dECd1d3779B2B7C8556c02EDCc55D078a2df7Fc")
	b := common.HexToAddress("0x1111111111111111111111111111111111111111")
	f := filepath.Join(t.TempDir(), "alloc.json")
	os.WriteFile(f, []byte(`{"`+a.Hex()+`": 1000, "`+b.Hex()+`": "250.5"}`), 0o644)
	alloc := map[common.Address]core.GenesisAccount{}
	if err := addAllocs(alloc, []string{a.Hex() + "=5000", b.Hex() + " = 0.5"}, f); err != nil {
		t.Fatal(err)
	}
	pqc := func(s string) *big.Int { v, _ := new(big.Int).SetString(s, 10); return v }
	if got := (*big.Int)(alloc[a].Balance); got.Cmp(pqc("6000000000000000000000")) != 0 {
		t.Errorf("a: %s", got)
	}
	if got := (*big.Int)(alloc[b].Balance); got.Cmp(pqc("251000000000000000000")) != 0 {
		t.Errorf("b: %s", got)
	}
	for _, bad := range []string{"0x123=1", a.Hex(), a.Hex() + "=-1", a.Hex() + "=abc"} {
		if addAllocs(map[common.Address]core.GenesisAccount{}, []string{bad}, "") == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
