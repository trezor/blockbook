package triangles

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/martinboehm/btcutil/base58"
	"github.com/martinboehm/btcutil/chaincfg"
	"github.com/martinboehm/btcutil/hdkeychain"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
)

func addressTestParser(t *testing.T) *parser {
	t.Helper()
	// The upstream decoder recognizes registered versions across coins.
	for _, params := range []*chaincfg.Params{&mainNet, &chaincfg.MainNetParams, &chaincfg.TestNet3Params} {
		if !chaincfg.IsRegistered(params) {
			if err := chaincfg.Register(params); err != nil {
				t.Fatal(err)
			}
		}
	}
	return newParser(&btc.Configuration{XPubMagic: 0x0488b21e, XPubMagicSegwitP2sh: 0x049d7cb2, XPubMagicSegwitNative: 0x04b24746, Slip44: 2223})
}

func TestLegacyAddressFormats(t *testing.T) {
	p := addressTestParser(t)
	hash := bytes.Repeat([]byte{0x42}, 20)
	for _, tc := range []struct {
		version byte
		script  string
	}{
		{65, "76a914" + strings.Repeat("42", 20) + "88ac"},
		{28, "a914" + strings.Repeat("42", 20) + "87"},
	} {
		address := base58.CheckEncode(hash, []byte{tc.version}, mainNet.Base58CksumHasher)
		desc, err := p.GetAddrDescFromAddress(address)
		if err != nil || hex.EncodeToString(desc) != tc.script {
			t.Fatalf("version %d: %x %v", tc.version, desc, err)
		}
		got, searchable, err := p.GetAddressesFromAddrDesc(desc)
		if err != nil || !searchable || len(got) != 1 || got[0] != address {
			t.Fatalf("TRI address round trip: %v %t %v", got, searchable, err)
		}
	}
	// Classic P2PK outputs (including coinstake) still index under the
	// corresponding P2PKH address. Use the public 2223 recovery key.
	p2pk := "2103a6212cad0d8dd17792309c23668ba37aceaf38bbe7e4e6f67e0f4dfeb18579a1ac"
	legacy, err := p.GetAddrDescFromVout(&bchain.Vout{ScriptPubKey: bchain.ScriptPubKey{Hex: p2pk}})
	if err != nil {
		t.Fatal(err)
	}
	got, searchable, err := p.GetAddressesFromAddrDesc(legacy)
	if err != nil || !searchable || len(got) != 1 || got[0] != "TWrw4PfBWQkanfBfEVrAhLkhjyJaMQLNE6" {
		t.Fatalf("P2PK recovery address: %v %t %v", got, searchable, err)
	}
	for _, v := range []byte{0, 5, 111, 196} {
		bad := base58.CheckEncode(hash, []byte{v}, mainNet.Base58CksumHasher)
		if _, err := p.GetAddrDescFromAddress(bad); err == nil {
			t.Errorf("accepted foreign address version %d", v)
		}
	}
	for _, bad := range []string{
		"bc1qrsf2l34jvqnq0lduyz0j5pfu2nkd93nnq0qggn",
		"bc1qqwtn5s8vjnqdzrm0du885c46ypzt05vakmljhasx28shlv5a355sw5exgr",
		"bc1sw50qgdz25j",
		"03a6212cad0d8dd17792309c23668ba37aceaf38bbe7e4e6f67e0f4dfeb18579a1",
		"TWrw4PfBWQkanfBfEVrAhLkhjyJaMQLNE7",
	} {
		if _, err := p.GetAddrDescFromAddress(bad); err == nil {
			t.Errorf("accepted unsupported or malformed address %s", bad)
		}
	}
}

func TestWitnessScriptsDoNotProduceAddresses(t *testing.T) {
	p := addressTestParser(t)
	for _, script := range []string{
		"0014" + strings.Repeat("42", 20),
		"0020" + strings.Repeat("42", 32),
		"5120" + strings.Repeat("42", 32),
		"6002751e",
	} {
		raw := decode(t, script)
		got, searchable, err := p.GetAddressesFromAddrDesc(raw)
		if err != nil || searchable || len(got) != 0 {
			t.Errorf("unsupported witness script %s produced %v %t %v", script, got, searchable, err)
		}
		// Synthetic timestamped output (not a consensus-valid transaction).
		// ParseTx uses the same address-rendering callback as the index.
		txHex := "01000000023cc65301" + strings.Repeat("42", 32) +
			"0000000000ffffffff01e803000000000000" +
			fmt.Sprintf("%02x", len(raw)) + script + "00000000"
		tx, err := p.ParseTx(decode(t, txHex))
		if err != nil || len(tx.Vout) != 1 || tx.Vout[0].ValueSat.Int64() != 1000 ||
			tx.Vout[0].ScriptPubKey.Hex != script || len(tx.Vout[0].ScriptPubKey.Addresses) != 0 {
			t.Fatalf("witness-shaped output: %v, %v", tx, err)
		}
		// The raw script remains intact as transaction evidence.
		vout := &bchain.Vout{ScriptPubKey: bchain.ScriptPubKey{Hex: script}}
		desc, err := p.GetAddrDescFromVout(vout)
		if err != nil || !bytes.Equal(desc, raw) {
			t.Fatalf("raw script changed: %x %v", desc, err)
		}
	}
}

func TestLegacyXpubFormats(t *testing.T) {
	p := addressTestParser(t)
	// Public BIP39 account xpubs from the TRI SDK's 2223 and 2222 fixtures.
	for _, v := range []struct{ xpub, expected string }{
		{"xpub6CfWssXb4brAT8kdwpDM4TAuWXJvrXCed52ZVgkYCprJxgrEFe3etQjLcfxhGVD53kqzbsYXF4SpeMQhSW9FVnZkgGTnqkg6DbNKan9HZmE", "TWrw4PfBWQkanfBfEVrAhLkhjyJaMQLNE6"},
		{"xpub6CEEUYyDWaKtyEVuu6U5VZpAP8jK9aB5z56JEdxoGg9C9MJZno3YgyyiR1SBfq2Bomj53jjqNKWLsBdZ6ZUgLoN239VbdiPbfcfFbWnpFPH", "TDrHzzu8pwHh1i4p2UwCFcQi3ktsBXpDDy"},
	} {
		for _, input := range []string{v.xpub, "pkh(" + v.xpub + "/0/*)"} {
			desc, err := p.ParseXpub(input)
			if err != nil || desc.Type != bchain.P2PKH {
				t.Fatalf("expected legacy descriptor: %v", err)
			}
			scripts, err := p.DeriveAddressDescriptors(desc, 0, []uint32{0})
			if err != nil || len(scripts) != 1 {
				t.Fatalf("derive public fixture: %v", err)
			}
			got, searchable, err := p.GetAddressesFromAddrDesc(scripts[0])
			if err != nil || !searchable || len(got) != 1 || got[0] != v.expected {
				t.Fatalf("derived address: %v %t %v", got, searchable, err)
			}
		}
		payload, _, err := base58.CheckDecode(v.xpub, 4, mainNet.Base58CksumHasher)
		if err != nil {
			t.Fatal(err)
		}
		for _, version := range []string{"049d7cb2", "04b24746", "043587cf"} {
			alternate := base58.CheckEncode(payload, decode(t, version), mainNet.Base58CksumHasher)
			if _, err := p.ParseXpub(alternate); err == nil {
				t.Errorf("accepted alternate extended key version %s", version)
			}
			if _, err := p.ParseXpub("pkh(" + alternate + ")"); err == nil {
				t.Errorf("accepted alternate version inside pkh %s", version)
			}
		}
		for _, input := range []string{"wpkh(" + v.xpub + ")", "sh(wpkh(" + v.xpub + "))", "tr(" + v.xpub + ")", "pkh([12345678/84'/2223'/0']" + v.xpub + ")"} {
			if _, err := p.ParseXpub(input); err == nil {
				t.Errorf("accepted incompatible descriptor")
			}
		}
	}
	// A deterministic synthetic key only; never use for actual funds.
	key, err := hdkeychain.NewMaster(bytes.Repeat([]byte{0x17}, 32), &mainNet)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ParseXpub(key.String()); err == nil {
		t.Error("accepted a synthetic extended private key")
	}
}
