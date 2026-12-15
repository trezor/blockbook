package triangles

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/trezor/blockbook/bchain/coins/btc"
)

// TestRealChainBlocks uses a real block hex captured from the live node
// (height 2233190) and checks the parser against what the daemon itself
// reports: the same txids (proving the timestamp-skip + txid hash is right),
// the same block time, and the same prev hash.
func TestRealChainBlocks(t *testing.T) {
	rawHex, err := os.ReadFile("/tmp/real_block_hex.txt")
	if err != nil {
		t.Skip("no real block hex")
	}
	raw, err := hex.DecodeString(strings.TrimSpace(string(rawHex)))
	if err != nil {
		t.Fatal(err)
	}
	p := newParser(&btc.Configuration{})
	block, err := p.ParseBlock(raw)
	if err != nil {
		t.Fatalf("ParseBlock: %v", err)
	}
	if len(block.Txs) == 0 {
		t.Fatal("no txs")
	}
	t.Logf("block txs=%d time=%d prev=%s", len(block.Txs), block.Time, block.Prev)

	// expected values from: triangles-cli getblock <hash> 1
	wantTxids := []string{
		"35b81ff3415046aee3e426d1e10e4a5ee1acacb46bd3d7d516911ad4b9cf3b12",
		"6c4a2a509dc78134d3b66699690ce227cc11e6923f3cb8e3ef94646d67b77d00",
	}
	if len(block.Txs) != len(wantTxids) {
		t.Fatalf("tx count %d, want %d", len(block.Txs), len(wantTxids))
	}
	for i, tx := range block.Txs {
		t.Logf("  txid[%d]=%s", i, tx.Txid)
		if tx.Txid != wantTxids[i] {
			t.Fatalf("tx %d txid %s != daemon %s", i, tx.Txid, wantTxids[i])
		}
		if len(tx.Vin) == 0 || len(tx.Vout) == 0 {
			t.Fatalf("tx %d missing vin/vout", i)
		}
	}
	if block.Time != 1797332456 {
		t.Fatalf("block time %d != 1797332456", block.Time)
	}
	if block.Prev != "9c1fd8a746896f039a17a1cd4c8991795e4f81d799fd2eeb42196c469fc3de2e" {
		t.Fatalf("prev %s wrong", block.Prev)
	}
	b, _ := json.Marshal(block)
	if len(b) < 100 {
		t.Fatal("block json too small")
	}
}
