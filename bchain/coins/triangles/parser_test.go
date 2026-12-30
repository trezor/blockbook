package triangles

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/trezor/blockbook/bchain/coins/btc"
)

// Reconstructed from triangles_v5 v6.2.6.8 LoadBlockIndex. The single
// genesis transaction's ID is the Merkle root asserted in src/main.cpp.
const genesisTx = "01000000023cc653010000000000000000000000000000000000000000000000000000000000000000ffffffff3604ffff001d020f272d6a756c7920313620323031342c2049276d20646568206265736874206d616e672c204920646565656420657421ffffffff0100000000000000000000000000"
const genesisID = "27f77273afc4e7cca700b8564eed9a7cc7ee38e81189a8d57a98bc42f848d51e"
const genesisHeader = "0100000000000000000000000000000000000000000000000000000000000000000000001ed548f842bc987ad5a88911e838eec77c9aed4e56b800a7cce7c4af7372f727023cc653ffff00202b000000"

func decode(t *testing.T, s string) []byte {
	t.Helper()
	data, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestGenesis(t *testing.T) {
	p := newParser(&btc.Configuration{})
	raw := decode(t, genesisTx)
	tx, err := p.ParseTx(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tx.Txid != genesisID || tx.Time != 1405500418 || tx.Hex != genesisTx || len(tx.Vin) != 1 || tx.Vin[0].Coinbase == "" || len(tx.Vout) != 1 {
		t.Fatalf("unexpected genesis transaction: %+v", tx)
	}
	block, err := p.ParseBlock(decode(t, genesisHeader+"01"+genesisTx+"00"))
	if err != nil || len(block.Txs) != 1 || block.Txs[0].Txid != genesisID || block.Time != tx.Time {
		t.Fatalf("genesis block: %+v, %v", block, err)
	}
	packed, err := p.PackTx(tx, 0, tx.Time)
	if err != nil {
		t.Fatal(err)
	}
	got, height, err := p.UnpackTx(packed)
	if err != nil || height != 0 || got.Txid != genesisID || got.Hex != genesisTx {
		t.Fatalf("cached genesis: %+v, %v", got, err)
	}
	for i := range raw {
		if _, err := p.ParseTx(raw[:i]); err == nil {
			t.Fatalf("accepted truncated transaction at %d", i)
		}
	}
	if _, err := p.ParseTx(append(raw, 0)); err == nil {
		t.Fatal("accepted trailing transaction data")
	}
}

func TestTransactionBoundaries(t *testing.T) {
	p := newParser(&btc.Configuration{})
	second := genesisTx[:8] + "033cc653" + genesisTx[16:]
	// Synthetic framing test, not a consensus-valid block.
	base := genesisHeader + "02" + genesisTx + second
	block, err := p.ParseBlock(decode(t, base+"02abcd"))
	if err != nil || len(block.Txs) != 2 || block.Txs[0].Txid != genesisID || block.Txs[1].Txid == genesisID || block.Txs[1].Time != 1405500419 {
		t.Fatalf("transaction boundaries: %+v, %v", block, err)
	}
	for _, suffix := range []string{"", "02ab", "00ab"} {
		if _, err := p.ParseBlock(decode(t, base+suffix)); err == nil {
			t.Fatalf("accepted bad block signature framing %q", suffix)
		}
	}
}

func TestAmountsAndJSON(t *testing.T) {
	p := newParser(&btc.Configuration{})
	amount, err := p.AmountToBigInt("1.000001")
	if err != nil || amount.Int64() != 1000001 {
		t.Fatalf("six-decimal conversion: %v, %v", amount, err)
	}
	data := fmt.Sprintf(`{"hex":"%s","txid":"%s","confirmations":9,"blocktime":1405500420}`, genesisTx, genesisID)
	tx, err := p.ParseTxFromJson([]byte(data))
	if err != nil || tx.Time != 1405500418 || tx.Blocktime != 1405500420 || tx.Confirmations != 9 {
		t.Fatalf("verbose transaction: %+v, %v", tx, err)
	}
}

func TestBlockVerbosity(t *testing.T) {
	for _, n := range []int{0, 1, 2} {
		cmd := &btc.CmdGetBlock{Method: "getblock"}
		cmd.Params.BlockHash = genesisHash
		cmd.Params.Verbosity = n
		data, err := (legacyCodec{}).Marshal(cmd)
		var request struct{ Params []interface{} }
		if err != nil || json.Unmarshal(data, &request) != nil || len(request.Params) != 2 || request.Params[0] != genesisHash || request.Params[1] != float64(n) {
			t.Fatalf("verbosity %d: %s, %v", n, data, err)
		}
	}
}
