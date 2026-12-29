// Package triangles indexes mainnet transactions with a timestamp after the version.
package triangles

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/martinboehm/btcd/chaincfg/chainhash"
	"github.com/martinboehm/btcd/wire"
	"github.com/martinboehm/btcutil"
	"github.com/martinboehm/btcutil/base58"
	"github.com/martinboehm/btcutil/chaincfg"
	"github.com/martinboehm/btcutil/hdkeychain"
	"github.com/martinboehm/btcutil/txscript"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
)

var mainNet = func() chaincfg.Params {
	p := chaincfg.MainNetParams
	p.Name = "triangles"
	p.Net = 0x05223570
	p.PubKeyHashAddrID = []byte{65}
	p.ScriptHashAddrID = []byte{28}
	p.Bech32HRPSegwit = ""
	return p
}()

type parser struct {
	*btc.BitcoinLikeParser
}

func newParser(c *btc.Configuration) *parser {
	p := btc.NewBitcoinLikeParser(&mainNet, c)
	p.AmountDecimalPoint = 6
	legacyOutputScriptToAddresses := p.OutputScriptToAddressesFunc
	p.OutputScriptToAddressesFunc = func(script []byte) ([]string, bool, error) {
		// Classic has no SegWit or Taproot. Preserve the raw script without
		// inventing a Bitcoin address for a witness-shaped TRI output.
		if txscript.IsWitnessProgram(script) {
			return []string{}, false, nil
		}
		return legacyOutputScriptToAddresses(script)
	}
	return &parser{p}
}

// GetAddrDescFromAddress accepts only Classic mainnet Base58Check addresses.
// btcutil.DecodeAddress recognizes versions from all registered networks.
func (p *parser) GetAddrDescFromAddress(address string) (bchain.AddressDescriptor, error) {
	if len(address) != 34 {
		return nil, errors.New("triangles: expected mainnet Base58Check address")
	}
	payload, version, err := base58.CheckDecode(address, mainNet.AddressMagicLen, mainNet.Base58CksumHasher)
	if err != nil || len(payload) != 20 {
		return nil, errors.New("triangles: invalid Base58Check address")
	}
	var decoded btcutil.Address
	switch {
	case bytes.Equal(version, mainNet.PubKeyHashAddrID):
		decoded, err = btcutil.NewAddressPubKeyHash(payload, &mainNet)
	case bytes.Equal(version, mainNet.ScriptHashAddrID):
		decoded, err = btcutil.NewAddressScriptHashFromHash(payload, &mainNet)
	default:
		return nil, errors.New("triangles: unexpected mainnet address version")
	}
	if err != nil {
		return nil, err
	}
	return txscript.PayToAddrScript(decoded)
}

// ParseXpub limits BitcoinLikeParser's descriptor support to TRI's legacy
// BIP44 P2PKH public derivation. An xpub cannot attest its original coin path.
func (p *parser) ParseXpub(xpub string) (*bchain.XpubDescriptor, error) {
	descriptor, err := p.BitcoinLikeParser.ParseXpub(xpub)
	if err != nil {
		return nil, err
	}
	key, ok := descriptor.ExtKey.(*hdkeychain.ExtendedKey)
	if !ok || key.IsPrivate() || key.Version() != binary.BigEndian.Uint32(mainNet.HDPublicKeyID[:]) ||
		descriptor.Type != bchain.P2PKH || descriptor.Bip != "44" {
		return nil, errors.New("triangles: expected legacy BIP44 public descriptor")
	}
	return descriptor, nil
}

// readTx skips nTime only for btcd's legacy decoder. Hash the complete
// original serialization, including nTime, and leave the next tx untouched.
func (p *parser) readTx(raw []byte, addresses bool) (bchain.Tx, int, error) {
	if len(raw) < 8 {
		return bchain.Tx{}, 0, io.ErrUnexpectedEOF
	}
	body := bytes.NewReader(raw[8:])
	var msg wire.MsgTx
	if err := msg.DeserializeNoWitness(io.MultiReader(bytes.NewReader(raw[:4]), body)); err != nil {
		return bchain.Tx{}, 0, err
	}
	n := len(raw) - body.Len()
	tx := p.TxFromMsgTx(&msg, addresses)
	tx.Time = int64(binary.LittleEndian.Uint32(raw[4:8]))
	tx.Txid = chainhash.DoubleHashH(raw[:n]).String()
	return tx, n, nil
}

func (p *parser) ParseTx(raw []byte) (*bchain.Tx, error) {
	tx, n, err := p.readTx(raw, true)
	if err != nil {
		return nil, err
	}
	if n != len(raw) {
		return nil, errors.New("triangles: trailing transaction bytes")
	}
	tx.Hex = hex.EncodeToString(raw)
	return &tx, nil
}

func (p *parser) ParseBlock(raw []byte) (*bchain.Block, error) {
	r := bytes.NewReader(raw)
	var header wire.BlockHeader
	if err := header.Deserialize(r); err != nil {
		return nil, err
	}
	count, err := wire.ReadVarInt(r, 0)
	if err != nil {
		return nil, err
	}
	if count == 0 || count > uint64(r.Len()/14) {
		return nil, errors.New("triangles: invalid transaction count")
	}
	block := &bchain.Block{
		BlockHeader: bchain.BlockHeader{
			Prev: header.PrevBlock.String(),
			Size: len(raw),
			Time: header.Timestamp.Unix(),
		},
	}
	for i := uint64(0); i < count; i++ {
		tx, n, err := p.readTx(raw[len(raw)-r.Len():], false)
		if err != nil {
			return nil, err
		}
		if _, err := r.Seek(int64(n), io.SeekCurrent); err != nil {
			return nil, err
		}
		block.Txs = append(block.Txs, tx)
	}
	// CBlock serializes the block signature as a byte vector, even when empty.
	size, err := wire.ReadVarInt(r, 0)
	if err != nil {
		return nil, err
	}
	if size != uint64(r.Len()) {
		return nil, errors.New("triangles: invalid block signature length")
	}
	return block, nil
}

// TxToJSON omits scriptPubKey.hex. Decode the raw bytes to recover scripts.
func (p *parser) ParseTxFromJson(data json.RawMessage) (*bchain.Tx, error) {
	var meta bchain.Tx
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(meta.Hex)
	if err != nil {
		return nil, err
	}
	tx, err := p.ParseTx(raw)
	if err != nil {
		return nil, err
	}
	if tx.Txid != meta.Txid {
		return nil, errors.New("triangles: transaction ID mismatch")
	}
	tx.Confirmations = meta.Confirmations
	tx.Blocktime = meta.Blocktime
	tx.BlockHeight = meta.BlockHeight
	return tx, nil
}

// Use the protobuf cache to avoid BitcoinLikeParser.UnpackTx re-parsing
// the timestamped serialization as a Bitcoin transaction.
func (p *parser) PackTx(tx *bchain.Tx, height uint32, blockTime int64) ([]byte, error) {
	return p.BaseParser.PackTx(tx, height, blockTime)
}

func (p *parser) UnpackTx(buf []byte) (*bchain.Tx, uint32, error) {
	tx, height, err := p.BaseParser.UnpackTx(buf)
	if err != nil {
		return nil, 0, err
	}
	// BaseParser defaults Time to Blocktime. TRI serializes an independent
	// nTime after the version, which is preserved in the cached raw hex.
	if len(tx.Hex) < 16 {
		return nil, 0, errors.New("triangles: missing cached timestamp")
	}
	timestamp, err := hex.DecodeString(tx.Hex[8:16])
	if err != nil {
		return nil, 0, err
	}
	tx.Time = int64(binary.LittleEndian.Uint32(timestamp))
	return tx, height, nil
}
