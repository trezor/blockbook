//go:build integration

package triangles

import (
	"encoding/json"
	"net/url"
	"os"
	"slices"
	"testing"
)

// TestClassicDisposableGenesisRPC opts into a locally started Classic daemon,
// with a fresh datadir, networking and staking disabled, at genesis only.
// Run with -tags=integration; set TRI_DISPOSABLE_RPC_URL to an HTTP 127.0.0.1
// URL with an explicit port, TRI_DISPOSABLE_RPC_USER/PASS to the disposable
// RPC credentials, and TRI_DISPOSABLE_EXPECT to main or test. Run once for
// each network. This test never starts a daemon or creates/spends funds.
func TestClassicDisposableGenesisRPC(t *testing.T) {
	endpoint := os.Getenv("TRI_DISPOSABLE_RPC_URL")
	if endpoint == "" {
		t.Skip("disposable local TRI daemon not supplied")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" ||
		u.Port() == "" || u.User != nil || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("disposable RPC must be a literal loopback HTTP endpoint with an explicit port")
	}
	expect := os.Getenv("TRI_DISPOSABLE_EXPECT")
	if expect != "main" && expect != "test" {
		t.Fatal("TRI_DISPOSABLE_EXPECT must specify main or test")
	}
	cfg, err := json.Marshal(map[string]any{
		"rpc_url": endpoint, "rpc_user": os.Getenv("TRI_DISPOSABLE_RPC_USER"),
		"rpc_pass": os.Getenv("TRI_DISPOSABLE_RPC_PASS"), "rpc_timeout": 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	chain, err := NewTrianglesRPC(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { chain.Shutdown(t.Context()) })
	info, err := chain.GetChainInfo()
	if err != nil {
		t.Fatal(err)
	}
	if info.Blocks != 0 || info.Bestblockhash != genesisHash || info.Chain != expect || info.Difficulty == "" {
		t.Fatal("expected a disposable genesis-only daemon on the selected network")
	}
	if expect == "test" {
		if err := chain.Initialize(); err == nil {
			t.Fatal("accepted testnet as mainnet")
		}
		if chain.GetChainParser() != nil || chain.GetNetworkName() != "" {
			t.Fatal("rejected network left parser active")
		}
		return
	}
	if err := chain.Initialize(); err != nil {
		t.Fatal(err)
	}
	if chain.GetNetworkName() != "livenet" || chain.IsTestnet() {
		t.Fatal("wrong network")
	}
	block, err := chain.GetBlock("", 0)
	if err != nil {
		t.Fatal(err)
	}
	verbose, err := chain.GetBlockInfo(genesisHash)
	if err != nil {
		t.Fatal(err)
	}
	if block.Hash != genesisHash || block.Height != 0 || len(block.Txs) != 1 ||
		block.Txs[0].Txid != genesisID || block.Txs[0].Time != 1405500418 ||
		!slices.Equal(verbose.Txids, []string{genesisID}) {
		t.Fatal("real daemon raw and verbose blocks disagree")
	}
	mempool, err := chain.GetMempoolTransactions()
	if err != nil || len(mempool) != 0 {
		t.Fatalf("expected empty mempool, error=%v", err)
	}
}
