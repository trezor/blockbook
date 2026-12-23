package triangles

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// All daemon RPC tests share the positional HTTP request decoder and client.
func newDaemonRPCFixture(t *testing.T, respond func(http.ResponseWriter, string)) *trianglesRPC {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad JSON", 400)
			return
		}
		params := make([]string, len(req.Params))
		for i, p := range req.Params {
			params[i] = string(p)
		}
		respond(w, req.Method+" "+strings.Join(params, ","))
	}))
	t.Cleanup(daemon.Close)
	cfg, err := json.Marshal(map[string]any{"rpc_url": daemon.URL, "rpc_timeout": 5})
	if err != nil {
		t.Fatal(err)
	}
	chain, err := NewTrianglesRPC(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Cleanup runs after the test context is canceled.
		chain.Shutdown(t.Context())
	})
	return chain.(*trianglesRPC)
}

func writeDaemonReply(t *testing.T, w http.ResponseWriter, result, rpcError any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"result": result, "error": rpcError, "id": nil}); err != nil {
		t.Error(err)
	}
}

// Exercise the HTTP transport and positional arguments used with trianglesd.
// The block bytes and transaction IDs are from the real chain fixture.
// The lookup hash and mempool contents are synthetic.
func TestDaemonRPC(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	chain := newDaemonRPCFixture(t, func(w http.ResponseWriter, request string) {
		var result any
		switch request {
		case "getblockhash 0":
			result = genesisHash
		case "getblockhash 2233190":
			result = hash
		case "getblockchaininfo ":
			result = map[string]any{"chain": "main", "blocks": 2233190, "headers": 2233190, "bestblockhash": hash,
				"difficulty": map[string]float64{"proof-of-work": 1, "proof-of-stake": 2.125}}
		case "getblock \"" + hash + "\",0":
			result = realBlockHex
		case "getblock \"" + hash + "\",1":
			result = map[string]any{"hash": hash, "height": 2233190, "tx": realBlockTxids}
		case "getrawmempool ":
			result = []string{genesisID}
		case "getrawtransaction \"" + genesisID + "\",0":
			result = genesisTx
		default:
			t.Errorf("unexpected RPC: %s", request)
			http.Error(w, "unexpected request", 400)
			return
		}
		writeDaemonReply(t, w, result, nil)
	})
	if err := chain.Initialize(); err != nil {
		t.Fatal(err)
	}
	if chain.GetNetworkName() != "livenet" || chain.IsTestnet() || chain.GetChainParser() == nil {
		t.Fatal("mainnet initialization did not configure the expected network and parser")
	}
	info, err := chain.GetChainInfo()
	if err != nil || info.Difficulty != "2.125" || info.Bestblockhash != hash || info.Blocks != 2233190 {
		t.Fatalf("chain info: %+v, %v", info, err)
	}
	block, err := chain.GetBlock("", 2233190)
	if err != nil {
		t.Fatal(err)
	}
	header, err := chain.GetBlockInfo(hash)
	if err != nil {
		t.Fatal(err)
	}
	if block.Hash != hash || block.Height != header.Height || len(block.Txs) != len(realBlockTxids) || !slices.Equal(header.Txids, realBlockTxids) {
		t.Fatal("raw and verbose block results disagree")
	}
	for i, tx := range block.Txs {
		if tx.Txid != header.Txids[i] {
			t.Fatalf("tx %d mismatch", i)
		}
	}
	ids, err := chain.GetMempoolTransactions()
	if err != nil || len(ids) != 1 || ids[0] != genesisID {
		t.Fatalf("mempool: %v, %v", ids, err)
	}
	tx, err := chain.GetTransactionForMempool(ids[0])
	if err != nil || tx.Txid != ids[0] || tx.Time != 1405500418 {
		t.Fatalf("raw transaction: %v, %v", tx, err)
	}
}

func TestDaemonRejectsWrongGenesis(t *testing.T) {
	chain := newDaemonRPCFixture(t, func(w http.ResponseWriter, request string) {
		if request != "getblockhash 0" {
			t.Errorf("unexpected RPC: %s", request)
			http.Error(w, "unexpected request", 400)
			return
		}
		writeDaemonReply(t, w, strings.Repeat("0", 64), nil)
	})
	if err := chain.Initialize(); err == nil || !strings.Contains(err.Error(), "genesis") {
		t.Fatalf("wrong network: %v", err)
	}
	if chain.GetChainParser() != nil || chain.GetNetworkName() != "" {
		t.Fatal("wrong genesis initialized a network or parser")
	}
}

func TestDaemonRejectsNonMainChainWithMatchingGenesis(t *testing.T) {
	for _, tc := range []struct {
		name      string
		result    any
		rpcError  any
		httpError bool
		wantError string
	}{
		{name: "testnet", result: map[string]any{"chain": "test"}, wantError: "mainnet chain"},
		{name: "regtest", result: map[string]any{"chain": "regtest"}, wantError: "mainnet chain"},
		{name: "unknown", result: map[string]any{"chain": "unknown"}, wantError: "mainnet chain"},
		{name: "empty", result: map[string]any{"chain": ""}, wantError: "mainnet chain"},
		{name: "missing", result: map[string]any{}, wantError: "mainnet chain"},
		{name: "null result", wantError: "mainnet chain"},
		{name: "null chain", result: map[string]any{"chain": nil}, wantError: "mainnet chain"},
		{name: "wrong type", result: map[string]any{"chain": 1}, wantError: "cannot unmarshal"},
		{name: "RPC error", rpcError: map[string]any{"code": -32603, "message": "fixture RPC failure"}, wantError: "fixture RPC failure"},
		{name: "RPC error with main result", result: map[string]any{"chain": "main"}, rpcError: map[string]any{"code": -32603, "message": "fixture RPC failure"}, wantError: "fixture RPC failure"},
		{name: "HTTP failure", httpError: true, wantError: "503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := newDaemonRPCFixture(t, func(w http.ResponseWriter, request string) {
				switch request {
				case "getblockhash 0":
					writeDaemonReply(t, w, genesisHash, nil)
				case "getblockchaininfo ":
					if tc.httpError {
						http.Error(w, "fixture backend unavailable", http.StatusServiceUnavailable)
						return
					}
					writeDaemonReply(t, w, tc.result, tc.rpcError)
				default:
					t.Errorf("unexpected RPC: %s", request)
					http.Error(w, "unexpected request", 400)
				}
			})
			if err := chain.Initialize(); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("wrong network or failed RPC with matching genesis: %v (want %q)", err, tc.wantError)
			}
			if chain.GetChainParser() != nil || chain.GetNetworkName() != "" {
				t.Fatal("rejected daemon initialized a network or parser")
			}
		})
	}
}
