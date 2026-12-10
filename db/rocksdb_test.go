//go:build unittest

package db

import (
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	vlq "github.com/bsm/go-vlq"
	"github.com/juju/errors"
	"github.com/linxGnu/grocksdb"
	"github.com/martinboehm/btcutil/chaincfg"
	"github.com/stretchr/testify/require"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/bch"
	"github.com/trezor/blockbook/bchain/coins/btc"
	"github.com/trezor/blockbook/common"
	"github.com/trezor/blockbook/tests/dbtestdata"
)

// simplified explanation of signed varint packing, used in many index data structures
// for number n, the packing is: 2*n if n>=0 else 2*(-n)-1
// takes only 1 byte if abs(n)<127

func TestMain(m *testing.M) {
	c := m.Run()
	chaincfg.ResetParams()
	os.Exit(c)
}

type testBitcoinParser struct {
	*btc.BitcoinParser
}

func bitcoinTestnetParser() *btc.BitcoinParser {
	return btc.NewBitcoinParser(
		btc.GetChainParams("test"),
		&btc.Configuration{BlockAddressesToKeep: 1})
}

func bcashTestnetParser() *bch.BCashParser {
	parser, err := bch.NewBCashParser(
		bch.GetChainParams("test"),
		&btc.Configuration{BlockAddressesToKeep: 1})
	if err != nil {
		panic(err)
	}
	return parser
}

func setupRocksDB(t testing.TB, p bchain.BlockChainParser) *RocksDB {
	// the contract cache is package-level, so entries cached by a previous
	// test's database would leak into this one
	cachedContracts.reset()
	tmp, err := os.MkdirTemp("", "testdb")
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewRocksDB(tmp, 100000, -1, p, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	is, err := d.LoadInternalState(&common.Config{CoinName: "coin-unittest"})
	if err != nil {
		t.Fatal(err)
	}
	d.SetInternalState(is)
	return d
}

func getRocksDb(parser bchain.BlockChainParser, extendedIndex bool, t *testing.T) *RocksDB {
	db := setupRocksDB(t, parser)
	db.extendedIndex = extendedIndex
	return db
}

func (d *RocksDB) setCoinShortcut(coinShortcut string) *RocksDB {
	d.is.CoinShortcut = coinShortcut
	return d
}

func closeAndDestroyRocksDB(t testing.TB, d *RocksDB) {
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(d.path)
}

func assertBulkConnectReleased(t *testing.T, bc *BulkConnect) {
	t.Helper()
	if bc.d != nil {
		t.Fatal("expected BulkConnect RocksDB handle to be released")
	}
	if bc.bulkAddresses != nil {
		t.Fatal("expected bulkAddresses cache to be released")
	}
	if bc.bulkAddressesCount != 0 {
		t.Fatal("expected bulkAddressesCount to be reset")
	}
	if bc.ethBlockTxs != nil {
		t.Fatal("expected ethBlockTxs cache to be released")
	}
	if bc.txAddressesMap != nil {
		t.Fatal("expected txAddressesMap cache to be released")
	}
	if bc.blockFilters != nil {
		t.Fatal("expected blockFilters cache to be released")
	}
	if bc.balances != nil {
		t.Fatal("expected balances cache to be released")
	}
	if bc.addressContracts != nil {
		t.Fatal("expected addressContracts cache to be released")
	}
	if bc.bulkStats != (bulkConnectStats{}) {
		t.Fatal("expected bulkStats to be reset")
	}
	if bc.bulkHotness != (bulkHotnessStats{}) {
		t.Fatal("expected bulkHotness to be reset")
	}
}

func inputAddressToPubKeyHexWithLength(addr string, t *testing.T, d *RocksDB) string {
	h := dbtestdata.AddressToPubKeyHex(addr, d.chainParser)
	return hex.EncodeToString([]byte{byte(len(h) / 2)}) + h
}

func addressToPubKeyHexWithLength(addr string, t *testing.T, d *RocksDB) string {
	h := dbtestdata.AddressToPubKeyHex(addr, d.chainParser)
	return hex.EncodeToString([]byte{byte(len(h))}) + h
}

func spentAddressToPubKeyHexWithLength(addr string, t *testing.T, d *RocksDB) string {
	h := dbtestdata.AddressToPubKeyHex(addr, d.chainParser)
	return hex.EncodeToString([]byte{byte(len(h) + 1)}) + h
}

func bigintToHex(i *big.Int) string {
	b := make([]byte, maxPackedBigintBytes)
	l := packBigint(i, b)
	return hex.EncodeToString(b[:l])
}

func varuintToHex(i uint) string {
	b := make([]byte, vlq.MaxLen64)
	l := vlq.PutUint(b, uint64(i))
	return hex.EncodeToString(b[:l])
}

func uintToHex(i uint32) string {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, i)
	return hex.EncodeToString(buf)
}

func hexToBytes(h string) []byte {
	b, _ := hex.DecodeString(h)
	return b
}

func addressKeyHex(a string, height uint32, d *RocksDB) string {
	return dbtestdata.AddressToPubKeyHex(a, d.chainParser) + uintToHex(^height)
}

func txIndexesHex(tx string, indexes []int32) string {
	buf := make([]byte, vlq.MaxLen32)
	for i, index := range indexes {
		index <<= 1
		if i == len(indexes)-1 {
			index |= 1
		}
		l := packVarint32(index, buf)
		tx += hex.EncodeToString(buf[:l])
	}
	return tx
}

// keyPair is used to compare given key value in DB with expected
// for more complicated compares it is possible to specify CompareFunc
type keyPair struct {
	Key, Value  string
	CompareFunc func(string) bool
}

func compareFuncBlockAddresses(t *testing.T, v string, expected []string) bool {
	for _, e := range expected {
		lb := len(v)
		v = strings.Replace(v, e, "", 1)
		if lb == len(v) {
			t.Error(e, " not found in ", v)
			return false
		}
	}
	if len(v) != 0 {
		t.Error("not expected content ", v)
	}
	return len(v) == 0
}

func checkColumn(d *RocksDB, col int, kp []keyPair) error {
	sort.Slice(kp, func(i, j int) bool {
		return kp[i].Key < kp[j].Key
	})
	it := d.db.NewIteratorCF(d.ro, d.cfh[col])
	defer it.Close()
	i := 0
	for it.SeekToFirst(); it.Valid(); it.Next() {
		key := hex.EncodeToString(it.Key().Data())
		if i >= len(kp) {
			return errors.Errorf("Expected less rows in column %v, superfluous key %v", cfNames[col], key)
		}
		if key != kp[i].Key {
			return errors.Errorf("Incorrect key %v found in column %v row %v, expecting %v", key, cfNames[col], i, kp[i].Key)
		}
		val := hex.EncodeToString(it.Value().Data())
		var valOK bool
		if kp[i].CompareFunc == nil {
			valOK = val == kp[i].Value
		} else {
			valOK = kp[i].CompareFunc(val)
		}
		if !valOK {
			return errors.Errorf("Incorrect value %v found in column %v row %v key %v, expecting %v", val, cfNames[col], i, key, kp[i].Value)
		}
		i++
	}
	if i != len(kp) {
		return errors.Errorf("Expected more rows in column %v: got %v, expected %v", cfNames[col], i, len(kp))
	}
	return nil
}

func verifyAfterBitcoinTypeBlock1(t *testing.T, d *RocksDB, afterDisconnect bool) {
	if err := checkColumn(d, cfHeight, []keyPair{
		{
			"000370d5",
			"0000000076fbbed90fd75b0e18856aa35baa984e9c9d444cf746ad85e94e2997" + uintToHex(1521515026) + varuintToHex(2) + varuintToHex(1234567),
			nil,
		},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}
	// the vout is encoded as signed varint, i.e. value * 2 for non negative values
	if err := checkColumn(d, cfAddresses, []keyPair{
		{addressKeyHex(dbtestdata.Addr1, 225493, d), txIndexesHex(dbtestdata.TxidB1T1, []int32{0}), nil},
		{addressKeyHex(dbtestdata.Addr2, 225493, d), txIndexesHex(dbtestdata.TxidB1T1, []int32{1, 2}), nil},
		{addressKeyHex(dbtestdata.Addr3, 225493, d), txIndexesHex(dbtestdata.TxidB1T2, []int32{0}), nil},
		{addressKeyHex(dbtestdata.Addr4, 225493, d), txIndexesHex(dbtestdata.TxidB1T2, []int32{1}), nil},
		{addressKeyHex(dbtestdata.Addr5, 225493, d), txIndexesHex(dbtestdata.TxidB1T2, []int32{2}), nil},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}
	if err := checkColumn(d, cfTxAddresses, []keyPair{
		{
			dbtestdata.TxidB1T1,
			varuintToHex(225493) +
				"00" +
				"03" +
				addressToPubKeyHexWithLength(dbtestdata.Addr1, t, d) + bigintToHex(dbtestdata.SatB1T1A1) +
				addressToPubKeyHexWithLength(dbtestdata.Addr2, t, d) + bigintToHex(dbtestdata.SatB1T1A2) +
				addressToPubKeyHexWithLength(dbtestdata.Addr2, t, d) + bigintToHex(dbtestdata.SatB1T1A2),
			nil,
		},
		{
			dbtestdata.TxidB1T2,
			varuintToHex(225493) +
				"00" +
				"03" +
				addressToPubKeyHexWithLength(dbtestdata.Addr3, t, d) + bigintToHex(dbtestdata.SatB1T2A3) +
				addressToPubKeyHexWithLength(dbtestdata.Addr4, t, d) + bigintToHex(dbtestdata.SatB1T2A4) +
				addressToPubKeyHexWithLength(dbtestdata.Addr5, t, d) + bigintToHex(dbtestdata.SatB1T2A5),
			nil,
		},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}
	if err := checkColumn(d, cfAddressBalance, []keyPair{
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr1, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB1T1A1) +
				dbtestdata.TxidB1T1 + varuintToHex(0) + varuintToHex(225493) + bigintToHex(dbtestdata.SatB1T1A1),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr2, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB1T1A2Double) +
				dbtestdata.TxidB1T1 + varuintToHex(1) + varuintToHex(225493) + bigintToHex(dbtestdata.SatB1T1A2) +
				dbtestdata.TxidB1T1 + varuintToHex(2) + varuintToHex(225493) + bigintToHex(dbtestdata.SatB1T1A2),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr3, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB1T2A3) +
				dbtestdata.TxidB1T2 + varuintToHex(0) + varuintToHex(225493) + bigintToHex(dbtestdata.SatB1T2A3),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr4, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB1T2A4) +
				dbtestdata.TxidB1T2 + varuintToHex(1) + varuintToHex(225493) + bigintToHex(dbtestdata.SatB1T2A4),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr5, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB1T2A5) +
				dbtestdata.TxidB1T2 + varuintToHex(2) + varuintToHex(225493) + bigintToHex(dbtestdata.SatB1T2A5),
			nil,
		},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}

	var blockTxsKp []keyPair
	if afterDisconnect {
		blockTxsKp = []keyPair{}
	} else {
		blockTxsKp = []keyPair{
			{
				"000370d5",
				dbtestdata.TxidB1T1 + "00" + dbtestdata.TxidB1T2 + "00",
				nil,
			},
		}
	}

	if err := checkColumn(d, cfBlockTxs, blockTxsKp); err != nil {
		{
			t.Fatal(err)
		}
	}
}

func verifyAfterBitcoinTypeBlock2(t *testing.T, d *RocksDB) {
	if err := checkColumn(d, cfHeight, []keyPair{
		{
			"000370d5",
			"0000000076fbbed90fd75b0e18856aa35baa984e9c9d444cf746ad85e94e2997" + uintToHex(1521515026) + varuintToHex(2) + varuintToHex(1234567),
			nil,
		},
		{
			"000370d6",
			"00000000eb0443fd7dc4a1ed5c686a8e995057805f9a161d9a5a77a95e72b7b6" + uintToHex(1521595678) + varuintToHex(4) + varuintToHex(2345678),
			nil,
		},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}
	if err := checkColumn(d, cfAddresses, []keyPair{
		{addressKeyHex(dbtestdata.Addr1, 225493, d), txIndexesHex(dbtestdata.TxidB1T1, []int32{0}), nil},
		{addressKeyHex(dbtestdata.Addr2, 225493, d), txIndexesHex(dbtestdata.TxidB1T1, []int32{1, 2}), nil},
		{addressKeyHex(dbtestdata.Addr3, 225493, d), txIndexesHex(dbtestdata.TxidB1T2, []int32{0}), nil},
		{addressKeyHex(dbtestdata.Addr4, 225493, d), txIndexesHex(dbtestdata.TxidB1T2, []int32{1}), nil},
		{addressKeyHex(dbtestdata.Addr5, 225493, d), txIndexesHex(dbtestdata.TxidB1T2, []int32{2}), nil},
		{addressKeyHex(dbtestdata.Addr6, 225494, d), txIndexesHex(dbtestdata.TxidB2T2, []int32{^0}) + txIndexesHex(dbtestdata.TxidB2T1, []int32{0}), nil},
		{addressKeyHex(dbtestdata.Addr7, 225494, d), txIndexesHex(dbtestdata.TxidB2T1, []int32{1}), nil},
		{addressKeyHex(dbtestdata.Addr8, 225494, d), txIndexesHex(dbtestdata.TxidB2T2, []int32{0}), nil},
		{addressKeyHex(dbtestdata.Addr9, 225494, d), txIndexesHex(dbtestdata.TxidB2T2, []int32{1}), nil},
		{addressKeyHex(dbtestdata.Addr3, 225494, d), txIndexesHex(dbtestdata.TxidB2T1, []int32{^0}), nil},
		{addressKeyHex(dbtestdata.Addr2, 225494, d), txIndexesHex(dbtestdata.TxidB2T1, []int32{^1}), nil},
		{addressKeyHex(dbtestdata.Addr5, 225494, d), txIndexesHex(dbtestdata.TxidB2T3, []int32{0, ^0}), nil},
		{addressKeyHex(dbtestdata.AddrA, 225494, d), txIndexesHex(dbtestdata.TxidB2T4, []int32{0}), nil},
		{addressKeyHex(dbtestdata.Addr4, 225494, d), txIndexesHex(dbtestdata.TxidB2T2, []int32{^1}), nil},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}
	if err := checkColumn(d, cfTxAddresses, []keyPair{
		{
			dbtestdata.TxidB1T1,
			varuintToHex(225493) +
				"00" +
				"03" +
				addressToPubKeyHexWithLength(dbtestdata.Addr1, t, d) + bigintToHex(dbtestdata.SatB1T1A1) +
				spentAddressToPubKeyHexWithLength(dbtestdata.Addr2, t, d) + bigintToHex(dbtestdata.SatB1T1A2) +
				addressToPubKeyHexWithLength(dbtestdata.Addr2, t, d) + bigintToHex(dbtestdata.SatB1T1A2),
			nil,
		},
		{
			dbtestdata.TxidB1T2,
			varuintToHex(225493) +
				"00" +
				"03" +
				spentAddressToPubKeyHexWithLength(dbtestdata.Addr3, t, d) + bigintToHex(dbtestdata.SatB1T2A3) +
				spentAddressToPubKeyHexWithLength(dbtestdata.Addr4, t, d) + bigintToHex(dbtestdata.SatB1T2A4) +
				spentAddressToPubKeyHexWithLength(dbtestdata.Addr5, t, d) + bigintToHex(dbtestdata.SatB1T2A5),
			nil,
		},
		{
			dbtestdata.TxidB2T1,
			varuintToHex(225494) +
				"02" +
				inputAddressToPubKeyHexWithLength(dbtestdata.Addr3, t, d) + bigintToHex(dbtestdata.SatB1T2A3) +
				inputAddressToPubKeyHexWithLength(dbtestdata.Addr2, t, d) + bigintToHex(dbtestdata.SatB1T1A2) +
				"03" +
				spentAddressToPubKeyHexWithLength(dbtestdata.Addr6, t, d) + bigintToHex(dbtestdata.SatB2T1A6) +
				addressToPubKeyHexWithLength(dbtestdata.Addr7, t, d) + bigintToHex(dbtestdata.SatB2T1A7) +
				hex.EncodeToString([]byte{byte(len(dbtestdata.TxidB2T1Output3OpReturn))}) + dbtestdata.TxidB2T1Output3OpReturn + bigintToHex(dbtestdata.SatZero),
			nil,
		},
		{
			dbtestdata.TxidB2T2,
			varuintToHex(225494) +
				"02" +
				inputAddressToPubKeyHexWithLength(dbtestdata.Addr6, t, d) + bigintToHex(dbtestdata.SatB2T1A6) +
				inputAddressToPubKeyHexWithLength(dbtestdata.Addr4, t, d) + bigintToHex(dbtestdata.SatB1T2A4) +
				"02" +
				addressToPubKeyHexWithLength(dbtestdata.Addr8, t, d) + bigintToHex(dbtestdata.SatB2T2A8) +
				addressToPubKeyHexWithLength(dbtestdata.Addr9, t, d) + bigintToHex(dbtestdata.SatB2T2A9),
			nil,
		},
		{
			dbtestdata.TxidB2T3,
			varuintToHex(225494) +
				"01" +
				inputAddressToPubKeyHexWithLength(dbtestdata.Addr5, t, d) + bigintToHex(dbtestdata.SatB1T2A5) +
				"01" +
				addressToPubKeyHexWithLength(dbtestdata.Addr5, t, d) + bigintToHex(dbtestdata.SatB2T3A5),
			nil,
		},
		{
			dbtestdata.TxidB2T4,
			varuintToHex(225494) +
				"01" + inputAddressToPubKeyHexWithLength("", t, d) + bigintToHex(dbtestdata.SatZero) +
				"02" +
				addressToPubKeyHexWithLength(dbtestdata.AddrA, t, d) + bigintToHex(dbtestdata.SatB2T4AA) +
				addressToPubKeyHexWithLength("", t, d) + bigintToHex(dbtestdata.SatZero),
			nil,
		},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}
	if err := checkColumn(d, cfAddressBalance, []keyPair{
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr1, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB1T1A1) +
				dbtestdata.TxidB1T1 + varuintToHex(0) + varuintToHex(225493) + bigintToHex(dbtestdata.SatB1T1A1),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr2, d.chainParser),
			"02" + bigintToHex(dbtestdata.SatB1T1A2) + bigintToHex(dbtestdata.SatB1T1A2) +
				dbtestdata.TxidB1T1 + varuintToHex(2) + varuintToHex(225493) + bigintToHex(dbtestdata.SatB1T1A2),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr3, d.chainParser),
			"02" + bigintToHex(dbtestdata.SatB1T2A3) + bigintToHex(dbtestdata.SatZero),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr4, d.chainParser),
			"02" + bigintToHex(dbtestdata.SatB1T2A4) + bigintToHex(dbtestdata.SatZero),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr5, d.chainParser),
			"02" + bigintToHex(dbtestdata.SatB1T2A5) + bigintToHex(dbtestdata.SatB2T3A5) +
				dbtestdata.TxidB2T3 + varuintToHex(0) + varuintToHex(225494) + bigintToHex(dbtestdata.SatB2T3A5),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr6, d.chainParser),
			"02" + bigintToHex(dbtestdata.SatB2T1A6) + bigintToHex(dbtestdata.SatZero),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr7, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB2T1A7) +
				dbtestdata.TxidB2T1 + varuintToHex(1) + varuintToHex(225494) + bigintToHex(dbtestdata.SatB2T1A7),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr8, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB2T2A8) +
				dbtestdata.TxidB2T2 + varuintToHex(0) + varuintToHex(225494) + bigintToHex(dbtestdata.SatB2T2A8),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.Addr9, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB2T2A9) +
				dbtestdata.TxidB2T2 + varuintToHex(1) + varuintToHex(225494) + bigintToHex(dbtestdata.SatB2T2A9),
			nil,
		},
		{
			dbtestdata.AddressToPubKeyHex(dbtestdata.AddrA, d.chainParser),
			"01" + bigintToHex(dbtestdata.SatZero) + bigintToHex(dbtestdata.SatB2T4AA) +
				dbtestdata.TxidB2T4 + varuintToHex(0) + varuintToHex(225494) + bigintToHex(dbtestdata.SatB2T4AA),
			nil,
		},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}
	if err := checkColumn(d, cfBlockTxs, []keyPair{
		{
			"000370d6",
			dbtestdata.TxidB2T1 + "02" + dbtestdata.TxidB1T2 + "00" + dbtestdata.TxidB1T1 + "02" +
				dbtestdata.TxidB2T2 + "02" + dbtestdata.TxidB2T1 + "00" + dbtestdata.TxidB1T2 + "02" +
				dbtestdata.TxidB2T3 + "01" + dbtestdata.TxidB1T2 + "04" +
				dbtestdata.TxidB2T4 + "01" + "0000000000000000000000000000000000000000000000000000000000000000" + "00",
			nil,
		},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}
}

type txidIndex struct {
	txid  string
	index int32
}

func verifyGetTransactions(t *testing.T, d *RocksDB, addr string, low, high uint32, wantTxids []txidIndex, wantErr error) {
	gotTxids := make([]txidIndex, 0)
	addToTxids := func(txid string, height uint32, indexes []int32) error {
		for _, index := range indexes {
			gotTxids = append(gotTxids, txidIndex{txid, index})
		}
		return nil
	}
	if err := d.GetTransactions(addr, low, high, addToTxids); err != nil {
		if wantErr == nil || wantErr.Error() != err.Error() {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(gotTxids, wantTxids) {
		t.Errorf("GetTransactions() = %v, want %v", gotTxids, wantTxids)
	}
}

// override PackTx and UnpackTx to default BaseParser functionality
// BitcoinParser uses tx hex which is not available for the test transactions
func (p *testBitcoinParser) PackTx(tx *bchain.Tx, height uint32, blockTime int64) ([]byte, error) {
	return p.BaseParser.PackTx(tx, height, blockTime)
}

func (p *testBitcoinParser) UnpackTx(buf []byte) (*bchain.Tx, uint32, error) {
	return p.BaseParser.UnpackTx(buf)
}

func testTxCache(t *testing.T, d *RocksDB, b *bchain.Block, tx *bchain.Tx) {
	if err := d.PutTx(tx, b.Height, tx.Blocktime); err != nil {
		t.Fatal(err)
	}
	gtx, height, err := d.GetTx(tx.Txid)
	if err != nil {
		t.Fatal(err)
	}
	if b.Height != height {
		t.Fatalf("GetTx: got height %v, expected %v", height, b.Height)
	}
	// Confirmations are not stored in the DB, set them from input tx
	gtx.Confirmations = tx.Confirmations
	if !reflect.DeepEqual(gtx, tx) {
		t.Errorf("GetTx: %+v, want %+v", gtx, tx)
	}
	if err := d.DeleteTx(tx.Txid); err != nil {
		t.Fatal(err)
	}
}

// TestRocksDB_Index_BitcoinType is an integration test probing the whole indexing functionality for BitcoinType chains
// It does the following:
// 1) Connect two blocks (inputs from 2nd block are spending some outputs from the 1st block)
// 2) GetTransactions for various addresses / low-high ranges
// 3) GetBestBlock, GetBlockHash
// 4) Test tx caching functionality
// 5) Disconnect the block 2 using BlockTxs column
// 6) Reconnect block 2 and check
// After each step, the content of DB is examined and any difference against expected state is regarded as failure
func TestRocksDB_Index_BitcoinType(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{
		BitcoinParser: bitcoinTestnetParser(),
	})
	defer closeAndDestroyRocksDB(t, d)

	if len(d.is.BlockTimes) != 0 {
		t.Fatal("Expecting is.BlockTimes 0, got ", len(d.is.BlockTimes))
	}

	// connect 1st block - will log warnings about missing UTXO transactions in txAddresses column
	block1 := dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser)
	if err := d.ConnectBlock(block1); err != nil {
		t.Fatal(err)
	}
	verifyAfterBitcoinTypeBlock1(t, d, false)

	if len(d.is.BlockTimes) != 225494 {
		t.Fatal("Expecting is.BlockTimes 225494, got ", len(d.is.BlockTimes))
	}

	// connect 2nd block - use some outputs from the 1st block as the inputs and 1 input uses tx from the same block
	block2 := dbtestdata.GetTestBitcoinTypeBlock2(d.chainParser)
	if err := d.ConnectBlock(block2); err != nil {
		t.Fatal(err)
	}
	verifyAfterBitcoinTypeBlock2(t, d)

	if len(d.is.BlockTimes) != 225495 {
		t.Fatal("Expecting is.BlockTimes 225495, got ", len(d.is.BlockTimes))
	}

	// get transactions for various addresses / low-high ranges
	verifyGetTransactions(t, d, dbtestdata.Addr2, 0, 1000000, []txidIndex{
		{dbtestdata.TxidB2T1, ^1},
		{dbtestdata.TxidB1T1, 1},
		{dbtestdata.TxidB1T1, 2},
	}, nil)
	verifyGetTransactions(t, d, dbtestdata.Addr2, 225493, 225493, []txidIndex{
		{dbtestdata.TxidB1T1, 1},
		{dbtestdata.TxidB1T1, 2},
	}, nil)
	verifyGetTransactions(t, d, dbtestdata.Addr2, 225494, 1000000, []txidIndex{
		{dbtestdata.TxidB2T1, ^1},
	}, nil)
	verifyGetTransactions(t, d, dbtestdata.Addr2, 500000, 1000000, []txidIndex{}, nil)
	verifyGetTransactions(t, d, dbtestdata.Addr8, 0, 1000000, []txidIndex{
		{dbtestdata.TxidB2T2, 0},
	}, nil)
	verifyGetTransactions(t, d, dbtestdata.Addr6, 0, 1000000, []txidIndex{
		{dbtestdata.TxidB2T2, ^0},
		{dbtestdata.TxidB2T1, 0},
	}, nil)
	verifyGetTransactions(t, d, "mtGXQvBowMkBpnhLckhxhbwYK44Gs9eBad", 500000, 1000000, []txidIndex{}, errors.New("checksum mismatch"))

	// GetBestBlock
	height, hash, err := d.GetBestBlock()
	if err != nil {
		t.Fatal(err)
	}
	if height != 225494 {
		t.Fatalf("GetBestBlock: got height %v, expected %v", height, 225494)
	}
	if hash != "00000000eb0443fd7dc4a1ed5c686a8e995057805f9a161d9a5a77a95e72b7b6" {
		t.Fatalf("GetBestBlock: got hash %v, expected %v", hash, "00000000eb0443fd7dc4a1ed5c686a8e995057805f9a161d9a5a77a95e72b7b6")
	}

	// GetBlockHash
	hash, err = d.GetBlockHash(225493)
	if err != nil {
		t.Fatal(err)
	}
	if hash != "0000000076fbbed90fd75b0e18856aa35baa984e9c9d444cf746ad85e94e2997" {
		t.Fatalf("GetBlockHash: got hash %v, expected %v", hash, "0000000076fbbed90fd75b0e18856aa35baa984e9c9d444cf746ad85e94e2997")
	}

	// Not connected block
	hash, err = d.GetBlockHash(225495)
	if err != nil {
		t.Fatal(err)
	}
	if hash != "" {
		t.Fatalf("GetBlockHash: got hash '%v', expected ''", hash)
	}

	// GetBlockHash
	info, err := d.GetBlockInfo(225494)
	if err != nil {
		t.Fatal(err)
	}
	iw := &BlockInfo{
		Hash:   "00000000eb0443fd7dc4a1ed5c686a8e995057805f9a161d9a5a77a95e72b7b6",
		Txs:    4,
		Size:   2345678,
		Time:   1521595678,
		Height: 225494,
	}
	if !reflect.DeepEqual(info, iw) {
		t.Errorf("GetBlockInfo() = %+v, want %+v", info, iw)
	}

	// Test tx caching functionality, leave one tx in db to test cleanup in DisconnectBlock
	testTxCache(t, d, block1, &block1.Txs[0])
	testTxCache(t, d, block2, &block2.Txs[0])
	if err = d.PutTx(&block2.Txs[1], block2.Height, block2.Txs[1].Blocktime); err != nil {
		t.Fatal(err)
	}
	// check that there is only the last tx in the cache
	packedTx, err := d.chainParser.PackTx(&block2.Txs[1], block2.Height, block2.Txs[1].Blocktime)
	if err := checkColumn(d, cfTransactions, []keyPair{
		{block2.Txs[1].Txid, hex.EncodeToString(packedTx), nil},
	}); err != nil {
		{
			t.Fatal(err)
		}
	}

	// try to disconnect both blocks, however only the last one is kept, it is not possible
	err = d.DisconnectBlockRangeBitcoinType(225493, 225494)
	if err == nil || err.Error() != "Cannot disconnect blocks with height 225493 and lower. It is necessary to rebuild index." {
		t.Fatal(err)
	}
	verifyAfterBitcoinTypeBlock2(t, d)

	// disconnect the 2nd block, verify that the db contains only data from the 1st block with restored unspentTxs
	// and that the cached tx is removed
	err = d.DisconnectBlockRangeBitcoinType(225494, 225494)
	if err != nil {
		t.Fatal(err)
	}
	verifyAfterBitcoinTypeBlock1(t, d, true)
	if err := checkColumn(d, cfTransactions, []keyPair{}); err != nil {
		{
			t.Fatal(err)
		}
	}

	if len(d.is.BlockTimes) != 225494 {
		t.Fatal("Expecting is.BlockTimes 225494, got ", len(d.is.BlockTimes))
	}

	// connect block again and verify the state of db
	if err := d.ConnectBlock(block2); err != nil {
		t.Fatal(err)
	}
	verifyAfterBitcoinTypeBlock2(t, d)

	if len(d.is.BlockTimes) != 225495 {
		t.Fatal("Expecting is.BlockTimes 225495, got ", len(d.is.BlockTimes))
	}

	// test public methods for address balance and tx addresses
	ab, err := d.GetAddressBalance(dbtestdata.Addr5, AddressBalanceDetailUTXO)
	if err != nil {
		t.Fatal(err)
	}
	abw := &AddrBalance{
		Txs:        2,
		SentSat:    *dbtestdata.SatB1T2A5,
		BalanceSat: *dbtestdata.SatB2T3A5,
		Utxos: []Utxo{
			{
				BtxID:    hexToBytes(dbtestdata.TxidB2T3),
				Vout:     0,
				Height:   225494,
				ValueSat: *dbtestdata.SatB2T3A5,
			},
		},
	}
	if !reflect.DeepEqual(ab, abw) {
		t.Errorf("GetAddressBalance() = %+v, want %+v", ab, abw)
	}
	rs := ab.ReceivedSat()
	rsw := dbtestdata.SatB1T2A5.Add(dbtestdata.SatB1T2A5, dbtestdata.SatB2T3A5)
	if rs.Cmp(rsw) != 0 {
		t.Errorf("GetAddressBalance().ReceivedSat() = %v, want %v", rs, rsw)
	}

	ta, err := d.GetTxAddresses(dbtestdata.TxidB2T1)
	if err != nil {
		t.Fatal(err)
	}
	taw := &TxAddresses{
		Height: 225494,
		Inputs: []TxInput{
			{
				AddrDesc: addressToAddrDesc(dbtestdata.Addr3, d.chainParser),
				ValueSat: *dbtestdata.SatB1T2A3,
			},
			{
				AddrDesc: addressToAddrDesc(dbtestdata.Addr2, d.chainParser),
				ValueSat: *dbtestdata.SatB1T1A2,
			},
		},
		Outputs: []TxOutput{
			{
				AddrDesc: addressToAddrDesc(dbtestdata.Addr6, d.chainParser),
				Spent:    true,
				ValueSat: *dbtestdata.SatB2T1A6,
			},
			{
				AddrDesc: addressToAddrDesc(dbtestdata.Addr7, d.chainParser),
				Spent:    false,
				ValueSat: *dbtestdata.SatB2T1A7,
			},
			{
				AddrDesc: hexToBytes(dbtestdata.TxidB2T1Output3OpReturn),
				Spent:    false,
				ValueSat: *dbtestdata.SatZero,
			},
		},
	}
	if !reflect.DeepEqual(ta, taw) {
		t.Errorf("GetTxAddresses() = %+v, want %+v", ta, taw)
	}
	ia, _, err := ta.Inputs[0].Addresses(d.chainParser)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ia, []string{dbtestdata.Addr3}) {
		t.Errorf("GetTxAddresses().Inputs[0].Addresses() = %v, want %v", ia, []string{dbtestdata.Addr3})
	}

}

func TestRocksDB_ImmatureCoinbase_BitcoinType(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{
		BitcoinParser: btc.NewBitcoinParser(btc.GetChainParams("test"), &btc.Configuration{BlockAddressesToKeep: 3, MinimumCoinbaseConfirmations: 2}),
	})
	defer closeAndDestroyRocksDB(t, d)
	addrA := addressToAddrDesc(dbtestdata.AddrA, d.chainParser)
	check := func(step string, want *big.Int) {
		t.Helper()
		got, err := d.GetImmatureCoinbaseBalance(addrA)
		if err != nil {
			t.Fatal(step, err)
		}
		if got.Cmp(want) != 0 {
			t.Fatalf("%s: immature %v, want %v", step, got, want)
		}
	}
	block2 := dbtestdata.GetTestBitcoinTypeBlock2(d.chainParser)
	for _, b := range []*bchain.Block{dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser), block2} {
		if err := d.ConnectBlock(b); err != nil {
			t.Fatal(err)
		}
	}
	check("connect", dbtestdata.SatB2T4AA)
	d.invalidateImmatureCoinbase()
	check("rebuild", dbtestdata.SatB2T4AA)
	if err := d.DisconnectBlockRangeBitcoinType(225494, 225494); err != nil {
		t.Fatal(err)
	}
	check("disconnect", dbtestdata.SatZero)
	if err := d.ConnectBlock(block2); err != nil {
		t.Fatal(err)
	}
	check("reconnect", dbtestdata.SatB2T4AA)
	block3 := &bchain.Block{
		BlockHeader: bchain.BlockHeader{Height: 225495, Hash: "00000000000000000000000000000000000000000000000000000000000c0b03"},
		Txs: []bchain.Tx{{
			Txid: "00000000000000000000000000000000000000000000000000000000000c0b31",
			Vout: []bchain.Vout{{N: 0, ValueSat: *big.NewInt(1), ScriptPubKey: bchain.ScriptPubKey{Hex: dbtestdata.AddressToPubKeyHex(dbtestdata.Addr1, d.chainParser)}}},
		}},
	}
	if err := d.ConnectBlock(block3); err != nil {
		t.Fatal(err)
	}
	check("matured", dbtestdata.SatZero)
	if n := len(d.immatureCoinbase.byAddr); n != 0 {
		t.Fatalf("matured outputs kept in the index: %d addresses", n)
	}
	d.invalidateImmatureCoinbase()
	check("rebuild after maturity", dbtestdata.SatZero)
}

func Test_BulkConnect_BitcoinType(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{
		BitcoinParser: bitcoinTestnetParser(),
	})
	defer closeAndDestroyRocksDB(t, d)

	bc, err := d.InitBulkConnect()
	if err != nil {
		t.Fatal(err)
	}

	if d.is.DbState != common.DbStateInconsistent {
		t.Fatal("DB not in DbStateInconsistent")
	}

	if len(d.is.BlockTimes) != 0 {
		t.Fatal("Expecting is.BlockTimes 0, got ", len(d.is.BlockTimes))
	}

	if err := bc.ConnectBlock(dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser), false); err != nil {
		t.Fatal(err)
	}
	if err := checkColumn(d, cfBlockTxs, []keyPair{}); err != nil {
		{
			t.Fatal(err)
		}
	}

	if err := bc.ConnectBlock(dbtestdata.GetTestBitcoinTypeBlock2(d.chainParser), true); err != nil {
		t.Fatal(err)
	}

	if err := bc.Close(); err != nil {
		t.Fatal(err)
	}
	assertBulkConnectReleased(t, bc)

	if d.is.DbState != common.DbStateOpen {
		t.Fatal("DB not in DbStateOpen")
	}

	verifyAfterBitcoinTypeBlock2(t, d)

	if len(d.is.BlockTimes) != 225495 {
		t.Fatal("Expecting is.BlockTimes 225495, got ", len(d.is.BlockTimes))
	}
}

func Test_BlockFilter_GetAndStore(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{
		BitcoinParser: bitcoinTestnetParser(),
	})
	defer closeAndDestroyRocksDB(t, d)

	blockHash := "0000000000000003d0c9722718f8ee86c2cf394f9cd458edb1c854de2a7b1a91"
	blockFilter := "042c6340895e413d8a811fa0"
	blockFilterBytes, _ := hex.DecodeString(blockFilter)

	// Empty at the beginning
	got, err := d.GetBlockFilter(blockHash)
	if err != nil {
		t.Fatal(err)
	}
	want := ""
	if got != want {
		t.Fatalf("GetBlockFilter(%s) = %s, want %s", blockHash, got, want)
	}

	// Store the filter
	wb := grocksdb.NewWriteBatch()
	if err := d.storeBlockFilter(wb, blockHash, blockFilterBytes); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteBatch(wb); err != nil {
		t.Fatal(err)
	}

	// Get the filter
	got, err = d.GetBlockFilter(blockHash)
	if err != nil {
		t.Fatal(err)
	}
	want = blockFilter
	if got != want {
		t.Fatalf("GetBlockFilter(%s) = %s, want %s", blockHash, got, want)
	}
}

func Test_packBigint_unpackBigint(t *testing.T) {
	bigbig1, _ := big.NewInt(0).SetString("123456789123456789012345", 10)
	bigbig2, _ := big.NewInt(0).SetString("12345678912345678901234512389012345123456789123456789012345123456789123456789012345", 10)
	bigbigbig := big.NewInt(0)
	bigbigbig.Mul(bigbig2, bigbig2)
	bigbigbig.Mul(bigbigbig, bigbigbig)
	bigbigbig.Mul(bigbigbig, bigbigbig)
	tests := []struct {
		name      string
		bi        *big.Int
		buf       []byte
		toobiglen int
	}{
		{
			name: "0",
			bi:   big.NewInt(0),
			buf:  make([]byte, maxPackedBigintBytes),
		},
		{
			name: "1",
			bi:   big.NewInt(1),
			buf:  make([]byte, maxPackedBigintBytes),
		},
		{
			name: "54321",
			bi:   big.NewInt(54321),
			buf:  make([]byte, 249),
		},
		{
			name: "12345678",
			bi:   big.NewInt(12345678),
			buf:  make([]byte, maxPackedBigintBytes),
		},
		{
			name: "123456789123456789",
			bi:   big.NewInt(123456789123456789),
			buf:  make([]byte, maxPackedBigintBytes),
		},
		{
			name: "bigbig1",
			bi:   bigbig1,
			buf:  make([]byte, maxPackedBigintBytes),
		},
		{
			name: "bigbig2",
			bi:   bigbig2,
			buf:  make([]byte, maxPackedBigintBytes),
		},
		{
			name:      "bigbigbig",
			bi:        bigbigbig,
			buf:       make([]byte, maxPackedBigintBytes),
			toobiglen: 242,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// packBigint
			got := packBigint(tt.bi, tt.buf)
			if tt.toobiglen == 0 {
				// create buffer that we expect
				bb := tt.bi.Bytes()
				want := append([]byte(nil), byte(len(bb)))
				want = append(want, bb...)
				if got != len(want) {
					t.Errorf("packBigint() = %v, want %v", got, len(want))
				}
				for i := 0; i < got; i++ {
					if tt.buf[i] != want[i] {
						t.Errorf("packBigint() buf = %v, want %v", tt.buf[:got], want)
						break
					}
				}
				// unpackBigint
				got1, got2 := unpackBigint(tt.buf)
				if got2 != len(want) {
					t.Errorf("unpackBigint() = %v, want %v", got2, len(want))
				}
				if tt.bi.Cmp(&got1) != 0 {
					t.Errorf("unpackBigint() = %v, want %v", got1, tt.bi)
				}
			} else {
				if got != tt.toobiglen {
					t.Errorf("packBigint() = %v, want toobiglen %v", got, tt.toobiglen)
				}
			}
		})
	}
}

func addressToAddrDesc(addr string, parser bchain.BlockChainParser) []byte {
	b, err := parser.GetAddrDescFromAddress(addr)
	if err != nil {
		panic(err)
	}
	return b
}

func Test_packTxAddresses_unpackTxAddresses(t *testing.T) {
	parser := bitcoinTestnetParser()
	bcashParser := bcashTestnetParser()

	tests := []struct {
		name    string
		hex     string
		data    *TxAddresses
		rocksDB *RocksDB
	}{
		{
			name: "1",
			hex:  "7b0216001443aac20a116e09ea4f7914be1c55e4c17aa600b70016001454633aa8bd2e552bd4e89c01e73c1b7905eb58460811207cb68a199872012d001443aac20a116e09ea4f7914be1c55e4c17aa600b70101",
			data: &TxAddresses{
				Height: 123,
				Inputs: []TxInput{
					{
						AddrDesc: addressToAddrDesc("tb1qgw4vyzs3dcy75nmezjlpc40yc9a2vq9hghdyt2", parser),
						ValueSat: *big.NewInt(0),
					},
					{
						AddrDesc: addressToAddrDesc("tb1q233n429a9e2jh48gnsq7w0qm0yz7kkzx0qczw8", parser),
						ValueSat: *big.NewInt(1234123421342341234),
					},
				},
				Outputs: []TxOutput{
					{
						AddrDesc: addressToAddrDesc("tb1qgw4vyzs3dcy75nmezjlpc40yc9a2vq9hghdyt2", parser),
						ValueSat: *big.NewInt(1),
						Spent:    true,
					},
				},
			},
			rocksDB: getRocksDb(parser, false, t),
		},
		{
			name: "2",
			hex:  "e0390317a9149eb21980dc9d413d8eac27314938b9da920ee53e8705021918f2c017a91409f70b896169c37981d2b54b371df0d81a136a2c870501dd7e28c017a914e371782582a4addb541362c55565d2cdf56f6498870501a1e35ec0052fa9141d9ca71efa36d814424ea6ca1437e67287aebe348705012aadcac02ea91424fbc77cdc62702ade74dcf989c15e5d3f9240bc870501664894c02fa914afbfb74ee994c7d45f6698738bc4226d065266f7870501a1e35ec03276a914d2a37ce20ac9ec4f15dd05a7c6e8e9fbdb99850e88ac043b9943603376a9146b2044146a4438e6e5bfbc65f147afeb64d14fbb88ac05012a05f200",
			data: &TxAddresses{
				Height: 12345,
				Inputs: []TxInput{
					{
						AddrDesc: addressToAddrDesc("2N7iL7AvS4LViugwsdjTB13uN4T7XhV1bCP", parser),
						ValueSat: *big.NewInt(9011000000),
					},
					{
						AddrDesc: addressToAddrDesc("2Mt9v216YiNBAzobeNEzd4FQweHrGyuRHze", parser),
						ValueSat: *big.NewInt(8011000000),
					},
					{
						AddrDesc: addressToAddrDesc("2NDyqJpHvHnqNtL1F9xAeCWMAW8WLJmEMyD", parser),
						ValueSat: *big.NewInt(7011000000),
					},
				},
				Outputs: []TxOutput{
					{
						AddrDesc: addressToAddrDesc("2MuwoFGwABMakU7DCpdGDAKzyj2nTyRagDP", parser),
						ValueSat: *big.NewInt(5011000000),
						Spent:    true,
					},
					{
						AddrDesc: addressToAddrDesc("2Mvcmw7qkGXNWzkfH1EjvxDcNRGL1Kf2tEM", parser),
						ValueSat: *big.NewInt(6011000000),
					},
					{
						AddrDesc: addressToAddrDesc("2N9GVuX3XJGHS5MCdgn97gVezc6EgvzikTB", parser),
						ValueSat: *big.NewInt(7011000000),
						Spent:    true,
					},
					{
						AddrDesc: addressToAddrDesc("mzii3fuRSpExMLJEHdHveW8NmiX8MPgavk", parser),
						ValueSat: *big.NewInt(999900000),
					},
					{
						AddrDesc: addressToAddrDesc("mqHPFTRk23JZm9W1ANuEFtwTYwxjESSgKs", parser),
						ValueSat: *big.NewInt(5000000000),
						Spent:    true,
					},
				},
			},
			rocksDB: getRocksDb(parser, false, t),
		},
		{
			name: "empty address",
			hex:  "baef9a1501000204d2020002162e010162",
			data: &TxAddresses{
				Height: 123456789,
				Inputs: []TxInput{
					{
						AddrDesc: []byte(nil),
						ValueSat: *big.NewInt(1234),
					},
				},
				Outputs: []TxOutput{
					{
						AddrDesc: []byte(nil),
						ValueSat: *big.NewInt(5678),
					},
					{
						AddrDesc: []byte(nil),
						ValueSat: *big.NewInt(98),
						Spent:    true,
					},
				},
			},
			rocksDB: getRocksDb(parser, false, t),
		},
		{
			name: "empty",
			hex:  "000000",
			data: &TxAddresses{
				Inputs:  []TxInput{},
				Outputs: []TxOutput{},
			},
			rocksDB: getRocksDb(parser, false, t),
		},
		{
			name: "extendedIndex 1",
			hex:  "e0398241032ea9149eb21980dc9d413d8eac27314938b9da920ee53e8705021918f2c0c50c7ce2f5670fd52de738288299bd854a85ef1bb304f62f35ced1bd49a8a810002ea91409f70b896169c37981d2b54b371df0d81a136a2c870501dd7e28c0e96672c7fcc8da131427fcea7e841028614813496a56c11e8a6185c16861c495012ea914e371782582a4addb541362c55565d2cdf56f6498870501a1e35ec0ed308c72f9804dfeefdbb483ef8fd1e638180ad81d6b33f4b58d36d19162fa6d8106052fa9141d9ca71efa36d814424ea6ca1437e67287aebe348705012aadcac000b2c06055e5e90e9c82bd4181fde310104391a7fa4f289b1704e5d90caa38400081ce8685592ea91424fbc77cdc62702ade74dcf989c15e5d3f9240bc870501664894c02fa914afbfb74ee994c7d45f6698738bc4226d065266f7870501a1e35ec0effd9ef509383d536b1c8af5bf434c8efbf521a4f2befd4022bbd68694b4ac75ef17a1f4233276a914d2a37ce20ac9ec4f15dd05a7c6e8e9fbdb99850e88ac043b9943603376a9146b2044146a4438e6e5bfbc65f147afeb64d14fbb88ac05012a05f2007c3be24063f268aaa1ed81b64776798f56088757641a34fb156c4f51ed2e9d25a9956d8396f32a",
			data: &TxAddresses{
				Height: 12345,
				VSize:  321,
				Inputs: []TxInput{
					{
						AddrDesc: addressToAddrDesc("2N7iL7AvS4LViugwsdjTB13uN4T7XhV1bCP", parser),
						ValueSat: *big.NewInt(9011000000),
						Txid:     "c50c7ce2f5670fd52de738288299bd854a85ef1bb304f62f35ced1bd49a8a810",
						Vout:     0,
					},
					{
						AddrDesc: addressToAddrDesc("2Mt9v216YiNBAzobeNEzd4FQweHrGyuRHze", parser),
						ValueSat: *big.NewInt(8011000000),
						Txid:     "e96672c7fcc8da131427fcea7e841028614813496a56c11e8a6185c16861c495",
						Vout:     1,
					},
					{
						AddrDesc: addressToAddrDesc("2NDyqJpHvHnqNtL1F9xAeCWMAW8WLJmEMyD", parser),
						ValueSat: *big.NewInt(7011000000),
						Txid:     "ed308c72f9804dfeefdbb483ef8fd1e638180ad81d6b33f4b58d36d19162fa6d",
						Vout:     134,
					},
				},
				Outputs: []TxOutput{
					{
						AddrDesc:    addressToAddrDesc("2MuwoFGwABMakU7DCpdGDAKzyj2nTyRagDP", parser),
						ValueSat:    *big.NewInt(5011000000),
						Spent:       true,
						SpentTxid:   dbtestdata.TxidB1T1,
						SpentIndex:  0,
						SpentHeight: 432112345,
					},
					{
						AddrDesc: addressToAddrDesc("2Mvcmw7qkGXNWzkfH1EjvxDcNRGL1Kf2tEM", parser),
						ValueSat: *big.NewInt(6011000000),
					},
					{
						AddrDesc:    addressToAddrDesc("2N9GVuX3XJGHS5MCdgn97gVezc6EgvzikTB", parser),
						ValueSat:    *big.NewInt(7011000000),
						Spent:       true,
						SpentTxid:   dbtestdata.TxidB1T2,
						SpentIndex:  14231,
						SpentHeight: 555555,
					},
					{
						AddrDesc: addressToAddrDesc("mzii3fuRSpExMLJEHdHveW8NmiX8MPgavk", parser),
						ValueSat: *big.NewInt(999900000),
					},
					{
						AddrDesc:    addressToAddrDesc("mqHPFTRk23JZm9W1ANuEFtwTYwxjESSgKs", parser),
						ValueSat:    *big.NewInt(5000000000),
						Spent:       true,
						SpentTxid:   dbtestdata.TxidB2T1,
						SpentIndex:  674541,
						SpentHeight: 6666666,
					},
				},
			},
			rocksDB: getRocksDb(parser, true, t),
		},
		{
			name: "extendedIndex empty address",
			hex:  "baef9a152d01010204d2020002162e010162fdd824a780cbb718eeb766eb05d83fdefc793a27082cd5e67f856d69798cf7db03e039",
			data: &TxAddresses{
				Height: 123456789,
				VSize:  45,
				Inputs: []TxInput{
					{
						AddrDesc: []byte(nil),
						ValueSat: *big.NewInt(1234),
					},
				},
				Outputs: []TxOutput{
					{
						AddrDesc: []byte(nil),
						ValueSat: *big.NewInt(5678),
					},
					{
						AddrDesc:    []byte(nil),
						ValueSat:    *big.NewInt(98),
						Spent:       true,
						SpentTxid:   dbtestdata.TxidB2T4,
						SpentIndex:  3,
						SpentHeight: 12345,
					},
				},
			},
			rocksDB: getRocksDb(parser, true, t),
		},
		{
			name: "1 with bcash tokens",
			hex:  "7b0216001443aac20a116e09ea4f7914be1c55e4c17aa600b7000016001454633aa8bd2e552bd4e89c01e73c1b7905eb58460811207cb68a1998725aefbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb7101ccff0000000001000000012d001443aac20a116e09ea4f7914be1c55e4c17aa600b701014cefbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb7102cccc01",
			data: &TxAddresses{
				Height: 123,
				Inputs: []TxInput{
					{
						AddrDesc: addressToAddrDesc("tb1qgw4vyzs3dcy75nmezjlpc40yc9a2vq9hghdyt2", parser),
						ValueSat: *big.NewInt(0),
					},
					{
						AddrDesc: addressToAddrDesc("tb1q233n429a9e2jh48gnsq7w0qm0yz7kkzx0qczw8", parser),
						ValueSat: *big.NewInt(1234123421342341234),
						BcashToken: &bchain.BcashToken{
							Amount:   (common.Amount)(*big.NewInt(4294967296)),
							Category: hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
							Nft: &bchain.BcashTokenNft{
								Commitment: hexToBytes("cc"),
								Capability: "mutable",
							},
						},
					},
				},
				Outputs: []TxOutput{
					{
						AddrDesc: addressToAddrDesc("tb1qgw4vyzs3dcy75nmezjlpc40yc9a2vq9hghdyt2", parser),
						ValueSat: *big.NewInt(1),
						Spent:    true,
						BcashToken: &bchain.BcashToken{
							Amount:   (common.Amount)(*big.NewInt(1)),
							Category: hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
							Nft: &bchain.BcashTokenNft{
								Commitment: hexToBytes("cccc"),
								Capability: "mutable",
							},
						},
					},
				},
			},
			rocksDB: getRocksDb(bcashParser, false, t).setCoinShortcut("BCH"),
		},
		{
			name: "extendedIndex 1 with bcash tokens",
			hex:  "e0398241032ea9149eb21980dc9d413d8eac27314938b9da920ee53e8705021918f2c000c50c7ce2f5670fd52de738288299bd854a85ef1bb304f62f35ced1bd49a8a810002ea91409f70b896169c37981d2b54b371df0d81a136a2c870501dd7e28c000e96672c7fcc8da131427fcea7e841028614813496a56c11e8a6185c16861c495012ea914e371782582a4addb541362c55565d2cdf56f6498870501a1e35ec05aefbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb7101ccff0000000001000000ed308c72f9804dfeefdbb483ef8fd1e638180ad81d6b33f4b58d36d19162fa6d8106052fa9141d9ca71efa36d814424ea6ca1437e67287aebe348705012aadcac00000b2c06055e5e90e9c82bd4181fde310104391a7fa4f289b1704e5d90caa38400081ce8685592ea91424fbc77cdc62702ade74dcf989c15e5d3f9240bc870501664894c0002fa914afbfb74ee994c7d45f6698738bc4226d065266f7870501a1e35ec000effd9ef509383d536b1c8af5bf434c8efbf521a4f2befd4022bbd68694b4ac75ef17a1f4233276a914d2a37ce20ac9ec4f15dd05a7c6e8e9fbdb99850e88ac043b994360003376a9146b2044146a4438e6e5bfbc65f147afeb64d14fbb88ac05012a05f2004cefbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb7102cccc017c3be24063f268aaa1ed81b64776798f56088757641a34fb156c4f51ed2e9d25a9956d8396f32a",
			data: &TxAddresses{
				Height: 12345,
				VSize:  321,
				Inputs: []TxInput{
					{
						AddrDesc: addressToAddrDesc("2N7iL7AvS4LViugwsdjTB13uN4T7XhV1bCP", parser),
						ValueSat: *big.NewInt(9011000000),
						Txid:     "c50c7ce2f5670fd52de738288299bd854a85ef1bb304f62f35ced1bd49a8a810",
						Vout:     0,
					},
					{
						AddrDesc: addressToAddrDesc("2Mt9v216YiNBAzobeNEzd4FQweHrGyuRHze", parser),
						ValueSat: *big.NewInt(8011000000),
						Txid:     "e96672c7fcc8da131427fcea7e841028614813496a56c11e8a6185c16861c495",
						Vout:     1,
					},
					{
						AddrDesc: addressToAddrDesc("2NDyqJpHvHnqNtL1F9xAeCWMAW8WLJmEMyD", parser),
						ValueSat: *big.NewInt(7011000000),
						Txid:     "ed308c72f9804dfeefdbb483ef8fd1e638180ad81d6b33f4b58d36d19162fa6d",
						Vout:     134,
						BcashToken: &bchain.BcashToken{
							Amount:   (common.Amount)(*big.NewInt(4294967296)),
							Category: hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
							Nft: &bchain.BcashTokenNft{
								Commitment: hexToBytes("cc"),
								Capability: "mutable",
							},
						},
					},
				},
				Outputs: []TxOutput{
					{
						AddrDesc:    addressToAddrDesc("2MuwoFGwABMakU7DCpdGDAKzyj2nTyRagDP", parser),
						ValueSat:    *big.NewInt(5011000000),
						Spent:       true,
						SpentTxid:   dbtestdata.TxidB1T1,
						SpentIndex:  0,
						SpentHeight: 432112345,
					},
					{
						AddrDesc: addressToAddrDesc("2Mvcmw7qkGXNWzkfH1EjvxDcNRGL1Kf2tEM", parser),
						ValueSat: *big.NewInt(6011000000),
					},
					{
						AddrDesc:    addressToAddrDesc("2N9GVuX3XJGHS5MCdgn97gVezc6EgvzikTB", parser),
						ValueSat:    *big.NewInt(7011000000),
						Spent:       true,
						SpentTxid:   dbtestdata.TxidB1T2,
						SpentIndex:  14231,
						SpentHeight: 555555,
					},
					{
						AddrDesc: addressToAddrDesc("mzii3fuRSpExMLJEHdHveW8NmiX8MPgavk", parser),
						ValueSat: *big.NewInt(999900000),
					},
					{
						AddrDesc:    addressToAddrDesc("mqHPFTRk23JZm9W1ANuEFtwTYwxjESSgKs", parser),
						ValueSat:    *big.NewInt(5000000000),
						Spent:       true,
						SpentTxid:   dbtestdata.TxidB2T1,
						SpentIndex:  674541,
						SpentHeight: 6666666,
						BcashToken: &bchain.BcashToken{
							Amount:   (common.Amount)(*big.NewInt(1)),
							Category: hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
							Nft: &bchain.BcashTokenNft{
								Commitment: hexToBytes("cccc"),
								Capability: "mutable",
							},
						},
					},
				},
			},
			rocksDB: getRocksDb(bcashParser, true, t).setCoinShortcut("BCH"),
		},
	}
	varBuf := make([]byte, maxPackedBigintBytes)
	buf := make([]byte, 1024)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := tt.rocksDB.packTxAddresses(tt.data, buf, varBuf)
			hex := hex.EncodeToString(b)
			if !reflect.DeepEqual(hex, tt.hex) {
				t.Errorf("packTxAddresses() = %v, want %v", hex, tt.hex)
			}
			got1, err := tt.rocksDB.unpackTxAddresses(b)
			if err != nil {
				t.Errorf("unpackTxAddresses() error = %v", err)
				return
			}
			if !reflect.DeepEqual(got1, tt.data) {
				t.Errorf("unpackTxAddresses() = %+v, want %+v", got1, tt.data)
			}
		})
	}
}

func Test_packAddrBalance_unpackAddrBalance(t *testing.T) {
	parser := bitcoinTestnetParser()
	d := setupRocksDB(t, &testBitcoinParser{
		BitcoinParser: parser,
	})
	defer closeAndDestroyRocksDB(t, d)

	tests := []struct {
		name string
		hex  string
		data *AddrBalance
	}{
		{
			name: "no utxos",
			hex:  "7b060b44cc1af8520514faf980ac",
			data: &AddrBalance{
				BalanceSat: *big.NewInt(90110001324),
				SentSat:    *big.NewInt(12390110001234),
				Txs:        123,
				Utxos:      []Utxo{},
			},
		},
		{
			name: "utxos",
			hex:  "7b060b44cc1af8520514faf980ac00b2c06055e5e90e9c82bd4181fde310104391a7fa4f289b1704e5d90caa38400c87c440060b2fd12177a6effd9ef509383d536b1c8af5bf434c8efbf521a4f2befd4022bbd68694b4ac750098faf659010105e2e48aeabdd9b75def7b48d756ba304713c2aba7b522bf9dbc893fc4231b0782c6df6d84ccd88552087e9cba87a275ffff",
			data: &AddrBalance{
				BalanceSat: *big.NewInt(90110001324),
				SentSat:    *big.NewInt(12390110001234),
				Txs:        123,
				Utxos: []Utxo{
					{
						BtxID:    hexToBytes(dbtestdata.TxidB1T1),
						Vout:     12,
						Height:   123456,
						ValueSat: *big.NewInt(12390110001234 - 90110001324),
					},
					{
						BtxID:    hexToBytes(dbtestdata.TxidB1T2),
						Vout:     0,
						Height:   52345689,
						ValueSat: *big.NewInt(1),
					},
					{
						BtxID:    hexToBytes(dbtestdata.TxidB2T3),
						Vout:     5353453,
						Height:   1234567890,
						ValueSat: *big.NewInt(9123372036854775807),
					},
				},
			},
		},
		{
			name: "empty",
			hex:  "000000",
			data: &AddrBalance{
				Utxos: []Utxo{},
			},
		},
	}
	varBuf := make([]byte, maxPackedBigintBytes)
	buf := make([]byte, 32)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := d.packAddrBalance(tt.data, buf, varBuf)
			hex := hex.EncodeToString(b)
			if !reflect.DeepEqual(hex, tt.hex) {
				t.Errorf("packTxAddresses() = %v, want %v", hex, tt.hex)
			}
			got1, err := d.unpackAddrBalance(b, parser.PackedTxidLen(), AddressBalanceDetailUTXO)
			if err != nil {
				t.Errorf("unpackTxAddresses() error = %v", err)
				return
			}
			if !reflect.DeepEqual(got1, tt.data) {
				t.Errorf("unpackTxAddresses() = %+v, want %+v", got1, tt.data)
			}
		})
	}
}

func Test_packAddrBalance_unpackAddrBalance_Bcash(t *testing.T) {
	parser := bcashTestnetParser()
	d := getRocksDb(parser, false, t).setCoinShortcut("BCH")
	defer closeAndDestroyRocksDB(t, d)

	tests := []struct {
		name string
		hex  string
		data *AddrBalance
	}{
		{
			name: "no utxos",
			hex:  "7b060b44cc1af8520514faf980ac",
			data: &AddrBalance{
				BalanceSat: *big.NewInt(90110001324),
				SentSat:    *big.NewInt(12390110001234),
				Txs:        123,
				Utxos:      []Utxo{},
			},
		},
		{
			name: "utxos",
			hex:  "7b060b44cc1af8520514faf980ac00b2c06055e5e90e9c82bd4181fde310104391a7fa4f289b1704e5d90caa38400c87c440060b2fd12177a600effd9ef509383d536b1c8af5bf434c8efbf521a4f2befd4022bbd68694b4ac750098faf65901010005e2e48aeabdd9b75def7b48d756ba304713c2aba7b522bf9dbc893fc4231b0782c6df6d84ccd88552087e9cba87a275ffff5aefbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb7101ccff0000000001000000",
			data: &AddrBalance{
				BalanceSat: *big.NewInt(90110001324),
				SentSat:    *big.NewInt(12390110001234),
				Txs:        123,
				Utxos: []Utxo{
					{
						BtxID:    hexToBytes(dbtestdata.TxidB1T1),
						Vout:     12,
						Height:   123456,
						ValueSat: *big.NewInt(12390110001234 - 90110001324),
					},
					{
						BtxID:    hexToBytes(dbtestdata.TxidB1T2),
						Vout:     0,
						Height:   52345689,
						ValueSat: *big.NewInt(1),
					},
					{
						BtxID:    hexToBytes(dbtestdata.TxidB2T3),
						Vout:     5353453,
						Height:   1234567890,
						ValueSat: *big.NewInt(9123372036854775807),
						BcashToken: &bchain.BcashToken{
							Amount:   (common.Amount)(*big.NewInt(4294967296)),
							Category: hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
							Nft: &bchain.BcashTokenNft{
								Commitment: hexToBytes("cc"),
								Capability: "mutable",
							},
						},
					},
				},
			},
		},
		{
			name: "empty",
			hex:  "000000",
			data: &AddrBalance{
				Utxos: []Utxo{},
			},
		},
	}
	varBuf := make([]byte, maxPackedBigintBytes)
	buf := make([]byte, 32)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := d.packAddrBalance(tt.data, buf, varBuf)
			hex := hex.EncodeToString(b)
			if !reflect.DeepEqual(hex, tt.hex) {
				t.Errorf("packTxAddresses() = %v, want %v", hex, tt.hex)
			}
			got1, err := d.unpackAddrBalance(b, parser.PackedTxidLen(), AddressBalanceDetailUTXO)
			if err != nil {
				t.Errorf("unpackTxAddresses() error = %v", err)
				return
			}
			if !reflect.DeepEqual(got1, tt.data) {
				t.Errorf("unpackTxAddresses() = %+v, want %+v", got1, tt.data)
			}
		})
	}
}

func Test_packAddrBalance_unpackAddrBalance_BcashTokenReset(t *testing.T) {
	parser := bcashTestnetParser()
	d := getRocksDb(parser, false, t).setCoinShortcut("BCH")
	defer closeAndDestroyRocksDB(t, d)

	want := &AddrBalance{
		BalanceSat: *big.NewInt(2),
		SentSat:    *big.NewInt(2),
		Txs:        2,
		Utxos: []Utxo{
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T1),
				Vout:     1,
				Height:   100,
				ValueSat: *big.NewInt(1),
				BcashToken: &bchain.BcashToken{
					Amount:   (common.Amount)(*big.NewInt(7)),
					Category: hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
				},
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T2),
				Vout:     2,
				Height:   101,
				ValueSat: *big.NewInt(1),
			},
		},
	}

	varBuf := make([]byte, maxPackedBigintBytes)
	buf := make([]byte, 32)
	packed := d.packAddrBalance(want, buf, varBuf)
	got, err := d.unpackAddrBalance(packed, parser.PackedTxidLen(), AddressBalanceDetailUTXO)
	if err != nil {
		t.Fatalf("unpackAddrBalance() error = %v", err)
	}
	if got.Utxos[0].BcashToken == nil {
		t.Fatal("first utxo lost token metadata")
	}
	if got.Utxos[1].BcashToken != nil {
		t.Fatalf("second utxo unexpectedly kept token metadata: %+v", got.Utxos[1].BcashToken)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("roundtrip mismatch:\n got: %+v\nwant: %+v", got, want)
	}
}

func createUtxoMap(ab *AddrBalance) {
	l := len(ab.Utxos)
	ab.utxosMap = make(map[string]int, 32)
	for i := 0; i < l; i++ {
		s := string(ab.Utxos[i].BtxID)
		if _, e := ab.utxosMap[s]; !e {
			ab.utxosMap[s] = i
		}
	}
}
func TestAddrBalance_utxo_methods(t *testing.T) {
	ab := &AddrBalance{
		Txs:        10,
		SentSat:    *big.NewInt(10000),
		BalanceSat: *big.NewInt(1000),
	}

	// addUtxo
	ab.addUtxo(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB1T1),
		Vout:     1,
		Height:   5000,
		ValueSat: *big.NewInt(100),
	})
	ab.addUtxo(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB1T1),
		Vout:     4,
		Height:   5000,
		ValueSat: *big.NewInt(100),
	})
	ab.addUtxo(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB1T2),
		Vout:     0,
		Height:   5001,
		ValueSat: *big.NewInt(800),
	})
	want := &AddrBalance{
		Txs:        10,
		SentSat:    *big.NewInt(10000),
		BalanceSat: *big.NewInt(1000),
		Utxos: []Utxo{
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T1),
				Vout:     1,
				Height:   5000,
				ValueSat: *big.NewInt(100),
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T1),
				Vout:     4,
				Height:   5000,
				ValueSat: *big.NewInt(100),
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T2),
				Vout:     0,
				Height:   5001,
				ValueSat: *big.NewInt(800),
			},
		},
	}
	if !reflect.DeepEqual(ab, want) {
		t.Errorf("addUtxo, got %+v, want %+v", ab, want)
	}

	// addUtxoInDisconnect
	ab.addUtxoInDisconnect(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB2T1),
		Vout:     0,
		Height:   5003,
		ValueSat: *big.NewInt(800),
	})
	ab.addUtxoInDisconnect(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB2T1),
		Vout:     1,
		Height:   5003,
		ValueSat: *big.NewInt(800),
	})
	ab.addUtxoInDisconnect(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB1T1),
		Vout:     10,
		Height:   5000,
		ValueSat: *big.NewInt(100),
	})
	ab.addUtxoInDisconnect(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB1T1),
		Vout:     2,
		Height:   5000,
		ValueSat: *big.NewInt(100),
	})
	ab.addUtxoInDisconnect(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB1T1),
		Vout:     0,
		Height:   5000,
		ValueSat: *big.NewInt(100),
		BcashToken: &bchain.BcashToken{
			Amount:   (common.Amount)(*big.NewInt(4294967296)),
			Category: hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
			Nft: &bchain.BcashTokenNft{
				Commitment: hexToBytes("cc"),
				Capability: "mutable",
			},
		},
	})
	want = &AddrBalance{
		Txs:        10,
		SentSat:    *big.NewInt(10000),
		BalanceSat: *big.NewInt(1000),
		Utxos: []Utxo{
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T1),
				Vout:     0,
				Height:   5000,
				ValueSat: *big.NewInt(100),
				BcashToken: &bchain.BcashToken{
					Amount:   (common.Amount)(*big.NewInt(4294967296)),
					Category: hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
					Nft: &bchain.BcashTokenNft{
						Commitment: hexToBytes("cc"),
						Capability: "mutable",
					},
				},
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T1),
				Vout:     1,
				Height:   5000,
				ValueSat: *big.NewInt(100),
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T1),
				Vout:     2,
				Height:   5000,
				ValueSat: *big.NewInt(100),
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T1),
				Vout:     4,
				Height:   5000,
				ValueSat: *big.NewInt(100),
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T1),
				Vout:     10,
				Height:   5000,
				ValueSat: *big.NewInt(100),
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB1T2),
				Vout:     0,
				Height:   5001,
				ValueSat: *big.NewInt(800),
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB2T1),
				Vout:     0,
				Height:   5003,
				ValueSat: *big.NewInt(800),
			},
			{
				BtxID:    hexToBytes(dbtestdata.TxidB2T1),
				Vout:     1,
				Height:   5003,
				ValueSat: *big.NewInt(800),
			},
		},
	}
	if !reflect.DeepEqual(ab, want) {
		t.Errorf("addUtxoInDisconnect, got %+v, want %+v", ab, want)
	}

	// markUtxoAsSpent
	ab.markUtxoAsSpent(hexToBytes(dbtestdata.TxidB2T1), 0)
	want.Utxos[6].Vout = -1
	if !reflect.DeepEqual(ab, want) {
		t.Errorf("markUtxoAsSpent, got %+v, want %+v", ab, want)
	}

	// addUtxo with utxosMap
	for i := 0; i < 20; i += 2 {
		utxo := Utxo{
			BtxID:    hexToBytes(dbtestdata.TxidB2T2),
			Vout:     int32(i),
			Height:   5009,
			ValueSat: *big.NewInt(800),
		}
		ab.addUtxo(&utxo)
		want.Utxos = append(want.Utxos, utxo)
	}
	createUtxoMap(want)
	if !reflect.DeepEqual(ab, want) {
		t.Errorf("addUtxo with utxosMap, got %+v, want %+v", ab, want)
	}

	// markUtxoAsSpent with utxosMap
	ab.markUtxoAsSpent(hexToBytes(dbtestdata.TxidB2T1), 1)
	want.Utxos[7].Vout = -1
	if !reflect.DeepEqual(ab, want) {
		t.Errorf("markUtxoAsSpent with utxosMap, got %+v, want %+v", ab, want)
	}

	// addUtxoInDisconnect with utxosMap
	ab.addUtxoInDisconnect(&Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB1T1),
		Vout:     3,
		Height:   5000,
		ValueSat: *big.NewInt(100),
	})
	want.Utxos = append(want.Utxos, Utxo{})
	copy(want.Utxos[3+1:], want.Utxos[3:])
	want.Utxos[3] = Utxo{
		BtxID:    hexToBytes(dbtestdata.TxidB1T1),
		Vout:     3,
		Height:   5000,
		ValueSat: *big.NewInt(100),
	}
	want.utxosMap = nil
	if !reflect.DeepEqual(ab, want) {
		t.Errorf("addUtxoInDisconnect with utxosMap, got %+v, want %+v", ab, want)
	}

}

func Test_reorderUtxo(t *testing.T) {
	utxos := []Utxo{
		{
			BtxID: hexToBytes(dbtestdata.TxidB1T1),
			Vout:  3,
		},
		{
			BtxID: hexToBytes(dbtestdata.TxidB1T1),
			Vout:  1,
		},
		{
			BtxID: hexToBytes(dbtestdata.TxidB1T1),
			Vout:  0,
		},
		{
			BtxID: hexToBytes(dbtestdata.TxidB1T2),
			Vout:  0,
		},
		{
			BtxID: hexToBytes(dbtestdata.TxidB1T2),
			Vout:  2,
		},
		{
			BtxID: hexToBytes(dbtestdata.TxidB1T2),
			Vout:  1,
		},
		{
			BtxID: hexToBytes(dbtestdata.TxidB2T1),
			Vout:  2,
		},
		{
			BtxID: hexToBytes(dbtestdata.TxidB2T1),
			Vout:  0,
		},
	}
	tests := []struct {
		name  string
		utxos []Utxo
		index int
		want  []Utxo
	}{
		{
			name:  "middle",
			utxos: utxos,
			index: 4,
			want: []Utxo{
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  3,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  1,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  0,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  0,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  1,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  2,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB2T1),
					Vout:  2,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB2T1),
					Vout:  0,
				},
			},
		},
		{
			name:  "start",
			utxos: utxos,
			index: 1,
			want: []Utxo{
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  0,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  1,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  3,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  0,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  1,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  2,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB2T1),
					Vout:  2,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB2T1),
					Vout:  0,
				},
			},
		},
		{
			name:  "end",
			utxos: utxos,
			index: 6,
			want: []Utxo{
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  0,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  1,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T1),
					Vout:  3,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  0,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  1,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB1T2),
					Vout:  2,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB2T1),
					Vout:  0,
				},
				{
					BtxID: hexToBytes(dbtestdata.TxidB2T1),
					Vout:  2,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reorderUtxo(tt.utxos, tt.index)
			if !reflect.DeepEqual(tt.utxos, tt.want) {
				t.Errorf("reorderUtxo %s, got %+v, want %+v", tt.name, tt.utxos, tt.want)
			}
		})
	}
}

func Test_packUnpackString(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "ahoj"},
		{name: ""},
		{name: "very long long very long long very long long very long long very long long very long long very long long very long long very long long very long long very long long very long long very long long"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := packString(tt.name)
			if got, l := unpackString(buf); !reflect.DeepEqual(got, tt.name) || l != len(buf) {
				t.Errorf("Test_packUnpackString() = %v, want %v, len %d, want len %d", got, tt.name, l, len(buf))
			}
		})
	}
}

func TestRocksDB_packTxIndexes_unpackTxIndexes(t *testing.T) {
	type args struct {
		txi []txIndexes
	}
	tests := []struct {
		name string
		data []txIndexes
		hex  string
	}{
		{
			name: "1",
			data: []txIndexes{
				{
					btxID:   hexToBytes(dbtestdata.TxidB1T1),
					indexes: []int32{1},
				},
			},
			hex: "00b2c06055e5e90e9c82bd4181fde310104391a7fa4f289b1704e5d90caa384006",
		},
		{
			name: "2",
			data: []txIndexes{
				{
					btxID:   hexToBytes(dbtestdata.TxidB1T1),
					indexes: []int32{-2, 1, 3, 1234, -53241},
				},
				{
					btxID:   hexToBytes(dbtestdata.TxidB1T2),
					indexes: []int32{-2, -1, 0, 1, 2, 3},
				},
			},
			hex: "effd9ef509383d536b1c8af5bf434c8efbf521a4f2befd4022bbd68694b4ac7507030004080e00b2c06055e5e90e9c82bd4181fde310104391a7fa4f289b1704e5d90caa384007040ca6488cff61",
		},
		{
			name: "3",
			data: []txIndexes{
				{
					btxID:   hexToBytes(dbtestdata.TxidB2T1),
					indexes: []int32{-2, 1, 3},
				},
				{
					btxID:   hexToBytes(dbtestdata.TxidB1T1),
					indexes: []int32{-2, -1, 0, 1, 2, 3},
				},
				{
					btxID:   hexToBytes(dbtestdata.TxidB1T2),
					indexes: []int32{-2},
				},
			},
			hex: "effd9ef509383d536b1c8af5bf434c8efbf521a4f2befd4022bbd68694b4ac750500b2c06055e5e90e9c82bd4181fde310104391a7fa4f289b1704e5d90caa384007030004080e7c3be24063f268aaa1ed81b64776798f56088757641a34fb156c4f51ed2e9d2507040e",
		},
	}
	d := &RocksDB{
		chainParser: &testBitcoinParser{
			BitcoinParser: bitcoinTestnetParser(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := d.packTxIndexes(tt.data)
			hex := hex.EncodeToString(b)
			if !reflect.DeepEqual(hex, tt.hex) {
				t.Errorf("packTxIndexes() = %v, want %v", hex, tt.hex)
			}
			got, err := d.unpackTxIndexes(b)
			if err != nil {
				t.Errorf("unpackTxIndexes() error = %v", err)
				return
			}
			if !reflect.DeepEqual(got, tt.data) {
				t.Errorf("unpackTxIndexes() = %+v, want %+v", got, tt.data)
			}
		})
	}
}

// setupRocksDBWithExtendedIndex is like setupRocksDB but lets the caller choose
// the extendedIndex layout; used by TestGetTxAddressesOutput to cover both forms.
func setupRocksDBWithExtendedIndex(t *testing.T, p bchain.BlockChainParser, extendedIndex bool) *RocksDB {
	t.Helper()
	// the contract cache is package-level, so entries cached by a previous
	// test's database would leak into this one
	cachedContracts.reset()
	tmp, err := os.MkdirTemp("", "testdb")
	require.NoError(t, err)
	d, err := NewRocksDB(tmp, 100000, -1, p, nil, extendedIndex)
	require.NoError(t, err)
	is, err := d.LoadInternalState(&common.Config{CoinName: "coin-unittest"})
	require.NoError(t, err)
	d.SetInternalState(is)
	return d
}

// TestGetTxAddressesOutput checks that GetTxAddressesOutput(txid, vout) returns the
// same TxOutput as GetTxAddresses(txid).Outputs[vout]: the former skips over the
// height, inputs and preceding outputs by length and unpacks only the target output,
// while the latter unpacks the whole record. It runs with extendedIndex off and on
// and uses a record with a coinbase input and both spent and unspent outputs, so
// every length-skip case in packedTxInputLen/packedTxOutputLen is covered.
func TestGetTxAddressesOutput(t *testing.T) {
	for _, coin := range []string{"BTC", "BCH"} {
		for _, extendedIndex := range []bool{false, true} {
			name := coin + "/basic"
			if extendedIndex {
				name = coin + "/extendedIndex"
			}
			t.Run(name, func(t *testing.T) {
				parser := bchain.BlockChainParser(&testBitcoinParser{
					BitcoinParser: bitcoinTestnetParser(),
				})
				if coin == "BCH" {
					parser = bcashTestnetParser()
				}
				d := setupRocksDBWithExtendedIndex(t, parser, extendedIndex).setCoinShortcut(coin)
				defer closeAndDestroyRocksDB(t, d)

				ta := &TxAddresses{
					Height: 12345,
					Inputs: []TxInput{
						{ValueSat: *big.NewInt(0)}, // coinbase: empty AddrDesc, no Txid
						{AddrDesc: addressToAddrDesc(dbtestdata.Addr1, d.chainParser), ValueSat: *big.NewInt(1000), Txid: strings.Repeat("b2", 32), Vout: 0},
						{AddrDesc: addressToAddrDesc(dbtestdata.Addr2, d.chainParser), ValueSat: *big.NewInt(2000), Txid: strings.Repeat("c3", 32), Vout: 3},
					},
					Outputs: []TxOutput{
						{AddrDesc: addressToAddrDesc(dbtestdata.Addr3, d.chainParser), ValueSat: *big.NewInt(3000)},
						{AddrDesc: addressToAddrDesc(dbtestdata.Addr4, d.chainParser), ValueSat: *big.NewInt(4000), Spent: true, SpentTxid: strings.Repeat("d4", 32), SpentIndex: 5, SpentHeight: 12346},
						{AddrDesc: addressToAddrDesc(dbtestdata.Addr5, d.chainParser), ValueSat: *big.NewInt(5000)},
					},
				}
				if coin == "BCH" {
					token := &bchain.BcashToken{Category: make([]byte, 32), Amount: common.Amount(*big.NewInt(42))}
					ta.Inputs[1].BcashToken = token
					ta.Outputs[1].BcashToken = token
				}
				txid := strings.Repeat("a1", 32)

				btxID, err := d.chainParser.PackTxid(txid)
				require.NoError(t, err)
				wb := grocksdb.NewWriteBatch()
				defer wb.Destroy()
				require.NoError(t, d.storeTxAddresses(wb, map[string]*TxAddresses{string(btxID): ta}))
				require.NoError(t, d.db.Write(d.wo, wb))

				full, err := d.GetTxAddresses(txid)
				require.NoError(t, err)
				require.NotNil(t, full)

				// Each output read singly must equal the full-record unpack.
				for vout := range full.Outputs {
					got, err := d.GetTxAddressesOutput(txid, uint32(vout))
					require.NoErrorf(t, err, "vout %d", vout)
					require.NotNilf(t, got, "vout %d", vout)
					require.Equalf(t, full.Outputs[vout], *got, "vout %d", vout)
				}

				// Out-of-range vout and missing txid both return nil.
				got, err := d.GetTxAddressesOutput(txid, uint32(len(full.Outputs)))
				require.NoError(t, err)
				require.Nil(t, got, "out-of-range vout")

				got, err = d.GetTxAddressesOutput(strings.Repeat("ee", 32), 0)
				require.NoError(t, err)
				require.Nil(t, got, "missing txid")
			})
		}
	}
}

func TestBcashColumnVersions(t *testing.T) {
	d := setupRocksDB(t, bcashTestnetParser())
	defer closeAndDestroyRocksDB(t, d)
	for _, coin := range []string{"BTC", "BCH"} {
		t.Run(coin, func(t *testing.T) {
			state := &common.InternalState{CoinShortcut: coin}
			columns, err := d.checkColumns(state)
			require.NoError(t, err)
			for _, column := range columns {
				want := uint32(dbVersion)
				if coin == "BCH" && (column.Name == "addressBalance" || column.Name == "txAddresses") {
					want = bcashTokenColumnVersion
				}
				require.Equal(t, want, column.Version, column.Name)
			}
			// token columns: only the token-aware version is accepted for BCH, both sides of it are rejected;
			// other coins accept the format-neutral v7 to v8 upgrade and reject anything above dbVersion
			for _, tc := range []struct {
				version uint32
				bchOK   bool
				otherOK bool
			}{
				{dbVersion - 1, false, true},
				{dbVersion, false, true},
				{bcashTokenColumnVersion, true, false},
				{bcashTokenColumnVersion + 1, false, false},
			} {
				state.DbColumns = []common.InternalStateColumn{{Name: "addressBalance", Version: tc.version}, {Name: "txAddresses", Version: tc.version}}
				_, err = d.checkColumns(state)
				ok := tc.otherOK
				if coin == "BCH" {
					ok = tc.bchOK
				}
				if ok {
					require.NoError(t, err, "version %d", tc.version)
				} else {
					require.ErrorContains(t, err, "DB is not compatible", "version %d", tc.version)
				}
			}
			// a BCH column without token data still takes the v7 to v8 upgrade
			state.DbColumns = []common.InternalStateColumn{{Name: "blockFilter", Version: dbVersion - 1}}
			_, err = d.checkColumns(state)
			require.NoError(t, err)
		})
	}
}

func flushAllCFs(t *testing.T, d *RocksDB) {
	fo := grocksdb.NewDefaultFlushOptions()
	defer fo.Destroy()
	if err := d.db.FlushCFs(d.cfh, fo); err != nil {
		t.Fatalf("FlushCFs: %v", err)
	}
}

// TestRepairRocksDB_HealthyClosed_KeepsDataAndUsable verifies that repairing a healthy,
// gracefully closed multi-CF database preserves all populated column families and leaves
// the database usable, with empty CFs dropped-and-recreated being harmless.
func TestRepairRocksDB_HealthyClosed_KeepsDataAndUsable(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{BitcoinParser: bitcoinTestnetParser()})
	path := d.path

	bc, err := d.InitBulkConnect()
	if err != nil {
		t.Fatal(err)
	}
	if err := bc.ConnectBlock(dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser), false); err != nil {
		t.Fatal(err)
	}
	if err := bc.ConnectBlock(dbtestdata.GetTestBitcoinTypeBlock2(d.chainParser), true); err != nil {
		t.Fatal(err)
	}
	if err := bc.Close(); err != nil {
		t.Fatal(err)
	}
	// CRUCIAL: force per-CF SSTs so repair preserves populated CFs. Without this the tiny
	// dataset stays in the WAL and RepairDb collapses everything to [default].
	flushAllCFs(t, d)
	// Open -> Closed, persisted.
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	if err := RepairRocksDB(path, false); err != nil {
		t.Fatalf("RepairRocksDB: %v", err)
	}

	d2, err := NewRocksDB(path, 100000, -1, &testBitcoinParser{BitcoinParser: bitcoinTestnetParser()}, nil, false)
	if err != nil {
		t.Fatalf("NewRocksDB after repair: %v", err)
	}
	is, err := d2.LoadInternalState(&common.Config{CoinName: "coin-unittest"})
	if err != nil {
		t.Fatal(err)
	}
	d2.SetInternalState(is)
	if is.DbState != common.DbStateClosed {
		t.Fatalf("expected DbStateClosed, got %d", is.DbState)
	}
	verifyAfterBitcoinTypeBlock2(t, d2)

	if err := d2.Close(); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(path)
}

// TestRepairRocksDB_Inconsistent_Refuses verifies that repairing a database left in
// inconsistent state (interrupted bulk import) does NOT falsely report success and does
// not silently alter the persisted DbState.
func TestRepairRocksDB_Inconsistent_Refuses(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{BitcoinParser: bitcoinTestnetParser()})
	path := d.path

	bc, err := d.InitBulkConnect() // -> DbStateInconsistent persisted
	if err != nil {
		t.Fatal(err)
	}
	if err := bc.ConnectBlock(dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser), true); err != nil {
		t.Fatal(err)
	}
	flushAllCFs(t, d)
	// simulate crash: do NOT call bc.Close(); Close only stores state when Open, so
	// Inconsistent stays persisted.
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	err = RepairRocksDB(path, false)
	if err == nil {
		t.Fatal("expected error repairing inconsistent DB, got nil")
	}
	if !strings.Contains(err.Error(), "re-imported") && !strings.Contains(err.Error(), "forcerepair") {
		t.Fatalf("unexpected error message: %v", err)
	}

	d2, err := NewRocksDB(path, 100000, -1, &testBitcoinParser{BitcoinParser: bitcoinTestnetParser()}, nil, false)
	if err != nil {
		t.Fatalf("NewRocksDB after repair: %v", err)
	}
	is, err := d2.LoadInternalState(&common.Config{CoinName: "coin-unittest"})
	if err != nil {
		t.Fatal(err)
	}
	d2.SetInternalState(is)
	if is.DbState != common.DbStateInconsistent {
		t.Fatalf("expected DbStateInconsistent preserved, got %d", is.DbState)
	}

	if err := d2.Close(); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(path)
}

// TestRepairRocksDB_Inconsistent_ResetForcesOpen verifies that -forcerepair flips an
// inconsistent database to DbStateOpen (not Closed) and leaves it reopenable.
func TestRepairRocksDB_Inconsistent_ResetForcesOpen(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{BitcoinParser: bitcoinTestnetParser()})
	path := d.path

	bc, err := d.InitBulkConnect()
	if err != nil {
		t.Fatal(err)
	}
	if err := bc.ConnectBlock(dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser), true); err != nil {
		t.Fatal(err)
	}
	flushAllCFs(t, d)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	if err := RepairRocksDB(path, true); err != nil {
		t.Fatalf("RepairRocksDB with reset: %v", err)
	}

	d2, err := NewRocksDB(path, 100000, -1, &testBitcoinParser{BitcoinParser: bitcoinTestnetParser()}, nil, false)
	if err != nil {
		t.Fatalf("NewRocksDB after repair: %v", err)
	}
	is, err := d2.LoadInternalState(&common.Config{CoinName: "coin-unittest"})
	if err != nil {
		t.Fatal(err)
	}
	d2.SetInternalState(is)
	if is.DbState != common.DbStateOpen {
		t.Fatalf("expected DbStateOpen after reset, got %d", is.DbState)
	}

	if err := d2.Close(); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(path)
}

func TestMissingColumnFamilies(t *testing.T) {
	got := missingColumnFamilies([]string{"default", "height", "addresses"}, []string{"default", "height"})
	if len(got) != 1 || got[0] != "addresses" {
		t.Fatalf("expected [addresses], got %v", got)
	}
	if got := missingColumnFamilies(nil, []string{"default"}); got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
}

func TestRepairRocksDB_NonexistentPath(t *testing.T) {
	if err := RepairRocksDB("/no/such/db", false); err == nil {
		t.Fatal("expected error for nonexistent path, got nil")
	}
}

// TestGetAddrDescTransactions_ScanBound verifies the fix for a bug where a
// truncated address descriptor (such as the 2-byte "76a9" produced by
// bchain.AddressDescriptorFromString("ad:76a9")) caused an unbounded scan of
// the addresses column family. A short descriptor is a prefix of every P2PKH
// key (76 a9 14 ... 88 ac); those keys have the wrong length and are skipped,
// but without a bound the iterator still visits all of them.
func TestGetAddrDescTransactions_ScanBound(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{
		BitcoinParser: bitcoinTestnetParser(),
	})
	defer closeAndDestroyRocksDB(t, d)

	shortDesc := bchain.AddressDescriptor{0x76, 0xa9} // prefix of every P2PKH script

	// A well-formed value for a matching key: packed txid + one terminated index.
	btxid, err := d.chainParser.PackTxid(dbtestdata.TxidB1T1)
	require.NoError(t, err)
	idxBuf := make([]byte, vlq.MaxLen32)
	l := packVarint32((0<<1)|1, idxBuf) // index 0, terminator bit set
	matchingVal := append(append([]byte{}, btxid...), idxBuf[:l]...)

	// The matching key for shortDesc is packAddressKey(shortDesc, 0) = 76a9FFFFFFFF.
	// Its 3rd byte (0xFF) sorts it after every foreign P2PKH key (3rd byte 0x14),
	// so it is only reached if the scan does not abort early.
	matchingKey := packAddressKey(shortDesc, 0)

	// foreignP2PKH builds a realistic 25-byte P2PKH script: 76 a9 14 <hash> 88 ac.
	foreignP2PKH := func(i uint32) bchain.AddressDescriptor {
		desc := make(bchain.AddressDescriptor, 25)
		desc[0], desc[1], desc[2] = 0x76, 0xa9, 0x14
		binary.BigEndian.PutUint32(desc[3:], i)
		desc[23], desc[24] = 0x88, 0xac
		return desc
	}

	fill := func(foreignCount int) {
		wb := grocksdb.NewWriteBatch()
		defer wb.Destroy()
		for i := 0; i < foreignCount; i++ {
			wb.PutCF(d.cfh[cfAddresses], packAddressKey(foreignP2PKH(uint32(i)), 0), []byte{0x00})
		}
		wb.PutCF(d.cfh[cfAddresses], matchingKey, matchingVal)
		require.NoError(t, d.WriteBatch(wb))
	}

	countMatches := func() int {
		matches := 0
		require.NoError(t, d.GetAddrDescTransactions(shortDesc, 0, ^uint32(0), func(txid string, height uint32, indexes []int32) error {
			matches++
			return nil
		}))
		return matches
	}

	// Control: with fewer foreign keys than the bound, the matching key at the
	// end of the range is reached - proving the key is well-formed and reachable.
	fill(10)
	require.Equal(t, 1, countMatches(), "matching key must be reachable below the scan bound")

	// Bug shape: with more foreign keys than the bound, the scan aborts before
	// reaching the matching key. Without the bound it would visit every foreign key.
	d2 := setupRocksDB(t, &testBitcoinParser{
		BitcoinParser: bitcoinTestnetParser(),
	})
	defer closeAndDestroyRocksDB(t, d2)
	{
		wb := grocksdb.NewWriteBatch()
		defer wb.Destroy()
		for i := 0; i < maxAddrDescScanNonMatching+50; i++ {
			wb.PutCF(d2.cfh[cfAddresses], packAddressKey(foreignP2PKH(uint32(i)), 0), []byte{0x00})
		}
		wb.PutCF(d2.cfh[cfAddresses], matchingKey, matchingVal)
		require.NoError(t, d2.WriteBatch(wb))
	}
	matches := 0
	require.NoError(t, d2.GetAddrDescTransactions(shortDesc, 0, ^uint32(0), func(txid string, height uint32, indexes []int32) error {
		matches++
		return nil
	}))
	require.Equal(t, 0, matches, "scan must abort before reaching the trailing matching key")
}

func Test_packBcashToken_unpackBcashToken(t *testing.T) {
	parser := bcashTestnetParser()
	d := getRocksDb(parser, false, t).setCoinShortcut("BCH")
	defer closeAndDestroyRocksDB(t, d)

	tests := []struct {
		name  string
		token *BcashToken
	}{
		{
			name:  "token is nil",
			token: nil,
		},
		{
			name: "no commitments",
			token: &BcashToken{
				Standard:      bchain.CashToken,
				Txs:           123,
				GenesisSupply: *big.NewInt(1000),
				Commitments:   [][]byte{},
			},
		},
		{
			name: "with commitments",
			token: &BcashToken{
				Standard:      bchain.CashToken,
				Txs:           123,
				GenesisSupply: *big.NewInt(1000),
				Commitments:   [][]byte{hexToBytes("aa"), hexToBytes("bb")},
			},
		},
	}
	varBuf := make([]byte, maxPackedBigintBytes)
	buf := make([]byte, 32)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := packBcashToken(tt.token, buf, varBuf)

			got1, l, err := unpackBcashToken(b)
			if l != len(b) {
				t.Errorf("unpackBcashToken() len = %v, want %v", l, len(b))
			}

			if err != nil {
				t.Errorf("unpackBcashToken() error = %v", err)
				return
			}
			if !reflect.DeepEqual(got1, tt.token) {
				t.Errorf("unpackTxAddresses() = %+v, want %+v", got1, tt.token)
			}
		})
	}
}

func Test_packBcashTokenMetaQueue_unpackBcashTokenMetaQueue(t *testing.T) {
	parser := bcashTestnetParser()
	d := getRocksDb(parser, false, t).setCoinShortcut("BCH")
	defer closeAndDestroyRocksDB(t, d)

	tests := []struct {
		name     string
		meta     *BcashTokenMetaQueue
		wantErr  bool
		wantErrR bool
	}{
		{
			name:    "meta is nil",
			meta:    nil,
			wantErr: true,
		},
		{
			name: "valid meta",
			meta: &BcashTokenMetaQueue{
				TxId:    hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
				Height:  1,
				Txi:     1,
				Vout:    1,
				Retries: 1,
			},
		},
		{
			name: "invalid meta",
			meta: &BcashTokenMetaQueue{
				TxId:    hexToBytes("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbaa"),
				Vout:    1,
				Retries: 1,
			},
			wantErrR: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wb := grocksdb.NewWriteBatch()
			defer wb.Destroy()

			queue := make([]*BcashTokenMetaQueue, 0)
			queue = append(queue, tt.meta)
			err := d.StoreBcashTokenMetaQueue(wb, queue)

			if (err != nil) != tt.wantErr {
				t.Errorf("StoreBcashTokenMetaQueue() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}

			if err := d.WriteBatch(wb); err != nil {
				t.Errorf("WriteBatch() error = %v", err)
			}

			got, err := d.GetAllBcashTokenMetaQueue()

			if tt.wantErrR {
				return
			}

			if err != nil {
				t.Errorf("GetAllBcashTokenMetaQueue() error = %+v", err)
				return
			}

			if !reflect.DeepEqual(got, queue) {
				t.Errorf("GetAllBcashTokenMetaQueue() = %+v, want %+v", got[0], queue[0])
			}

			d.RemoveBcashTokenMetaQueue(wb, queue)
			if err := d.WriteBatch(wb); err != nil {
				t.Errorf("WriteBatch() error = %v", err)
			}
		})
	}
}

func Test_packBcashTokenMeta_unpackBcashTokenMeta(t *testing.T) {
	parser := bcashTestnetParser()
	d := getRocksDb(parser, false, t).setCoinShortcut("BCH")
	defer closeAndDestroyRocksDB(t, d)

	tests := []struct {
		name    string
		meta    *BcashTokenMeta
		wantErr bool
	}{
		{
			name:    "meta is nil",
			meta:    nil,
			wantErr: false,
		},
		{
			name: "valid meta",
			meta: &BcashTokenMeta{
				Name:        "Name",
				Symbol:      "SYM",
				Decimals:    8,
				Description: "Description",
				Website:     "https://example.com",
				Icon:        "https://example.com/icon.png",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := make([]byte, 1024)
			b := packBcashTokenMeta(tt.meta, buf)

			got1, l, err := unpackBcashTokenMeta(b)
			if (err != nil) != tt.wantErr {
				t.Errorf("unpackBcashTokenMeta() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if l != len(b) && !tt.wantErr {
				t.Errorf("unpackBcashTokenMeta() len = %v, want %v", l, len(b))
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(got1, tt.meta) {
				t.Errorf("unpackBcashTokenMeta() = %+v, want %+v", got1, tt.meta)
			}
		})
	}
}

func Test_packBcashTokenNftMeta_unpackBcashTokenNftMeta(t *testing.T) {
	parser := bcashTestnetParser()
	d := getRocksDb(parser, false, t).setCoinShortcut("BCH")
	defer closeAndDestroyRocksDB(t, d)

	tests := []struct {
		name    string
		meta    *BcashTokenNftMeta
		wantErr bool
	}{
		{
			name:    "meta is nil",
			meta:    nil,
			wantErr: false,
		},
		{
			name: "valid meta",
			meta: &BcashTokenNftMeta{
				Name:        "Name",
				Description: "Description",
				Icon:        "https://example.com/icon.png",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := make([]byte, 1024)
			b := packBcashTokenNftMeta(tt.meta, buf)

			got1, l, err := unpackBcashTokenNftMeta(b)
			if (err != nil) != tt.wantErr {
				t.Errorf("unpackBcashTokeNftnMeta() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if l != len(b) && !tt.wantErr {
				t.Errorf("unpackBcashTokenNftMeta() len = %v, want %v", l, len(b))
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(got1, tt.meta) {
				t.Errorf("unpackBcashTokenNftMeta() = %+v, want %+v", got1, tt.meta)
			}
		})
	}
}
