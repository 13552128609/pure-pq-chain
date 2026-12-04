// Command nodeid prints the node ID (address) of a P2P node key file.
package main

import (
	"fmt"
	"os"

	"github.com/wanchain/pure-pq-chain/p2p"
)

func main() {
	k, err := p2p.LoadNodeKey(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(k.Address().Hex())
}
