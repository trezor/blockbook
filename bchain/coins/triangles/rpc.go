package triangles

import (
	"encoding/json"
	"errors"

	"github.com/martinboehm/btcutil/chaincfg"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
)

const genesisHash = "7e7a6e4dd5fe895106fca912dfbacaeaf2a89e76c6a588df8ff96e0e18b96021"

type trianglesRPC struct {
	*btc.BitcoinRPC
}

// legacyCodec preserves integer getblock verbosity. The V1 marshaler normally
// turns 1 into true, which Triangles interprets as full transaction objects.
type legacyCodec struct {
	btc.JSONMarshalerV1
}

func (c legacyCodec) Marshal(v interface{}) ([]byte, error) {
	if cmd, ok := v.(*btc.CmdGetBlock); ok {
		return c.JSONMarshalerV1.Marshal(&struct {
			Method string
			Params []interface{}
		}{cmd.Method, []interface{}{cmd.Params.BlockHash, cmd.Params.Verbosity}})
	}
	return c.JSONMarshalerV1.Marshal(v)
}

// NewTrianglesRPC configures the mainnet daemon's positional RPC interface.
func NewTrianglesRPC(config json.RawMessage, pushHandler func(bchain.NotificationType)) (bchain.BlockChain, error) {
	base, err := btc.NewBitcoinRPC(config, pushHandler)
	if err != nil {
		return nil, err
	}
	b := &trianglesRPC{base.(*btc.BitcoinRPC)}
	b.RPCMarshaler = legacyCodec{}
	b.ParseBlocks = true
	b.ChainConfig.MinimumCoinbaseConfirmations = 7
	b.ChainConfig.SupportsEstimateSmartFee = false
	b.ChainConfig.SupportsEstimateFee = false
	return b, nil
}

func (b *trianglesRPC) Initialize() error {
	hash, err := b.GetBlockHash(0)
	if err != nil {
		return err
	}
	if hash != genesisHash {
		return errors.New("triangles: expected mainnet genesis hash")
	}
	// Classic mainnet and testnet share a genesis hash. Verify the daemon's
	// explicit network before configuring a mainnet parser.
	info, err := b.GetChainInfo()
	if err != nil {
		return err
	}
	if info.Chain != "main" {
		return errors.New("triangles: expected mainnet chain")
	}
	if !chaincfg.IsRegistered(&mainNet) {
		if err := chaincfg.Register(&mainNet); err != nil {
			return err
		}
	}
	b.Parser = newParser(b.ChainConfig)
	b.Testnet = false
	b.Network = "livenet"
	return nil
}

// GetChainInfo exposes the staking difficulty from the daemon's two-value object.
func (b *trianglesRPC) GetChainInfo() (*bchain.ChainInfo, error) {
	var res struct {
		Error  *bchain.RPCError
		Result struct {
			Chain         string
			Blocks        int
			Headers       int
			Bestblockhash string
			Timeoffset    float64
			Errors        string
			Difficulty    struct {
				Stake json.Number `json:"proof-of-stake"`
			}
		}
	}
	if err := b.Call(&btc.CmdGetBlockChainInfo{Method: "getblockchaininfo"}, &res); err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, res.Error
	}
	r := res.Result
	return &bchain.ChainInfo{
		Chain:         r.Chain,
		Blocks:        r.Blocks,
		Headers:       r.Headers,
		Bestblockhash: r.Bestblockhash,
		Difficulty:    r.Difficulty.Stake.String(),
		Timeoffset:    r.Timeoffset,
		Warnings:      r.Errors,
	}, nil
}
