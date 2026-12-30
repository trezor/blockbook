package maza

import (
	"github.com/martinboehm/btcd/wire"
	"github.com/martinboehm/btcutil/chaincfg"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
)

// magic numbers, from MazaCoin's chainparams.cpp pchMessageStart
const (
	MainnetMagic wire.BitcoinNet = 0xdf03b5f8
	TestnetMagic wire.BitcoinNet = 0x01a9fe05
)

// chain parameters
var (
	MainNetParams chaincfg.Params
	TestNetParams chaincfg.Params
)

func init() {
	MainNetParams = chaincfg.MainNetParams
	MainNetParams.Net = MainnetMagic
	MainNetParams.Name = "maza"
	MainNetParams.PubKeyHashAddrID = []byte{50}
	MainNetParams.ScriptHashAddrID = []byte{9}
	MainNetParams.PrivateKeyID = []byte{0xe0}
	MainNetParams.Bech32HRPSegwit = "maza"

	TestNetParams = chaincfg.TestNet3Params
	TestNetParams.Net = TestnetMagic
	TestNetParams.Name = "maza-testnet"
	TestNetParams.PubKeyHashAddrID = []byte{88}
	TestNetParams.ScriptHashAddrID = []byte{188}
	TestNetParams.PrivateKeyID = []byte{0xef}
	TestNetParams.Bech32HRPSegwit = "tmaza"
}

// MazaParser handle
type MazaParser struct {
	*btc.BitcoinLikeParser
	baseparser *bchain.BaseParser
}

// NewMazaParser returns new MazaParser instance
func NewMazaParser(params *chaincfg.Params, c *btc.Configuration) *MazaParser {
	p := &MazaParser{
		BitcoinLikeParser: btc.NewBitcoinLikeParser(params, c),
		baseparser:        &bchain.BaseParser{},
	}
	p.VSizeSupport = true
	return p
}

// GetChainParams contains network parameters for the main MazaCoin network,
// and the test MazaCoin network
func GetChainParams(chain string) *chaincfg.Params {
	if !chaincfg.IsRegistered(&chaincfg.MainNetParams) {
		chaincfg.RegisterBitcoinParams()
	}
	if !chaincfg.IsRegistered(&MainNetParams) {
		err := chaincfg.Register(&MainNetParams)
		if err == nil {
			err = chaincfg.Register(&TestNetParams)
		}
		if err != nil {
			panic(err)
		}
	}
	switch chain {
	case "test":
		return &TestNetParams
	default:
		return &MainNetParams
	}
}
