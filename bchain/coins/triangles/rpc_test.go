package triangles

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// Exercise the HTTP transport and positional arguments used with trianglesd.
// The block bytes and transaction IDs are from the real chain fixture.
// The lookup hash and mempool contents are synthetic.
func TestDaemonRPC(t *testing.T) {
	hash := strings.Repeat("ab", 32)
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
		var result any
		switch req.Method + " " + strings.Join(params, ",") {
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
			t.Errorf("unexpected RPC: %s %s", req.Method, params)
			http.Error(w, "unexpected request", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"result": result, "error": nil, "id": nil}); err != nil {
			t.Error(err)
		}
	}))
	defer daemon.Close()
	cfg, err := json.Marshal(map[string]any{"rpc_url": daemon.URL, "rpc_timeout": 5})
	if err != nil {
		t.Fatal(err)
	}
	chain, err := NewTrianglesRPC(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Shutdown(t.Context())
	if err := chain.Initialize(); err != nil {
		t.Fatal(err)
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
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"result": strings.Repeat("0", 64), "error": nil, "id": nil})
	}))
	defer daemon.Close()
	cfg, err := json.Marshal(map[string]any{"rpc_url": daemon.URL, "rpc_timeout": 5})
	if err != nil {
		t.Fatal(err)
	}
	chain, err := NewTrianglesRPC(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Shutdown(t.Context())
	if err := chain.Initialize(); err == nil || !strings.Contains(err.Error(), "genesis") {
		t.Fatalf("wrong network: %v", err)
	}
}
