package main

import (
	_ "embed"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ethereum/go-ethereum/console"
	"github.com/ethereum/go-ethereum/rpc"
)

//go:embed pqconsole.js
var pqConsoleJS []byte

const ipcName = "pqnode.ipc"

// attach opens a JavaScript console (go-ethereum's console + web3.js) on a
// running node: `pqnode attach [endpoint]`, endpoint = IPC path (default
// ./pqdata/pqnode.ipc) or http://host:port. Over IPC the admin_* namespace is
// available as well; over HTTP only the public namespaces are.
func attach(args []string) int {
	fs := flag.NewFlagSet("attach", flag.ExitOnError)
	datadir := fs.String("datadir", "./pqdata", "data directory of the node (default endpoint <datadir>/"+ipcName+")")
	exec := fs.String("exec", "", "execute this JavaScript statement, print the result and exit")
	preload := fs.String("preload", "", "comma separated JavaScript files to load before the console starts")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: pqnode attach [flags] [endpoint]\n\nendpoint: IPC socket path (default <datadir>/%s) or http://host:port\n\n", ipcName)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	endpoint := filepath.Join(*datadir, ipcName)
	if fs.NArg() > 0 {
		endpoint = fs.Arg(0)
	}
	client, err := rpc.Dial(endpoint)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot attach to %s: %v\n", endpoint, err)
		return 1
	}
	defer client.Close()
	if _, err := client.SupportedModules(); err != nil {
		fmt.Fprintf(os.Stderr, "cannot attach to %s: %v\n", endpoint, err)
		return 1
	}

	// History lives next to the node's data when attached over IPC.
	histDir := *datadir
	if !strings.HasPrefix(endpoint, "http") {
		histDir = filepath.Dir(endpoint)
	}
	tmp, err := os.CreateTemp("", "pqconsole-*.js")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.Remove(tmp.Name())
	tmp.Write(pqConsoleJS)
	tmp.Close()
	files := []string{tmp.Name()}
	for _, f := range strings.Split(*preload, ",") {
		if f = strings.TrimSpace(f); f != "" {
			abs, _ := filepath.Abs(f)
			files = append(files, abs)
		}
	}
	c, err := console.New(console.Config{DataDir: histDir, DocRoot: ".", Client: client, Preload: files})
	if err != nil {
		fmt.Fprintf(os.Stderr, "console: %v\n", err)
		return 1
	}
	defer c.Stop(false)
	if *exec != "" {
		c.Evaluate(*exec)
		return 0
	}
	welcome(client, endpoint)
	c.Interactive()
	return 0
}

func welcome(client *rpc.Client, endpoint string) {
	var version string
	var head struct {
		Number    string `json:"number"`
		Hash      string `json:"hash"`
		Timestamp string `json:"timestamp"`
	}
	client.Call(&version, "web3_clientVersion")
	client.Call(&head, "eth_getBlockByNumber", "latest", false)
	mods, _ := client.SupportedModules()
	names := make([]string, 0, len(mods))
	for _, n := range []string{"admin", "eth", "net", "pq", "web3"} {
		if _, ok := mods[n]; ok {
			names = append(names, n)
		}
	}
	fmt.Printf("Welcome to the PQ-Chain JavaScript console!\n\n instance: %s\n endpoint: %s\n  at block: %s (%s)\n  modules: %s\n",
		version, endpoint, hexNum(head.Number), head.Hash, strings.Join(names, " "))
	if _, ok := mods["admin"]; !ok {
		fmt.Println("  (admin_* is only available over the IPC endpoint)")
	}
	fmt.Println("\nTry: eth.blockNumber, pq.consensusStatus, pq.validatorStatus, admin.nodeInfo, admin.peers\nTo exit, press ctrl-d or type exit")
}

func hexNum(h string) string {
	var n uint64
	fmt.Sscanf(strings.TrimPrefix(h, "0x"), "%x", &n)
	return fmt.Sprint(n)
}
