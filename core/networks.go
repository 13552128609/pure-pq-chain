package core

import (
	"fmt"
	"sort"
	"strings"
)

// Networks maps each named network to its chain ID.
var Networks = map[string]uint64{
	"devnet":  7777,
	"testnet": 9999,
	"mainnet": 8888,
}

// NetworkChainID returns the chain ID of a named network.
func NetworkChainID(name string) (uint64, error) {
	if id, ok := Networks[strings.ToLower(name)]; ok {
		return id, nil
	}
	return 0, fmt.Errorf("unknown network %q (known: %s)", name, strings.Join(NetworkNames(), ", "))
}

// NetworkName returns the network a chain ID belongs to, or "" if none.
func NetworkName(chainID uint64) string {
	for n, id := range Networks {
		if id == chainID {
			return n
		}
	}
	return ""
}

// NetworkNames lists the known networks, sorted.
func NetworkNames() []string {
	out := make([]string, 0, len(Networks))
	for n := range Networks {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// CheckNetwork fails unless chainID is the chain ID of the named network.
func CheckNetwork(name string, chainID uint64) error {
	want, err := NetworkChainID(name)
	if err != nil {
		return err
	}
	if want != chainID {
		return fmt.Errorf("genesis chain ID %d is not %s (chain ID %d)", chainID, strings.ToLower(name), want)
	}
	return nil
}

// CheckNetworkGenesis applies network-specific rules to a genesis: mainnet
// requires a non-zero validator bond (without one, slashing has nothing to
// take and validators risk nothing by misbehaving).
func CheckNetworkGenesis(name string, g *Genesis) error {
	if err := CheckNetwork(name, g.ChainID); err != nil {
		return err
	}
	if strings.EqualFold(name, "mainnet") && g.Rewards.resolve().ValidatorBond.Sign() <= 0 {
		return fmt.Errorf("mainnet genesis must set a validator bond (rewards.validatorBond / --bond > 0)")
	}
	return nil
}
