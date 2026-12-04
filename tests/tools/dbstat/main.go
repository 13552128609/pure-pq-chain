// Command dbstat sums the live key+value bytes of a stopped node's chain
// database by category, to estimate storage growth per block and per tx.
package main

import (
	"bytes"
	"fmt"
	"os"
	"sort"

	"github.com/ethereum/go-ethereum/ethdb/pebble"
)

func main() {
	db, err := pebble.New(os.Args[1], 16, 16, "", true)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()
	cats := []struct{ name, prefix string }{
		{"blocks (header+seal+txs)", "pq/b/"}, {"receipts", "pq/r/"}, {"commit certificates", "pq/c/"},
		{"tx lookup index", "pq/t/"}, {"number->hash index", "pq/n/"}, {"validator sets", "pq/v/"},
	}
	sizes := map[string]int{}
	counts := map[string]int{}
	it := db.NewIterator(nil, nil)
	for it.Next() {
		k, v := it.Key(), it.Value()
		name := "state trie + code + other"
		for _, c := range cats {
			if bytes.HasPrefix(k, []byte(c.prefix)) {
				name = c.name
				break
			}
		}
		sizes[name] += len(k) + len(v)
		counts[name]++
	}
	it.Release()
	var names []string
	total := 0
	for n, s := range sizes {
		names = append(names, n)
		total += s
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Printf("%-28s %8d entries %12d bytes\n", n, counts[n], sizes[n])
	}
	fmt.Printf("%-28s %8s %12d bytes\n", "TOTAL", "", total)
}
