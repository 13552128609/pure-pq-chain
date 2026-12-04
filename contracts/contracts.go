// Package contracts embeds the compiled Solidity artifacts (built with
// `npm run build` in this directory) so tools can deploy them without solc.
package contracts

import (
	"embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

//go:embed build/*.json
var artifacts embed.FS

// Artifact is a compiled contract.
type Artifact struct {
	Name string
	ABI  abi.ABI
	Bin  []byte
}

// Load returns the artifact for a contract name (e.g. "PQToken").
func Load(name string) (*Artifact, error) {
	data, err := artifacts.ReadFile("build/" + name + ".json")
	if err != nil {
		return nil, fmt.Errorf("unknown contract %q", name)
	}
	var raw struct {
		ABI json.RawMessage `json:"abi"`
		Bin string          `json:"bin"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	a, err := abi.JSON(strings.NewReader(string(raw.ABI)))
	if err != nil {
		return nil, err
	}
	return &Artifact{Name: name, ABI: a, Bin: common.FromHex(raw.Bin)}, nil
}

// MustLoad panics on error (artifacts are embedded at build time).
func MustLoad(name string) *Artifact {
	a, err := Load(name)
	if err != nil {
		panic(err)
	}
	return a
}

// DeployData returns creation code with ABI-encoded constructor arguments.
func (a *Artifact) DeployData(args ...interface{}) ([]byte, error) {
	enc, err := a.ABI.Pack("", args...)
	if err != nil {
		return nil, err
	}
	return append(append([]byte{}, a.Bin...), enc...), nil
}
