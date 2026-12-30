package triangles

import (
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/trezor/blockbook/bchain/coins/btc"
)

// Block 2233190 as served by the live mainnet daemon (triangles-cli getblock
// <hash> 0). Embedded so the test runs in CI against real chain bytes rather
// than skipping on a missing fixture file.
const realBlockHex = "010000002edec39f466c1942eb2efd99d7814f5e7991894ccda1179a036f8946a7d81f9cb998e5061b24b1799120221a" +
	"84081d864c4c0164a9a48ea6d81f1199b0d525f4e81d216b36b6021f000000000201000000e81d216b01000000000000" +
	"0000000000000000000000000000000000000000000000000000ffffffff0403661322ffffffff010000000000000000" +
	"000000000001000000e81d216b02ddee3afa34cc5872c00d385e734b598d01aa950b3b1fd9449e670c6f5ae861160100" +
	"000048473044022004b8c21b75a4b627be285ad72cd55c7ad16fd58566091d5677299f724e14f0b502202f0c84a38f99" +
	"8854e67b60175deb094d89814b8b006ffe1eed8313dd1c7549c601ffffffff05e93fc7e1827527585bd2552b676bc73a" +
	"ee22f12bc9ab29a879769556b5ccb70100000049483045022100e8a900e5efd6dedd7bc50a09323b46b78f2bedeabfa3" +
	"5478178fd708f90a73d902201ab03e7321e29b38227a50a22d1a3cb2310500c33e9ab16b387bdaa34423d78701ffffff" +
	"ff02000000000000000000b3345b0100000000232103a813ea4a61dbc784092834810ad8f2661c0d972f0c884ce8eb73" +
	"53a284139a73ac00000000463044022064d31fe82344ba86fa5dd4f765ae209d5cd8d97a6e2338571cb0ec70bb796371" +
	"022017f86328f269339617608764bb78a63251c9e7f8213a7320b91c6fd30aeb89f0"

// The daemon's own getblock <hash> 1 answer for the same block.
var realBlockTxids = []string{
	"35b81ff3415046aee3e426d1e10e4a5ee1acacb46bd3d7d516911ad4b9cf3b12",
	"6c4a2a509dc78134d3b66699690ce227cc11e6923f3cb8e3ef94646d67b77d00",
}

// TestRealChainBlocks validates the parser against bytes the daemon actually
// produced: equal txids prove the nTime skip and the txid hash over the full
// original serialization, and the header values prove the block framing.
func TestRealChainBlocks(t *testing.T) {
	raw, err := hex.DecodeString(realBlockHex)
	if err != nil {
		t.Fatal(err)
	}
	p := newParser(&btc.Configuration{})
	block, err := p.ParseBlock(raw)
	if err != nil {
		t.Fatalf("ParseBlock: %v", err)
	}
	if len(block.Txs) != len(realBlockTxids) {
		t.Fatalf("tx count %d, want %d", len(block.Txs), len(realBlockTxids))
	}
	for i, tx := range block.Txs {
		if tx.Txid != realBlockTxids[i] {
			t.Fatalf("tx %d txid %s != daemon %s", i, tx.Txid, realBlockTxids[i])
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
	if b, err := json.Marshal(block); err != nil || len(b) < 100 {
		t.Fatalf("block json: %v (%d bytes)", err, len(b))
	}
}
