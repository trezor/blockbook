package triangles

import (
	"math/big"
	"testing"

	"github.com/trezor/blockbook/bchain/coins/btc"
)

// TRI7's public historical signature corpus at 30cf7501399512f7871c673979aa1a0bb2894e5e,
// signatures[2], records a strict-DER P2PKH spend at height 9532 and its
// previous transaction. This is archival wire evidence, not a chain-tip or
// consensus-validity test. Expected IDs, amounts and addresses independently
// calculated from the original timestamped bytes.
const historicalPrevTx = "010000000694ce53029789fd006bdecf0dffc1aa558d856e8682b847d94e8084e10b8ba4362a9929bc01000000484730" +
	"44022042944efe7cd2651070253571d85b9d82f43334e751e634df709dce71880da8ce02203913e4b68b708e1fcc3379" +
	"50b54ac73b72c046e7f55129de1d28cd8c7e039d1a01ffffffff706b10b05eadb51083e7ff98f26a62117fa8a9e02049" +
	"c565ee70e09887535ee9020000004a493046022100a0f209e0744d01c888ecbf088286c9c589d6a665ec3bd8b3474420" +
	"aa294b9403022100a9968018114a32b14b528b74b5256a85aced7d1619d71731b51a874be58c47ba01ffffffff02f9b7" +
	"0d00000000001976a9146f287d45fe77b855c8c8faa195d205cec4eef57588aca3c66400000000001976a914c738263d" +
	"1f4fc4a0914786fbce184039ae83cf8d88ac00000000"
const historicalSpendTx = "010000000e41d2530142c8c228d5e7fa453c4e278ca68fa8618bb5b654e95553c687131d536591d3ef000000006b4830" +
	"450221009f4f077499b75f49b96b538f1a40c8134e2fb72e31853801341f43072499d390022018963a2e9a36520e4089" +
	"1cbcb183eee96a4bf98e231debf56e411dfe2092b256012103c332d001161ffa95a92f632056c93418f75bdefad4ba85" +
	"b0bc7aee1c8d9aab6effffffff02521b0300000000001976a914c39d17f96f2e5b36982bd4190156ee05a25e160088ac" +
	"439c0a00000000001976a914d8e89adee23fc46edd8be19b6bc4d8c99ed3eb1188ac00000000"

func TestHistoricalP2PKHSpendAndCache(t *testing.T) {
	p := newParser(&btc.Configuration{})
	prev, err := p.ParseTx(decode(t, historicalPrevTx))
	if err != nil || prev.Txid != "efd39165531d1387c65355e954b6b58b61a88fa68c274e3c45fae7d528c2c842" ||
		prev.Time != 1406047238 || len(prev.Vin) != 2 || len(prev.Vout) != 2 ||
		prev.Vout[0].ValueSat.Int64() != 899065 {
		t.Fatalf("previous transaction: %+v, %v", prev, err)
	}
	spend, err := p.ParseTx(decode(t, historicalSpendTx))
	if err != nil || spend.Txid != "0c631743f634278b3cf2509aeb0146446479d19f38aba413b76f08d9919d66e3" ||
		spend.Time != 1406288142 || len(spend.Vin) != 1 || len(spend.Vout) != 2 ||
		spend.Vin[0].Txid != prev.Txid || spend.Vin[0].Vout != 0 {
		t.Fatalf("spending transaction: %+v, %v", spend, err)
	}
	wantAddresses := []string{"TToWxXMEq8EjReiGP5MvCKVuciUjQSi69J", "TVk7cAr2WvFHzZ7SFyAtfs6ktoe1G1ojT6"}
	wantAmounts := []int64{203602, 695363}
	fee := new(big.Int).Set(&prev.Vout[0].ValueSat)
	for i, output := range spend.Vout {
		if output.ValueSat.Int64() != wantAmounts[i] || len(output.ScriptPubKey.Addresses) != 1 ||
			output.ScriptPubKey.Addresses[0] != wantAddresses[i] {
			t.Fatalf("output %d: %+v", i, output)
		}
		fee.Sub(fee, &output.ValueSat)
	}
	if fee.Int64() != 100 || p.AmountToDecimalString(fee) != "0.0001" {
		t.Fatalf("fee: %s atomic units (%s TRI)", fee.String(), p.AmountToDecimalString(fee))
	}
	// A synthetic distinct block time exposes cache timestamp substitution;
	// the actual transaction time must survive the protobuf round trip.
	const blockTime = 1406288200
	packed, err := p.PackTx(spend, 9532, blockTime)
	if err != nil {
		t.Fatal(err)
	}
	got, height, err := p.UnpackTx(packed)
	if err != nil || height != 9532 || got.Time != spend.Time || got.Blocktime != blockTime ||
		got.Txid != spend.Txid || got.Hex != historicalSpendTx || len(got.Vout) != 2 ||
		got.Vout[0].ValueSat.Int64() != wantAmounts[0] || got.Vout[1].ValueSat.Int64() != wantAmounts[1] {
		t.Fatalf("cached transaction: %+v, height=%d, err=%v", got, height, err)
	}
	// Reject a malformed cache record with no complete transaction timestamp.
	spend.Hex = "01000000"
	packed, err = p.BaseParser.PackTx(spend, 9532, blockTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.UnpackTx(packed); err == nil {
		t.Fatal("accepted cache record with incomplete timestamp")
	}
}
