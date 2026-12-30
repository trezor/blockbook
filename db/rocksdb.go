package db

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	vlq "github.com/bsm/go-vlq"
	"github.com/golang/glog"
	"github.com/juju/errors"
	"github.com/linxGnu/grocksdb"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/bch"
	"github.com/trezor/blockbook/common"
)

const dbVersion = 8

// bcashTokenColumnVersion is the format version of the BCH addressBalance and txAddresses columns,
// which carry CashToken data. It is above dbVersion so that a BCH database indexed without token
// data (v7, or v8 after the format-neutral v7 to v8 upgrade) is never accepted and must be resynced.
const bcashTokenColumnVersion = dbVersion + 1

const packedHeightBytes = 4
const maxAddrDescLen = 1024

// maxAddrDescScanNonMatching bounds how many non-matching keys
// GetAddrDescTransactions is allowed to skip before it aborts the scan.
const maxAddrDescScanNonMatching = 1000

// iterator creates snapshot, which takes lots of resources
// when doing huge scan, it is better to close it and reopen from time to time to free the resources
const refreshIterator = 5000000

// RepairRocksDB performs a PHYSICAL repair of a corrupted RocksDB database and exits.
//
// What it does and its limitations:
//
//   - It rebuilds the MANIFEST/CURRENT from the surviving SST files (grocksdb.RepairDb).
//     RepairDb takes a SINGLE Options for the whole database and no per-column-family
//     descriptors, so the physical-repair phase cannot reproduce the per-CF tuning of
//     normal operation (in openDB the "addresses" CF is opened WITHOUT a bloom filter and
//     every other CF WITH one). The reopen performed afterwards by
//     checkAndResetStateAfterRepair DOES mirror the production per-CF options.
//   - RepairDb DROPS any column family that has no live SST files. Empty column families
//     (commonly fiatRates/blockFilter/transactions and several Ethereum CFs) are dropped
//     and recreated empty on the next normal open — this is benign. A dropped CF that
//     actually held data is unrecoverable; this function detects that case (via the
//     tracked column stats in the internal state) and fails instead of certifying loss.
//   - An interrupted initial/bulk import (DbStateInconsistent) is UNRECOVERABLE by repair:
//     the index is incomplete because writes were never issued, and bulk flushes do not
//     align to block boundaries (see db/bulkconnect.go), so there is no consistent height
//     to resume from. Such a database must be recreated (deleted and re-imported from
//     scratch). By default this function refuses it; pass resetInconsistent=true (blockbook
//     -forcerepair) to force it into open state so blockbook can start, but the index may
//     remain PERMANENTLY incomplete — normal sync only resumes forward from the stored best
//     height and never backfills blocks below it, so -forcerepair is a startability escape
//     hatch, not a recovery.
//
// In short: --repair fixes physical SST/MANIFEST corruption (this function); -fixutxo
// recomputes the UTXO/balance index for Bitcoin-type coins; an interrupted bulk import
// (DbStateInconsistent) requires a full re-import/resync.
//
// The *RocksDB methods (LoadInternalState/storeState/SetInconsistentState) cannot be used
// here because they need a fully constructed *RocksDB with a chainParser and the populated
// package-global cfNames, neither of which exists during --repair (it runs before the chain
// is loaded, so cfNames is empty). Column families are therefore discovered from the DB
// itself via ListColumnFamilies, and the internal-state primitives are reused directly.
func RepairRocksDB(name string, resetInconsistent bool) error {
	glog.Infof("rocksdb: repair %s", name)
	start := time.Now()

	// Best-effort pre-list so we can detect dropped column families. A corrupt/lost
	// MANIFEST is exactly what --repair must fix, so a failure here must not neuter the
	// tool: disable drop-detection and continue. The DbState gate below remains the
	// safety backstop.
	beforeCFs, listErr := listColumnFamilies(name)
	if listErr != nil {
		glog.Warningf("rocksdb: cannot list column families before repair, drop-detection disabled: %v", listErr)
		beforeCFs = nil
	}

	// Physical repair: rebuild MANIFEST from surviving SSTs.
	c := grocksdb.NewLRUCache(64 << 20)
	opts := createAndSetDBOptions(10, c, 1000)
	err := grocksdb.RepairDb(name, opts)
	opts.Destroy()
	c.Destroy()
	if err != nil {
		return errors.Annotatef(err, "RepairDb %s", name)
	}
	glog.Infof("rocksdb: physical repair completed, took %v", time.Since(start))

	// A repaired DB that cannot be listed genuinely failed.
	afterCFs, err := listColumnFamilies(name)
	if err != nil {
		return errors.Annotatef(err, "listing column families after repair of %s", name)
	}

	dropped := missingColumnFamilies(beforeCFs, afterCFs)
	return checkAndResetStateAfterRepair(name, afterCFs, dropped, resetInconsistent)
}

// checkAndResetStateAfterRepair reopens the repaired database with all discovered column
// families (mirroring openDB's per-CF options), reads the internal state from the default
// CF and acts on DbState honestly. See RepairRocksDB for the full contract.
func checkAndResetStateAfterRepair(name string, cfNames, dropped []string, resetInconsistent bool) error {
	// Per-CF options mirroring openDB: bloom filter everywhere except the addresses CF.
	c := grocksdb.NewLRUCache(64 << 20)
	defer c.Destroy()
	opts := createAndSetDBOptions(10, c, 1000)
	defer opts.Destroy()
	optsAddresses := createAndSetDBOptions(0, c, 1000)
	defer optsAddresses.Destroy()

	cfOpts := make([]*grocksdb.Options, len(cfNames))
	defaultIdx := -1
	for i, n := range cfNames {
		if n == cfBaseNames[cfAddresses] {
			cfOpts[i] = optsAddresses
		} else {
			cfOpts[i] = opts
		}
		if n == cfBaseNames[cfDefault] {
			defaultIdx = i
		}
	}
	if defaultIdx < 0 {
		return errors.Errorf("repaired database %s has no default column family", name)
	}

	db, cfh, err := grocksdb.OpenDbColumnFamilies(opts, name, cfNames, cfOpts)
	if err != nil {
		return errors.Annotatef(err, "cannot reopen repaired database %s", name)
	}
	// Destroy CF handles then close the DB (matching closeDB), before the Options/Cache
	// they reference are Destroyed by the defers above (LIFO).
	defer func() {
		for _, h := range cfh {
			h.Destroy()
		}
		db.Close()
	}()

	ro := grocksdb.NewDefaultReadOptions()
	defer ro.Destroy()
	val, err := db.GetCF(ro, cfh[defaultIdx], []byte(internalStateKey))
	if err != nil {
		return errors.Annotatef(err, "cannot read internal state of %s after repair", name)
	}
	defer val.Free()

	if val.Size() == 0 {
		for _, cf := range dropped {
			glog.Infof("rocksdb: repair dropped empty column family %q (recreated on next open)", cf)
		}
		glog.Info("rocksdb: repair complete; no internal state stored (never-synced database)")
		return nil
	}

	is, err := common.UnpackInternalState(val.Data())
	if err != nil {
		return errors.Annotatef(err, "cannot unpack internal state of %s after repair", name)
	}

	// Report dropped column families. RepairDb only drops CFs that currently have no live
	// SST files, so a dropped CF is empty *now* and is recreated (empty) on the next open —
	// benign in the common case (fiatRates/blockFilter/transactions and several Ethereum CFs
	// are routinely empty). is.DbColumns row counts can show a CF was populated in the past,
	// but they are NOT authoritative: only cfTransactions is kept current during normal sync,
	// every other count is set solely by --computedbstats and is never decremented, so a CF
	// legitimately emptied by a later rollback/prune (then dropped by repair) can still report
	// Rows>0. We therefore only WARN about a drop of a previously-populated CF rather than
	// refusing repair — aborting here would force an unnecessary full resync of an otherwise
	// repairable database (stale-stats false positive). The genuinely unrecoverable case, an
	// interrupted bulk import, is caught authoritatively by the DbStateInconsistent gate below.
	for _, cf := range dropped {
		if rows, ok := columnRows(is, cf); ok && rows > 0 {
			glog.Warningf("rocksdb: repair dropped column family %q which last reported %d rows; if this was not caused by a prior rollback/prune the index may be incomplete and a resync is advised", cf, rows)
		} else {
			glog.Infof("rocksdb: repair dropped empty column family %q (recreated on next open)", cf)
		}
	}

	switch is.DbState {
	case common.DbStateInconsistent:
		if !resetInconsistent {
			return errors.Errorf("database is in inconsistent state: an initial/bulk import was interrupted, the index is incomplete and cannot be recovered by --repair; the database must be recreated (deleted and re-imported from scratch). Re-run with -forcerepair to force it into open state so blockbook can start, but note the index may be PERMANENTLY incomplete: normal sync resumes forward from the stored best height and never backfills blocks below it, so only a full recreate guarantees a complete index")
		}
		// -forcerepair is a startability escape hatch, NOT a recovery. Flipping to
		// DbStateOpen lets the next start treat the DB as an ordinary ungraceful shutdown
		// and resume forward from the persisted best height. But an interrupted bulk import
		// can leave the best height ahead of the block/address data actually flushed (bulk
		// flushes do not align to block boundaries), so ranges below the best height are
		// never re-fetched and the index can keep permanent gaps. This is unavoidable
		// without a full recreate; we make it loud rather than silent.
		glog.Warning("rocksdb: -forcerepair: forcing inconsistent database into open state so blockbook can start")
		glog.Warning("rocksdb: -forcerepair: the index may be PERMANENTLY INCOMPLETE - normal sync resumes forward from the stored best height and does NOT backfill blocks below it; recreate (delete + re-import) is the only way to guarantee a complete index")
		// DbStateOpen, not DbStateClosed — matches SetInconsistentState(false) semantics;
		// Closed would falsely claim a graceful shutdown.
		is.DbState = common.DbStateOpen
		buf, err := is.Pack()
		if err != nil {
			return errors.Annotatef(err, "cannot pack internal state")
		}
		wo := grocksdb.NewDefaultWriteOptions()
		wo.SetSync(true) // durable flip in the WAL without relying on Close-time flush ordering
		defer wo.Destroy()
		if err := db.PutCF(wo, cfh[defaultIdx], []byte(internalStateKey), buf); err != nil {
			return errors.Annotatef(err, "cannot store internal state after reset")
		}
		glog.Warning("rocksdb: DbStateInconsistent reset to DbStateOpen; blockbook will start and resume forward sync on next start (gaps below the best height, if any, will remain)")
	case common.DbStateOpen:
		glog.Info("rocksdb: repair complete; database was left in open state (previous ungraceful shutdown), normal sync will recover it")
	case common.DbStateClosed:
		glog.Info("rocksdb: repair complete; database is in closed (healthy) state")
	default:
		return errors.Errorf("repair: unexpected DbState=%d; refusing to mark database usable", is.DbState)
	}
	return nil
}

// listColumnFamilies returns the column families recorded in the MANIFEST of the database
// at path without opening it. The Options it requires are C-allocated, so they are freed here.
func listColumnFamilies(path string) ([]string, error) {
	opts := grocksdb.NewDefaultOptions()
	defer opts.Destroy()
	return grocksdb.ListColumnFamilies(opts, path)
}

// missingColumnFamilies returns the column families present in before but not in after.
func missingColumnFamilies(before, after []string) []string {
	present := make(map[string]struct{}, len(after))
	for _, n := range after {
		present[n] = struct{}{}
	}
	var dropped []string
	for _, n := range before { // nil-safe: empty before => no drops reported
		if _, ok := present[n]; !ok {
			dropped = append(dropped, n)
		}
	}
	return dropped
}

// columnRows returns the tracked row count for the named column family and whether it was
// found in the internal state's column stats.
func columnRows(is *common.InternalState, name string) (int64, bool) {
	for i := range is.DbColumns {
		if is.DbColumns[i].Name == name {
			return is.DbColumns[i].Rows, true
		}
	}
	return 0, false
}

type connectBlockStats struct {
	txAddressesHit  int
	txAddressesMiss int
	balancesHit     int
	balancesMiss    int
	bcashTokensHit  int
	bcashTokensMiss int
}

// AddressBalanceDetail specifies what data are returned by GetAddressBalance
type AddressBalanceDetail int

const (
	// AddressBalanceDetailNoUTXO returns address balance without utxos
	AddressBalanceDetailNoUTXO = 0
	// AddressBalanceDetailUTXO returns address balance with utxos
	AddressBalanceDetailUTXO = 1
	// addressBalanceDetailUTXOIndexed returns address balance with utxos and index for updates, used only internally
	addressBalanceDetailUTXOIndexed = 2
)

const addrContractsCacheMinSize = 300_000 // limit for caching address contracts in memory to speed up indexing

// addrContractsCacheStorePeriod is how often the cache is packed to disk during block connect.
const addrContractsCacheStorePeriod = 5 * time.Minute

// RocksDB handle
type RocksDB struct {
	path            string
	db              *grocksdb.DB
	wo              *grocksdb.WriteOptions
	ro              *grocksdb.ReadOptions
	cfh             []*grocksdb.ColumnFamilyHandle
	chainParser     bchain.BlockChainParser
	is              *common.InternalState
	metrics         *common.Metrics
	cache           *grocksdb.Cache
	maxOpenFiles    int
	cbs             connectBlockStats
	extendedIndex   bool
	connectBlockMux sync.Mutex
	// reorgGen advances on every successful Ethereum-type disconnect; embed
	// in cache keys so a same-height reorg invalidates them lazily.
	reorgGen atomic.Uint64
	// protocolGen advances on every successful per-protocol row write
	// (cfErcProtocols). cachedContracts stamps entries with this counter
	// so a populate-after-write race (reader reads cfErcProtocols before the
	// row exists, then caches the stale negative under an unchanged reorgGen)
	// is invalidated lazily on the next read.
	protocolGen           atomic.Uint64
	addrContractsCacheMux sync.Mutex
	addrContractsCache    map[string]*unpackedAddrContracts
	// addrContractsCacheMinSize is the packed size threshold (bytes) before we cache an entry.
	addrContractsCacheMinSize int
	// tipAddrContractsCacheMaxBytes is the configured non-bulk cap.
	tipAddrContractsCacheMaxBytes int64
	// bulkAddrContractsCacheMaxBytes is the configured bulk-connect cap.
	bulkAddrContractsCacheMaxBytes int64
	// addrContractsCacheMaxBytes is a soft cap; when exceeded we flush and clear the cache.
	addrContractsCacheMaxBytes int64
	// addrContractsCacheBytes tracks cached size based on the packed size at insertion time.
	addrContractsCacheBytes int64
	hotAddrTracker          *addressHotness
	// lastAddrContractsCacheStore is only read/written from the block-connect goroutine.
	lastAddrContractsCacheStore time.Time
	setBlockTimesWG             sync.WaitGroup
	immatureCoinbase            immatureCoinbase
}

const (
	cfDefault = iota
	cfHeight
	cfAddresses
	cfBlockTxs
	cfTransactions
	cfFiatRates
	// BitcoinType
	cfAddressBalance
	cfTxAddresses
	cfBlockFilter

	// BCH specific
	cfBcashTokens
	cfBcashTokenMetaQueue
	cfBcashTokenMeta
	cfBcashTokenNftMeta

	__break__

	// EthereumType
	cfAddressContracts = iota - __break__ + cfAddressBalance - 1
	cfInternalData
	cfContracts
	cfFunctionSignatures
	cfBlockInternalDataErrors

	// cfErcProtocols stores per-protocol detection records keyed by contract;
	// decoupled from cfContracts so API writes never collide with sync.
	cfErcProtocols
)

// common columns
var cfNames []string
var cfBaseNames = []string{"default", "height", "addresses", "blockTxs", "transactions", "fiatRates"}

// type specific columns
var cfNamesBitcoinType = []string{"addressBalance", "txAddresses", "blockFilter", "bcashTokens", "bcashTokenMetaQueue", "bcashTokenMeta", "bcashTokenNftMeta"}
var cfNamesEthereumType = []string{"addressContracts", "internalData", "contracts", "functionSignatures", "blockInternalDataErrors", "ercProtocols"}

const cfAddressAliasesName = "addressAliases"

func openDB(path string, c *grocksdb.Cache, openFiles int) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
	// opts with bloom filter
	opts := createAndSetDBOptions(10, c, openFiles)
	// opts for addresses without bloom filter
	// from documentation: if most of your queries are executed using iterators, you shouldn't set bloom filter
	optsAddresses := createAndSetDBOptions(0, c, openFiles)
	// default, height, addresses, blockTxids, transactions
	cfOptions := []*grocksdb.Options{opts, opts, optsAddresses, opts, opts, opts}
	// append type specific options
	count := len(cfNames) - len(cfOptions)
	for i := 0; i < count; i++ {
		cfOptions = append(cfOptions, opts)
	}
	// RocksDB requires every existing column family at open. addressAliases exists before the v8 migration,
	// or on a v8 database after an older binary recreated it.
	names := cfNames
	if existing, err := listColumnFamilies(path); err == nil && slices.Contains(existing, cfAddressAliasesName) {
		names = append(slices.Clone(cfNames), cfAddressAliasesName)
		cfOptions = append(cfOptions, opts)
	}
	db, cfh, err := grocksdb.OpenDbColumnFamilies(opts, path, names, cfOptions)
	if err != nil {
		return nil, nil, err
	}
	return db, cfh, nil
}

// NewRocksDB opens an internal handle to RocksDB environment.  Close
// needs to be called to release it.
func NewRocksDB(path string, cacheSize, maxOpenFiles int, parser bchain.BlockChainParser, metrics *common.Metrics, extendedIndex bool) (d *RocksDB, err error) {
	glog.Infof("rocksdb: opening %s, required data version %v, cache size %v, max open files %v", path, dbVersion, cacheSize, maxOpenFiles)

	cfNames = append([]string{}, cfBaseNames...)
	chainType := parser.GetChainType()
	if chainType == bchain.ChainBitcoinType {
		cfNames = append(cfNames, cfNamesBitcoinType...)
	} else if chainType == bchain.ChainEthereumType {
		cfNames = append(cfNames, cfNamesEthereumType...)
		extendedIndex = false
	} else {
		return nil, errors.New("Unknown chain type")
	}

	c := grocksdb.NewLRUCache(uint64(cacheSize))
	db, cfh, err := openDB(path, c, maxOpenFiles)
	if err != nil {
		return nil, err
	}
	wo := grocksdb.NewDefaultWriteOptions()
	ro := grocksdb.NewDefaultReadOptions()
	r := &RocksDB{
		path:                           path,
		db:                             db,
		wo:                             wo,
		ro:                             ro,
		cfh:                            cfh,
		chainParser:                    parser,
		is:                             nil,
		metrics:                        metrics,
		cache:                          c,
		maxOpenFiles:                   maxOpenFiles,
		cbs:                            connectBlockStats{},
		extendedIndex:                  extendedIndex,
		connectBlockMux:                sync.Mutex{},
		addrContractsCacheMux:          sync.Mutex{},
		addrContractsCache:             make(map[string]*unpackedAddrContracts),
		addrContractsCacheMinSize:      addrContractsCacheMinSize,
		tipAddrContractsCacheMaxBytes:  0,
		bulkAddrContractsCacheMaxBytes: 0,
		addrContractsCacheMaxBytes:     0,
		addrContractsCacheBytes:        0,
		hotAddrTracker:                 nil,
	}
	if chainType == bchain.ChainEthereumType {
		r.hotAddrTracker = newAddressHotnessFromParser(parser)
		if r.hotAddrTracker != nil {
			r.hotAddrTracker.onEvict = r.dropAddrContractsContractIndex
		}
		if cfg, ok := parser.(addressContractsCacheConfigProvider); ok {
			cacheCfg := cfg.AddressContractsCacheConfig()
			if cacheCfg.MinSize > 0 {
				r.addrContractsCacheMinSize = cacheCfg.MinSize
			}
			if cacheCfg.TipMaxBytes > 0 {
				r.tipAddrContractsCacheMaxBytes = cacheCfg.TipMaxBytes
				r.addrContractsCacheMaxBytes = cacheCfg.TipMaxBytes
			}
			if cacheCfg.BulkMaxBytes > 0 {
				r.bulkAddrContractsCacheMaxBytes = cacheCfg.BulkMaxBytes
			}
		}
		if r.tipAddrContractsCacheMaxBytes == 0 {
			r.tipAddrContractsCacheMaxBytes = r.addrContractsCacheMaxBytes
		}
		if r.bulkAddrContractsCacheMaxBytes == 0 {
			r.bulkAddrContractsCacheMaxBytes = r.addrContractsCacheMaxBytes
		}
		r.lastAddrContractsCacheStore = time.Now()
	}
	return r, nil
}

func (d *RocksDB) closeDB() error {
	d.setBlockTimesWG.Wait()
	for _, h := range d.cfh {
		h.Destroy()
	}
	d.db.Close()
	d.db = nil
	return nil
}

// Close releases the RocksDB environment opened in NewRocksDB.
func (d *RocksDB) Close() error {
	if d.db != nil {
		// store cached address contracts
		if d.chainParser.GetChainType() == bchain.ChainEthereumType {
			d.storeAddrContractsCache()
		}
		// store the internal state of the app
		if d.is != nil && d.is.DbState == common.DbStateOpen {
			d.is.DbState = common.DbStateClosed
			if err := d.StoreInternalState(d.is); err != nil {
				glog.Info("internalState: ", err)
			}
		}
		glog.Infof("rocksdb: close")
		d.closeDB()
		d.wo.Destroy()
		d.ro.Destroy()
	}
	return nil
}

// Reopen reopens the database
// It closes and reopens db, nobody can access the database during the operation!
func (d *RocksDB) Reopen() error {
	err := d.closeDB()
	if err != nil {
		return err
	}
	d.db = nil
	db, cfh, err := openDB(d.path, d.cache, d.maxOpenFiles)
	if err != nil {
		return err
	}
	d.db, d.cfh = db, cfh
	return nil
}

func atoUint64(s string) uint64 {
	i, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return uint64(i)
}

func (d *RocksDB) WriteBatch(wb *grocksdb.WriteBatch) error {
	return d.db.Write(d.wo, wb)
}

// HasExtendedIndex returns true if the DB indexes input txids and spending data
func (d *RocksDB) HasExtendedIndex() bool {
	return d.extendedIndex
}

// GetMemoryStats returns memory usage statistics as reported by RocksDB
func (d *RocksDB) GetMemoryStats() string {
	var total, indexAndFilter, memtable uint64
	type columnStats struct {
		name           string
		indexAndFilter string
		memtable       string
	}
	cs := make([]columnStats, len(cfNames))
	for i := 0; i < len(cfNames); i++ {
		cs[i].name = cfNames[i]
		cs[i].indexAndFilter = d.db.GetPropertyCF("rocksdb.estimate-table-readers-mem", d.cfh[i])
		cs[i].memtable = d.db.GetPropertyCF("rocksdb.cur-size-all-mem-tables", d.cfh[i])
		indexAndFilter += atoUint64(cs[i].indexAndFilter)
		memtable += atoUint64(cs[i].memtable)
	}
	m := struct {
		cacheUsage       uint64
		pinnedCacheUsage uint64
		columns          []columnStats
	}{
		cacheUsage:       d.cache.GetUsage(),
		pinnedCacheUsage: d.cache.GetPinnedUsage(),
		columns:          cs,
	}
	total = m.cacheUsage + indexAndFilter + memtable
	return fmt.Sprintf("Total %d, indexAndFilter %d, memtable %d, %+v", total, indexAndFilter, memtable, m)
}

// StopIteration is returned by callback function to signal stop of iteration
type StopIteration struct{}

func (e *StopIteration) Error() string {
	return ""
}

// GetTransactionsCallback is called by GetTransactions/GetAddrDescTransactions for each found tx
// indexes contain array of indexes (input negative, output positive) in tx where is given address
type GetTransactionsCallback func(txid string, height uint32, indexes []int32) error

// GetTransactions finds all input/output transactions for address
// Transaction are passed to callback function.
func (d *RocksDB) GetTransactions(address string, lower uint32, higher uint32, fn GetTransactionsCallback) (err error) {
	if glog.V(1) {
		glog.Infof("rocksdb: address get %s %d-%d ", address, lower, higher)
	}
	addrDesc, err := d.chainParser.GetAddrDescFromAddress(address)
	if err != nil {
		return err
	}
	return d.GetAddrDescTransactions(addrDesc, lower, higher, fn)
}

// GetAddrDescTransactions finds all input/output transactions for address descriptor
// Transaction are passed to callback function in the order from newest block to the oldest
func (d *RocksDB) GetAddrDescTransactions(addrDesc bchain.AddressDescriptor, lower uint32, higher uint32, fn GetTransactionsCallback) (err error) {
	txidUnpackedLen := d.chainParser.PackedTxidLen()
	addrDescLen := len(addrDesc)
	startKey := packAddressKey(addrDesc, higher)
	stopKey := packAddressKey(addrDesc, lower)
	indexes := make([]int32, 0, 16)
	nonMatching := 0
	it := d.db.NewIteratorCF(d.ro, d.cfh[cfAddresses])
	defer it.Close()
	for it.Seek(startKey); it.Valid(); it.Next() {
		key := it.Key().Data()
		if bytes.Compare(key, stopKey) > 0 {
			break
		}
		if len(key) != addrDescLen+packedHeightBytes {
			if glog.V(2) {
				glog.Warningf("rocksdb: addrDesc %s - mixed with %s", addrDesc, hex.EncodeToString(key))
			}
			// keys of other lengths belong to different (longer) descriptors
			// that merely share addrDesc as a prefix; a complete descriptor
			// never hits this path. Abort if too many are skipped so a
			// truncated descriptor does not turn into a long scan over
			// unrelated keys.
			nonMatching++
			if nonMatching > maxAddrDescScanNonMatching {
				glog.Warningf("rocksdb: addrDesc %s - aborting scan after %d non-matching keys, likely a partial address descriptor", hex.EncodeToString(addrDesc), nonMatching)
				break
			}
			continue
		}
		val := it.Value().Data()
		if glog.V(2) {
			glog.Infof("rocksdb: addresses %s: %s", hex.EncodeToString(key), hex.EncodeToString(val))
		}
		_, height, err := unpackAddressKey(key)
		if err != nil {
			return err
		}
		for len(val) > txidUnpackedLen {
			tx, err := d.chainParser.UnpackTxid(val[:txidUnpackedLen])
			if err != nil {
				return err
			}
			indexes = indexes[:0]
			val = val[txidUnpackedLen:]
			for {
				index, l := unpackVarint32(val)
				indexes = append(indexes, index>>1)
				val = val[l:]
				if index&1 == 1 {
					break
				} else if len(val) == 0 {
					glog.Warningf("rocksdb: addresses contain incorrect data %s: %s", hex.EncodeToString(key), hex.EncodeToString(val))
					break
				}
			}
			if err := fn(tx, height, indexes); err != nil {
				if _, ok := err.(*StopIteration); ok {
					return nil
				}
				return err
			}
		}
		if len(val) != 0 {
			glog.Warningf("rocksdb: addresses contain incorrect data %s: %s", hex.EncodeToString(key), hex.EncodeToString(val))
		}
	}
	return nil
}

const (
	opInsert = 0
	opDelete = 1
)

// ReorgGeneration returns the current generation counter; bumps on disconnect.
func (d *RocksDB) ReorgGeneration() uint64 {
	return d.reorgGen.Load()
}

// ConnectBlock indexes addresses in the block and stores them in db
func (d *RocksDB) ConnectBlock(block *bchain.Block) error {
	d.connectBlockMux.Lock()
	defer d.connectBlockMux.Unlock()

	wb := grocksdb.NewWriteBatch()
	defer wb.Destroy()

	var tipTxs uint64
	var tipTokenTransfers uint64
	var tipInternalTransfers uint64
	var tipVin uint64
	var tipVout uint64

	if glog.V(2) {
		glog.Infof("rocksdb: insert %d %s", block.Height, block.Hash)
	}

	chainType := d.chainParser.GetChainType()

	if err := d.writeHeightFromBlock(wb, block, opInsert); err != nil {
		return err
	}
	addresses := make(addressesMap)
	var coinbase *TxAddresses
	if chainType == bchain.ChainBitcoinType {
		txAddressesMap := make(map[string]*TxAddresses)
		balances := make(map[string]*AddrBalance)
		bcashTokens := make(map[string]*BcashToken)
		gf, err := bchain.NewGolombFilter(d.is.BlockGolombFilterP, d.is.BlockFilterScripts, block.BlockHeader.Hash, d.is.BlockFilterUseZeroedKey)
		if err != nil {
			glog.Error("ConnectBlock golomb filter error ", err)
			gf = nil
		} else if gf != nil && !gf.Enabled {
			gf = nil
		}
		if err := d.processAddressesBitcoinType(block, addresses, txAddressesMap, balances, bcashTokens, gf); err != nil {
			return err
		}
		// the coinbase is normally the first tx, test fixtures place it anywhere
		for i := range block.Txs {
			if len(block.Txs[i].Vin) == 1 && block.Txs[i].Vin[0].Coinbase != "" {
				if btxID, err := d.chainParser.PackTxid(block.Txs[i].Txid); err == nil {
					coinbase = txAddressesMap[string(btxID)]
				}
				break
			}
		}
		if d.metrics != nil {
			tipTxs = uint64(len(block.Txs))
			for i := range block.Txs {
				tipVin += uint64(len(block.Txs[i].Vin))
				tipVout += uint64(len(block.Txs[i].Vout))
			}
		}
		if err := d.storeTxAddresses(wb, txAddressesMap); err != nil {
			return err
		}
		if err := d.storeBalances(wb, balances); err != nil {
			return err
		}
		if err := d.storeBcashTokens(wb, bcashTokens); err != nil {
			return err
		}
		if err := d.storeAndCleanupBlockTxs(wb, block); err != nil {
			return err
		}
		if gf != nil {
			blockFilter := gf.Compute()
			if err := d.storeBlockFilter(wb, block.BlockHeader.Hash, blockFilter); err != nil {
				return err
			}
		}
	} else if chainType == bchain.ChainEthereumType {
		addressContracts := make(map[string]*unpackedAddrContracts)
		blockTxs, err := d.processAddressesEthereumType(block, addresses, addressContracts)
		if err != nil {
			return err
		}
		if d.metrics != nil {
			for i := range blockTxs {
				tipTokenTransfers += uint64(len(blockTxs[i].contracts))
				if blockTxs[i].internalData != nil {
					tipInternalTransfers += uint64(len(blockTxs[i].internalData.transfers))
				}
			}
			tipTxs = uint64(len(blockTxs))
		}
		if err := d.storeUnpackedAddressContracts(wb, addressContracts); err != nil {
			return err
		}
		if err := d.storeInternalDataEthereumType(wb, blockTxs); err != nil {
			return err
		}
		if err = d.storeBlockSpecificDataEthereumType(wb, block); err != nil {
			return err
		}
		if err := d.storeAndCleanupBlockTxsEthereumType(wb, block, blockTxs); err != nil {
			return err
		}
	} else {
		return errors.New("Unknown chain type")
	}
	if err := d.storeAddresses(wb, block.Height, addresses); err != nil {
		return err
	}
	if err := d.WriteBatch(wb); err != nil {
		return err
	}
	if chainType == bchain.ChainBitcoinType {
		d.connectImmatureCoinbase(block.Height, coinbase)
	}
	if chainType == bchain.ChainEthereumType {
		d.storeAddrContractsCacheIfDue()
	}
	// Fractional seconds: the integer average truncates to 0 on sub-second chains, which
	// silently excludes them from any rule gated on this gauge being > 0. SetBlockTime
	// returns the value under the write lock so this hot path takes is.mux only once.
	avgBlockPeriodSeconds := d.is.SetBlockTime(block.Height, uint32(block.Time))
	if d.metrics != nil {
		d.metrics.AvgBlockPeriod.Set(avgBlockPeriodSeconds)
	}
	if d.metrics != nil {
		if chainType == bchain.ChainBitcoinType {
			d.metrics.SyncBlockStats.With(common.Labels{"scope": "tip", "kind": "txs"}).Set(float64(tipTxs))
			d.metrics.SyncBlockStats.With(common.Labels{"scope": "tip", "kind": "vin"}).Set(float64(tipVin))
			d.metrics.SyncBlockStats.With(common.Labels{"scope": "tip", "kind": "vout"}).Set(float64(tipVout))
		} else if chainType == bchain.ChainEthereumType {
			d.metrics.SyncBlockStats.With(common.Labels{"scope": "tip", "kind": "txs"}).Set(float64(tipTxs))
			d.metrics.SyncBlockStats.With(common.Labels{"scope": "tip", "kind": "token_transfers"}).Set(float64(tipTokenTransfers))
			d.metrics.SyncBlockStats.With(common.Labels{"scope": "tip", "kind": "internal_transfers"}).Set(float64(tipInternalTransfers))
			if d.hotAddrTracker != nil {
				eligible, hits, promotions, evictions := d.hotAddrTracker.Stats()
				d.metrics.SyncHotnessStats.With(common.Labels{"scope": "tip", "kind": "eligible_lookups"}).Set(float64(eligible))
				d.metrics.SyncHotnessStats.With(common.Labels{"scope": "tip", "kind": "lru_hits"}).Set(float64(hits))
				d.metrics.SyncHotnessStats.With(common.Labels{"scope": "tip", "kind": "promotions"}).Set(float64(promotions))
				d.metrics.SyncHotnessStats.With(common.Labels{"scope": "tip", "kind": "evictions"}).Set(float64(evictions))
			}
		}
	}
	return nil
}

// Addresses index

type txIndexes struct {
	btxID   []byte
	indexes []int32
}

// addressesMap is a map of addresses in a block
// each address contains a slice of transactions with indexes where the address appears
// slice is used instead of map so that order is defined and also search in case of few items
type addressesMap map[string][]txIndexes

type outpoint struct {
	btxID []byte
	index int32
}

// TxInput holds input data of the transaction in TxAddresses
type TxInput struct {
	AddrDesc   bchain.AddressDescriptor
	ValueSat   big.Int
	BcashToken *bchain.BcashToken
	// extended index properties
	Txid string
	Vout uint32
}

// Addresses converts AddressDescriptor of the input to array of strings
func (ti *TxInput) Addresses(p bchain.BlockChainParser) ([]string, bool, error) {
	return p.GetAddressesFromAddrDesc(ti.AddrDesc)
}

// TxOutput holds output data of the transaction in TxAddresses
type TxOutput struct {
	AddrDesc   bchain.AddressDescriptor
	Spent      bool
	ValueSat   big.Int
	BcashToken *bchain.BcashToken
	// extended index properties
	SpentTxid   string
	SpentIndex  uint32
	SpentHeight uint32
}

// Addresses converts AddressDescriptor of the output to array of strings
func (to *TxOutput) Addresses(p bchain.BlockChainParser) ([]string, bool, error) {
	return p.GetAddressesFromAddrDesc(to.AddrDesc)
}

// TxAddresses stores transaction inputs and outputs with amounts
type TxAddresses struct {
	Height  uint32
	Inputs  []TxInput
	Outputs []TxOutput
	// extended index properties
	VSize uint32
}

// Utxo holds information about unspent transaction output
type Utxo struct {
	BtxID      []byte
	Vout       int32
	Height     uint32
	ValueSat   big.Int
	BcashToken *bchain.BcashToken
}

// AddrBalance stores number of transactions and balances of an address
type AddrBalance struct {
	Txs        uint32
	SentSat    big.Int
	BalanceSat big.Int
	Utxos      []Utxo
	utxosMap   map[string]int
}

// ReceivedSat computes received amount from total balance and sent amount
func (ab *AddrBalance) ReceivedSat() *big.Int {
	var r big.Int
	r.Add(&ab.BalanceSat, &ab.SentSat)
	return &r
}

// addUtxo
func (ab *AddrBalance) addUtxo(u *Utxo) {
	ab.Utxos = append(ab.Utxos, *u)
	ab.manageUtxoMap(u)
}

func (ab *AddrBalance) manageUtxoMap(u *Utxo) {
	l := len(ab.Utxos)
	if l >= 16 {
		if len(ab.utxosMap) == 0 {
			ab.utxosMap = make(map[string]int, 32)
			for i := 0; i < l; i++ {
				s := string(ab.Utxos[i].BtxID)
				if _, e := ab.utxosMap[s]; !e {
					ab.utxosMap[s] = i
				}
			}
		} else {
			s := string(u.BtxID)
			if _, e := ab.utxosMap[s]; !e {
				ab.utxosMap[s] = l - 1
			}
		}
	}
}

// on disconnect, the added utxos must be inserted in the right position so that utxosMap index works
func (ab *AddrBalance) addUtxoInDisconnect(u *Utxo) {
	insert := -1
	if len(ab.utxosMap) > 0 {
		if i, e := ab.utxosMap[string(u.BtxID)]; e {
			insert = i
		}
	} else {
		for i := range ab.Utxos {
			utxo := &ab.Utxos[i]
			if *(*int)(unsafe.Pointer(&utxo.BtxID[0])) == *(*int)(unsafe.Pointer(&u.BtxID[0])) && bytes.Equal(utxo.BtxID, u.BtxID) {
				insert = i
				break
			}
		}
	}
	if insert > -1 {
		// check if it is necessary to insert the utxo into the array
		for i := insert; i < len(ab.Utxos); i++ {
			utxo := &ab.Utxos[i]
			// either the vout is greater than the inserted vout or it is a different tx
			if utxo.Vout > u.Vout || *(*int)(unsafe.Pointer(&utxo.BtxID[0])) != *(*int)(unsafe.Pointer(&u.BtxID[0])) || !bytes.Equal(utxo.BtxID, u.BtxID) {
				// found the right place, insert the utxo
				ab.Utxos = append(ab.Utxos, *u)
				copy(ab.Utxos[i+1:], ab.Utxos[i:])
				ab.Utxos[i] = *u
				// reset utxosMap after insert, the index will have to be rebuilt if needed
				ab.utxosMap = nil
				return
			}
		}
	}
	ab.Utxos = append(ab.Utxos, *u)
	ab.manageUtxoMap(u)
}

// markUtxoAsSpent finds outpoint btxID:vout in utxos and marks it as spent
// for small number of utxos the linear search is done, for larger number there is a hashmap index
// it is much faster than removing the utxo from the slice as it would cause in memory reallocations
func (ab *AddrBalance) markUtxoAsSpent(btxID []byte, vout int32) {
	if len(ab.utxosMap) == 0 {
		for i := range ab.Utxos {
			utxo := &ab.Utxos[i]
			if utxo.Vout == vout && *(*int)(unsafe.Pointer(&utxo.BtxID[0])) == *(*int)(unsafe.Pointer(&btxID[0])) && bytes.Equal(utxo.BtxID, btxID) {
				// mark utxo as spent by setting vout=-1
				utxo.Vout = -1
				return
			}
		}
	} else {
		if i, e := ab.utxosMap[string(btxID)]; e {
			l := len(ab.Utxos)
			for ; i < l; i++ {
				utxo := &ab.Utxos[i]
				if utxo.Vout == vout {
					if bytes.Equal(utxo.BtxID, btxID) {
						// mark utxo as spent by setting vout=-1
						utxo.Vout = -1
						return
					}
					break
				}
			}
		}
	}
	glog.Errorf("Utxo %s:%d not found, utxosMap size %d", hex.EncodeToString(btxID), vout, len(ab.utxosMap))
}

type blockTxs struct {
	btxID  []byte
	inputs []outpoint
}

func (d *RocksDB) resetValueSatToZero(valueSat *big.Int, addrDesc bchain.AddressDescriptor, logText string) {
	ad, _, err := d.chainParser.GetAddressesFromAddrDesc(addrDesc)
	if err != nil {
		glog.Warningf("rocksdb: unparsable address hex '%v' reached negative %s %v, resetting to 0. Parser error %v", addrDesc, logText, valueSat.String(), err)
	} else {
		glog.Warningf("rocksdb: address %v hex '%v' reached negative %s %v, resetting to 0", ad, addrDesc, logText, valueSat.String())
	}
	valueSat.SetInt64(0)
}

// GetAndResetConnectBlockStats gets statistics about cache usage in connect blocks and resets the counters
func (d *RocksDB) GetAndResetConnectBlockStats() string {
	s := fmt.Sprintf("%+v", d.cbs)
	d.cbs = connectBlockStats{}
	return s
}

func (d *RocksDB) processAddressesBitcoinType(block *bchain.Block, addresses addressesMap, txAddressesMap map[string]*TxAddresses, balances map[string]*AddrBalance, bcashTokens map[string]*BcashToken, gf *bchain.GolombFilter) error {
	blockTxIDs := make([][]byte, len(block.Txs))
	blockTxAddresses := make([]*TxAddresses, len(block.Txs))
	// first process all outputs so that inputs can refer to txs in this block
	for txi := range block.Txs {
		tx := &block.Txs[txi]
		btxID, err := d.chainParser.PackTxid(tx.Txid)
		if err != nil {
			return err
		}
		blockTxIDs[txi] = btxID
		ta := TxAddresses{Height: block.Height}
		if d.extendedIndex {
			if tx.VSize > 0 {
				ta.VSize = uint32(tx.VSize)
			} else {
				ta.VSize = uint32(len(tx.Hex))
			}
		}
		ta.Outputs = make([]TxOutput, len(tx.Vout))
		txAddressesMap[string(btxID)] = &ta
		blockTxAddresses[txi] = &ta
		for i := range tx.Vout {
			output := &tx.Vout[i]
			tao := &ta.Outputs[i]
			tao.ValueSat = output.ValueSat
			var addrDesc bchain.AddressDescriptor
			var err error
			var bcashToken *bchain.BcashToken
			if d.is.IsBCH() {
				script, err := hex.DecodeString(output.ScriptPubKey.Hex)
				if err != nil {
					return err
				}
				bcashToken, _, err = bch.UnpackTokenData(script)
				if err != nil {
					return err
				}
				tao.BcashToken = bcashToken
				addrDesc, err = d.chainParser.GetAddrDescFromVout(output)
			} else {
				addrDesc, err = d.chainParser.GetAddrDescFromVout(output)
			}
			if err != nil || len(addrDesc) == 0 || len(addrDesc) > maxAddrDescLen {
				if err != nil {
					// do not log ErrAddressMissing, transactions can be without to address (for example eth contracts)
					if err != bchain.ErrAddressMissing {
						glog.Warningf("rocksdb: addrDesc: %v - height %d, tx %v, output %v, error %v", err, block.Height, tx.Txid, output, err)
					}
				} else {
					glog.V(1).Infof("rocksdb: height %d, tx %v, vout %v, skipping addrDesc of length %d", block.Height, tx.Txid, i, len(addrDesc))
				}
				continue
			}
			if gf != nil {
				gf.AddAddrDesc(addrDesc, tx)
			}
			tao.AddrDesc = addrDesc
			if d.chainParser.IsAddrDescIndexable(addrDesc) {
				strAddrDesc := string(addrDesc)
				balance, e := balances[strAddrDesc]
				if !e {
					balance, err = d.GetAddrDescBalance(addrDesc, addressBalanceDetailUTXOIndexed)
					if err != nil {
						return err
					}
					if balance == nil {
						balance = &AddrBalance{}
					}
					balances[strAddrDesc] = balance
					d.cbs.balancesMiss++
				} else {
					d.cbs.balancesHit++
				}
				balance.BalanceSat.Add(&balance.BalanceSat, &output.ValueSat)
				balance.addUtxo(&Utxo{
					BtxID:      btxID,
					Vout:       int32(i),
					Height:     block.Height,
					ValueSat:   output.ValueSat,
					BcashToken: bcashToken,
				})
				counted := addToAddressesMap(addresses, strAddrDesc, btxID, int32(i))
				if !counted {
					balance.Txs++
				}
			}
		}
	}
	// process inputs
	for txi := range block.Txs {
		tx := &block.Txs[txi]
		spendingTxid := blockTxIDs[txi]
		ta := blockTxAddresses[txi]
		ta.Inputs = make([]TxInput, len(tx.Vin))
		logged := false
		for i := range tx.Vin {
			input := &tx.Vin[i]
			tai := &ta.Inputs[i]
			btxID, err := d.chainParser.PackTxid(input.Txid)
			if err != nil {
				// do not process inputs without input txid
				if err == bchain.ErrTxidMissing {
					continue
				}
				return err
			}
			stxID := string(btxID)
			ita, e := txAddressesMap[stxID]
			if !e {
				ita, err = d.getTxAddresses(btxID)
				if err != nil {
					return err
				}
				if ita == nil {
					// allow parser to process unknown input, some coins may implement special handling, default is to log warning
					tai.AddrDesc = d.chainParser.GetAddrDescForUnknownInput(tx, i)
					continue
				}
				txAddressesMap[stxID] = ita
				d.cbs.txAddressesMiss++
			} else {
				d.cbs.txAddressesHit++
			}
			if len(ita.Outputs) <= int(input.Vout) {
				glog.Warningf("rocksdb: height %d, tx %v, input tx %v vout %v is out of bounds of stored tx", block.Height, tx.Txid, input.Txid, input.Vout)
				continue
			}
			spentOutput := &ita.Outputs[int(input.Vout)]
			if spentOutput.Spent {
				glog.Warningf("rocksdb: height %d, tx %v, input tx %v vout %v is double spend", block.Height, tx.Txid, input.Txid, input.Vout)
			}
			if gf != nil {
				gf.AddAddrDesc(spentOutput.AddrDesc, tx)
			}
			tai.AddrDesc = spentOutput.AddrDesc
			tai.ValueSat = spentOutput.ValueSat
			tai.BcashToken = spentOutput.BcashToken
			// mark the output as spent in tx
			spentOutput.Spent = true
			if d.extendedIndex {
				spentOutput.SpentTxid = tx.Txid
				spentOutput.SpentIndex = uint32(i)
				spentOutput.SpentHeight = block.Height
				tai.Txid = input.Txid
				tai.Vout = input.Vout
			}
			if len(spentOutput.AddrDesc) == 0 {
				if !logged {
					glog.V(1).Infof("rocksdb: height %d, tx %v, input tx %v vout %v skipping empty address", block.Height, tx.Txid, input.Txid, input.Vout)
					logged = true
				}
				continue
			}
			if d.chainParser.IsAddrDescIndexable(spentOutput.AddrDesc) {
				strAddrDesc := string(spentOutput.AddrDesc)
				balance, e := balances[strAddrDesc]
				if !e {
					balance, err = d.GetAddrDescBalance(spentOutput.AddrDesc, addressBalanceDetailUTXOIndexed)
					if err != nil {
						return err
					}
					if balance == nil {
						balance = &AddrBalance{}
					}
					balances[strAddrDesc] = balance
					d.cbs.balancesMiss++
				} else {
					d.cbs.balancesHit++
				}
				counted := addToAddressesMap(addresses, strAddrDesc, spendingTxid, ^int32(i))
				if !counted {
					balance.Txs++
				}
				balance.BalanceSat.Sub(&balance.BalanceSat, &spentOutput.ValueSat)
				balance.markUtxoAsSpent(btxID, int32(input.Vout))
				if balance.BalanceSat.Sign() < 0 {
					d.resetValueSatToZero(&balance.BalanceSat, spentOutput.AddrDesc, "balance")
				}
				balance.SentSat.Add(&balance.SentSat, &spentOutput.ValueSat)
			}
		}
	}

	err := d.processBcashTokens(block, addresses, bcashTokens, &blockTxIDs, blockTxAddresses)
	if err != nil {
		return err
	}

	return nil
}

// addToAddressesMap maintains mapping between addresses and transactions in one block
// the method assumes that outputs in the block are processed before the inputs
// the return value is true if the tx was processed before, to not to count the tx multiple times
func addToAddressesMap(addresses addressesMap, strAddrDesc string, btxID []byte, index int32) bool {
	// check that the address was already processed in this block
	// if not found, it has certainly not been counted
	at, found := addresses[strAddrDesc]
	if found {
		// if the tx is already in the slice, append the index to the array of indexes
		for i, t := range at {
			if bytes.Equal(btxID, t.btxID) {
				at[i].indexes = append(t.indexes, index)
				return true
			}
		}
	}
	addresses[strAddrDesc] = append(at, txIndexes{
		btxID:   btxID,
		indexes: []int32{index},
	})
	return false
}

func (d *RocksDB) getTxIndexesForAddressAndBlock(addrDesc bchain.AddressDescriptor, height uint32) ([]txIndexes, error) {
	key := packAddressKey(addrDesc, height)
	val, err := d.db.GetCF(d.ro, d.cfh[cfAddresses], key)
	if err != nil {
		return nil, err
	}
	defer val.Free()
	// nil data means the key was not found in DB
	if val.Data() == nil {
		return nil, nil
	}
	rv, err := d.unpackTxIndexes(val.Data())
	if err != nil {
		return nil, err
	}
	return rv, nil
}

func (d *RocksDB) storeAddresses(wb *grocksdb.WriteBatch, height uint32, addresses addressesMap) error {
	for addrDesc, txi := range addresses {
		ba := bchain.AddressDescriptor(addrDesc)
		key := packAddressKey(ba, height)
		val := d.packTxIndexes(txi)
		wb.PutCF(d.cfh[cfAddresses], key, val)
	}
	return nil
}

func (d *RocksDB) storeTxAddresses(wb *grocksdb.WriteBatch, am map[string]*TxAddresses) error {
	varBuf := make([]byte, maxPackedBigintBytes)
	buf := make([]byte, 1024)
	for txID, ta := range am {
		buf = d.packTxAddresses(ta, buf, varBuf)
		wb.PutCF(d.cfh[cfTxAddresses], []byte(txID), buf)
	}
	return nil
}

func (d *RocksDB) storeBalances(wb *grocksdb.WriteBatch, abm map[string]*AddrBalance) error {
	// allocate buffer initial buffer
	buf := make([]byte, 1024)
	varBuf := make([]byte, maxPackedBigintBytes)
	for addrDesc, ab := range abm {
		// balance with 0 transactions is removed from db - happens on disconnect
		if ab == nil || ab.Txs <= 0 {
			wb.DeleteCF(d.cfh[cfAddressBalance], bchain.AddressDescriptor(addrDesc))
		} else {
			buf = d.packAddrBalance(ab, buf, varBuf)
			wb.PutCF(d.cfh[cfAddressBalance], bchain.AddressDescriptor(addrDesc), buf)
		}
	}
	return nil
}

func (d *RocksDB) cleanupBlockTxs(wb *grocksdb.WriteBatch, block *bchain.Block) error {
	keep := d.chainParser.KeepBlockAddresses()
	// cleanup old block address
	if block.Height > uint32(keep) {
		for rh := block.Height - uint32(keep); rh > 0; rh-- {
			key := packUint(rh)
			val, err := d.db.GetCF(d.ro, d.cfh[cfBlockTxs], key)
			if err != nil {
				return err
			}
			// nil data means the key was not found in DB
			if val.Data() == nil {
				val.Free()
				break
			}
			val.Free()
			wb.DeleteCF(d.cfh[cfBlockTxs], key)
		}
	}
	return nil
}

func (d *RocksDB) storeAndCleanupBlockTxs(wb *grocksdb.WriteBatch, block *bchain.Block) error {
	pl := d.chainParser.PackedTxidLen()
	buf := make([]byte, 0, pl*len(block.Txs))
	varBuf := make([]byte, vlq.MaxLen64)
	zeroTx := make([]byte, pl)
	for i := range block.Txs {
		tx := &block.Txs[i]
		o := make([]outpoint, len(tx.Vin))
		for v := range tx.Vin {
			vin := &tx.Vin[v]
			btxID, err := d.chainParser.PackTxid(vin.Txid)
			if err != nil {
				// do not process inputs without input txid
				if err == bchain.ErrTxidMissing {
					btxID = zeroTx
				} else {
					return err
				}
			}
			o[v].btxID = btxID
			o[v].index = int32(vin.Vout)
		}
		btxID, err := d.chainParser.PackTxid(tx.Txid)
		if err != nil {
			return err
		}
		buf = append(buf, btxID...)
		l := packVaruint(uint(len(o)), varBuf)
		buf = append(buf, varBuf[:l]...)
		buf = append(buf, d.packOutpoints(o)...)
	}
	key := packUint(block.Height)
	wb.PutCF(d.cfh[cfBlockTxs], key, buf)
	return d.cleanupBlockTxs(wb, block)
}

func (d *RocksDB) getBlockTxs(height uint32) ([]blockTxs, error) {
	pl := d.chainParser.PackedTxidLen()
	val, err := d.db.GetCF(d.ro, d.cfh[cfBlockTxs], packUint(height))
	if err != nil {
		return nil, err
	}
	defer val.Free()
	buf := val.Data()
	bt := make([]blockTxs, 0, 8)
	for i := 0; i < len(buf); {
		if len(buf)-i < pl {
			glog.Error("rocksdb: Inconsistent data in blockTxs ", hex.EncodeToString(buf))
			return nil, errors.New("Inconsistent data in blockTxs")
		}
		txid := append([]byte(nil), buf[i:i+pl]...)
		i += pl
		o, ol, err := d.unpackNOutpoints(buf[i:])
		if err != nil {
			glog.Error("rocksdb: Inconsistent data in blockTxs ", hex.EncodeToString(buf))
			return nil, errors.New("Inconsistent data in blockTxs")
		}
		bt = append(bt, blockTxs{
			btxID:  txid,
			inputs: o,
		})
		i += ol
	}
	return bt, nil
}

// GetAddrDescBalance returns AddrBalance for given addrDesc
func (d *RocksDB) GetAddrDescBalance(addrDesc bchain.AddressDescriptor, detail AddressBalanceDetail) (*AddrBalance, error) {
	val, err := d.db.GetCF(d.ro, d.cfh[cfAddressBalance], addrDesc)
	if err != nil {
		return nil, err
	}
	defer val.Free()
	buf := val.Data()
	// 3 is minimum length of addrBalance - 1 byte txs, 1 byte sent, 1 byte balance
	if len(buf) < 3 {
		return nil, nil
	}
	return d.unpackAddrBalance(buf, d.chainParser.PackedTxidLen(), detail)
}

// GetAddressBalance returns address balance for an address or nil if address not found
func (d *RocksDB) GetAddressBalance(address string, detail AddressBalanceDetail) (*AddrBalance, error) {
	addrDesc, err := d.chainParser.GetAddrDescFromAddress(address)
	if err != nil {
		return nil, err
	}
	return d.GetAddrDescBalance(addrDesc, detail)
}

func (d *RocksDB) getTxAddresses(btxID []byte) (*TxAddresses, error) {
	val, err := d.db.GetCF(d.ro, d.cfh[cfTxAddresses], btxID)
	if err != nil {
		return nil, err
	}
	defer val.Free()
	buf := val.Data()
	// 2 is minimum length of addrBalance - 1 byte height, 1 byte inputs len, 1 byte outputs len
	if len(buf) < 3 {
		return nil, nil
	}
	return d.unpackTxAddresses(buf)
}

// GetTxAddresses returns TxAddresses for given txid or nil if not found
func (d *RocksDB) GetTxAddresses(txid string) (*TxAddresses, error) {
	btxID, err := d.chainParser.PackTxid(txid)
	if err != nil {
		return nil, err
	}
	return d.getTxAddresses(btxID)
}

// GetTxAddressesOutput returns Outputs[vout] of the transaction's TxAddresses
// record, or nil if the record or that output is not present. Unlike
// GetTxAddresses it does not unpack the whole record: inputs and preceding
// outputs are skipped without allocating, so resolving a single previous output
// costs O(1) allocations regardless of the referenced transaction's size.
func (d *RocksDB) GetTxAddressesOutput(txid string, vout uint32) (*TxOutput, error) {
	btxID, err := d.chainParser.PackTxid(txid)
	if err != nil {
		return nil, err
	}
	val, err := d.db.GetCF(d.ro, d.cfh[cfTxAddresses], btxID)
	if err != nil {
		return nil, err
	}
	defer val.Free()
	buf := val.Data()
	// 3 is minimum length of a txAddresses record - 1 byte height, 1 byte inputs len, 1 byte outputs len
	if len(buf) < 3 {
		return nil, nil
	}
	_, l := unpackVaruint(buf) // height
	if d.extendedIndex {
		_, n := unpackVaruint(buf[l:]) // vsize
		l += n
	}
	inputs, n := unpackVaruint(buf[l:])
	l += n
	for i := uint(0); i < inputs; i++ {
		l += d.packedTxInputLen(buf[l:])
	}
	outputs, n := unpackVaruint(buf[l:])
	l += n
	if uint(vout) >= outputs {
		return nil, nil
	}
	for i := uint(0); i < uint(vout); i++ {
		l += d.packedTxOutputLen(buf[l:])
	}
	var output TxOutput
	d.unpackTxOutput(&output, buf[l:])
	return &output, nil
}

// AddrDescForOutpoint is a function that returns address descriptor and value for given outpoint or nil if outpoint not found
func (d *RocksDB) AddrDescForOutpoint(outpoint bchain.Outpoint) (bchain.AddressDescriptor, *big.Int) {
	ta, err := d.GetTxAddresses(outpoint.Txid)
	if err != nil || ta == nil {
		return nil, nil
	}
	if outpoint.Vout < 0 {
		vin := ^outpoint.Vout
		if len(ta.Inputs) <= int(vin) {
			return nil, nil
		}
		return ta.Inputs[vin].AddrDesc, &ta.Inputs[vin].ValueSat
	}
	if len(ta.Outputs) <= int(outpoint.Vout) {
		return nil, nil
	}
	return ta.Outputs[outpoint.Vout].AddrDesc, &ta.Outputs[outpoint.Vout].ValueSat
}

func (d *RocksDB) packTxAddresses(ta *TxAddresses, buf []byte, varBuf []byte) []byte {
	buf = buf[:0]
	l := packVaruint(uint(ta.Height), varBuf)
	buf = append(buf, varBuf[:l]...)
	if d.extendedIndex {
		l = packVaruint(uint(ta.VSize), varBuf)
		buf = append(buf, varBuf[:l]...)
	}
	l = packVaruint(uint(len(ta.Inputs)), varBuf)
	buf = append(buf, varBuf[:l]...)
	for i := range ta.Inputs {
		buf = d.appendTxInput(&ta.Inputs[i], buf, varBuf)
	}
	l = packVaruint(uint(len(ta.Outputs)), varBuf)
	buf = append(buf, varBuf[:l]...)
	for i := range ta.Outputs {
		buf = d.appendTxOutput(&ta.Outputs[i], buf, varBuf)
	}
	return buf
}

func (d *RocksDB) appendTxInput(txi *TxInput, buf []byte, varBuf []byte) []byte {
	la := len(txi.AddrDesc)
	var l int
	if d.extendedIndex {
		if txi.Txid == "" {
			// coinbase transaction
			la = ^la
		}
		l = packVarint(la, varBuf)
		buf = append(buf, varBuf[:l]...)
		buf = append(buf, txi.AddrDesc...)
		l = packBigint(&txi.ValueSat, varBuf)
		buf = append(buf, varBuf[:l]...)

		if d.is.IsBCH() {
			if txi.BcashToken == nil {
				l := packVarint(0, varBuf)
				buf = append(buf, varBuf[:l]...)
			} else {
				tokenData := bch.PackTokenData(txi.BcashToken)
				l := packVarint(len(tokenData), varBuf)
				buf = append(buf, varBuf[:l]...)
				buf = append(buf, tokenData...)
			}
		}

		if la >= 0 {
			btxID, err := d.chainParser.PackTxid(txi.Txid)
			if err != nil {
				if err != bchain.ErrTxidMissing {
					glog.Error("Cannot pack txid ", txi.Txid)
				}
				btxID = make([]byte, d.chainParser.PackedTxidLen())
			}
			buf = append(buf, btxID...)
			l = packVaruint(uint(txi.Vout), varBuf)
			buf = append(buf, varBuf[:l]...)
		}
	} else {
		l = packVaruint(uint(la), varBuf)
		buf = append(buf, varBuf[:l]...)
		buf = append(buf, txi.AddrDesc...)
		l = packBigint(&txi.ValueSat, varBuf)
		buf = append(buf, varBuf[:l]...)

		if d.is.IsBCH() {
			if txi.BcashToken == nil {
				l := packVarint(0, varBuf)
				buf = append(buf, varBuf[:l]...)
			} else {
				tokenData := bch.PackTokenData(txi.BcashToken)
				l := packVarint(len(tokenData), varBuf)
				buf = append(buf, varBuf[:l]...)
				buf = append(buf, tokenData...)
			}
		}
	}
	return buf
}

func (d *RocksDB) appendTxOutput(txo *TxOutput, buf []byte, varBuf []byte) []byte {
	la := len(txo.AddrDesc)
	if txo.Spent {
		la = ^la
	}
	l := packVarint(la, varBuf)
	buf = append(buf, varBuf[:l]...)
	buf = append(buf, txo.AddrDesc...)
	l = packBigint(&txo.ValueSat, varBuf)
	buf = append(buf, varBuf[:l]...)

	if d.is.IsBCH() {
		if txo.BcashToken == nil {
			l := packVarint(0, varBuf)
			buf = append(buf, varBuf[:l]...)
		} else {
			tokenData := bch.PackTokenData(txo.BcashToken)
			l := packVarint(len(tokenData), varBuf)
			buf = append(buf, varBuf[:l]...)
			buf = append(buf, tokenData...)
		}
	}

	if d.extendedIndex && txo.Spent {
		btxID, err := d.chainParser.PackTxid(txo.SpentTxid)
		if err != nil {
			if err != bchain.ErrTxidMissing {
				glog.Error("Cannot pack txid ", txo.SpentTxid)
			}
			btxID = make([]byte, d.chainParser.PackedTxidLen())
		}
		buf = append(buf, btxID...)
		l = packVaruint(uint(txo.SpentIndex), varBuf)
		buf = append(buf, varBuf[:l]...)
		l = packVaruint(uint(txo.SpentHeight), varBuf)
		buf = append(buf, varBuf[:l]...)
	}
	return buf
}

func (d *RocksDB) unpackAddrBalance(buf []byte, txidUnpackedLen int, detail AddressBalanceDetail) (*AddrBalance, error) {
	txs, l := unpackVaruint(buf)
	sentSat, sl := unpackBigint(buf[l:])
	balanceSat, bl := unpackBigint(buf[l+sl:])
	l = l + sl + bl
	ab := &AddrBalance{
		Txs:        uint32(txs),
		SentSat:    sentSat,
		BalanceSat: balanceSat,
	}
	if detail != AddressBalanceDetailNoUTXO {
		// estimate the size of utxos to avoid reallocation
		ab.Utxos = make([]Utxo, 0, len(buf[l:])/txidUnpackedLen+3)
		// ab.utxosMap = make(map[string]int, cap(ab.Utxos))
		for len(buf[l:]) >= txidUnpackedLen+3 {
			btxID := append([]byte(nil), buf[l:l+txidUnpackedLen]...)
			l += txidUnpackedLen
			vout, ll := unpackVaruint(buf[l:])
			l += ll
			height, ll := unpackVaruint(buf[l:])
			l += ll
			valueSat, ll := unpackBigint(buf[l:])
			l += ll

			var bcashToken *bchain.BcashToken
			if d.is.IsBCH() && len(buf[l:]) > 0 {
				tokenLen, tl := unpackVarint(buf[l:])
				l += tl
				var err error
				if tokenLen > 0 && len(buf[l:]) >= tokenLen {
					bcashToken, ll, err = bch.UnpackTokenData(buf[l:])
					if err == nil && ll == tokenLen {
						l += ll
					}
				}
			}

			u := Utxo{
				BtxID:      btxID,
				Vout:       int32(vout),
				Height:     uint32(height),
				ValueSat:   valueSat,
				BcashToken: bcashToken,
			}
			if detail == AddressBalanceDetailUTXO {
				ab.Utxos = append(ab.Utxos, u)
			} else {
				ab.addUtxo(&u)
			}
		}
	}
	return ab, nil
}

func (d *RocksDB) packAddrBalance(ab *AddrBalance, buf, varBuf []byte) []byte {
	buf = buf[:0]
	l := packVaruint(uint(ab.Txs), varBuf)
	buf = append(buf, varBuf[:l]...)
	l = packBigint(&ab.SentSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	l = packBigint(&ab.BalanceSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	for _, utxo := range ab.Utxos {
		// if Vout < 0, utxo is marked as spent and removed from the entry
		if utxo.Vout >= 0 {
			buf = append(buf, utxo.BtxID...)
			l = packVaruint(uint(utxo.Vout), varBuf)
			buf = append(buf, varBuf[:l]...)
			l = packVaruint(uint(utxo.Height), varBuf)
			buf = append(buf, varBuf[:l]...)
			l = packBigint(&utxo.ValueSat, varBuf)
			buf = append(buf, varBuf[:l]...)

			if d.is.IsBCH() && len(buf[l:]) > 0 {
				if utxo.BcashToken == nil {
					l := packVarint(0, varBuf)
					buf = append(buf, varBuf[:l]...)
				} else {
					tokenData := bch.PackTokenData(utxo.BcashToken)
					l := packVarint(len(tokenData), varBuf)
					buf = append(buf, varBuf[:l]...)
					buf = append(buf, tokenData...)
				}
			}
		}
	}
	return buf
}

func (d *RocksDB) unpackTxAddresses(buf []byte) (*TxAddresses, error) {
	ta := TxAddresses{}
	height, l := unpackVaruint(buf)
	ta.Height = uint32(height)
	if d.extendedIndex {
		vsize, ll := unpackVaruint(buf[l:])
		ta.VSize = uint32(vsize)
		l += ll
	}
	inputs, ll := unpackVaruint(buf[l:])
	l += ll
	ta.Inputs = make([]TxInput, inputs)
	for i := uint(0); i < inputs; i++ {
		l += d.unpackTxInput(&ta.Inputs[i], buf[l:])
	}
	outputs, ll := unpackVaruint(buf[l:])
	l += ll
	ta.Outputs = make([]TxOutput, outputs)
	for i := uint(0); i < outputs; i++ {
		l += d.unpackTxOutput(&ta.Outputs[i], buf[l:])
	}
	return &ta, nil
}

func (d *RocksDB) unpackTxInput(ti *TxInput, buf []byte) int {
	if d.extendedIndex {
		al, l := unpackVarint(buf)
		var coinbase bool
		if al < 0 {
			coinbase = true
			al = ^al
		}
		ti.AddrDesc = append([]byte(nil), buf[l:l+al]...)
		al += l
		ti.ValueSat, l = unpackBigint(buf[al:])
		al += l

		if d.is.IsBCH() && len(buf[al:]) > 0 {
			tokenLen, tl := unpackVarint(buf[al:])
			al += tl
			if tokenLen > 0 && len(buf[al:]) >= tokenLen {
				bcashToken, ll, err := bch.UnpackTokenData(buf[al:])
				if err == nil && ll == tokenLen {
					al += ll
					ti.BcashToken = bcashToken
				}
			}
		}

		if !coinbase {
			l = d.chainParser.PackedTxidLen()
			ti.Txid, _ = d.chainParser.UnpackTxid(buf[al : al+l])
			al += l
			var i uint
			i, l = unpackVaruint(buf[al:])
			ti.Vout = uint32(i)
			al += l
		}
		return al
	} else {
		al, l := unpackVaruint(buf)
		ti.AddrDesc = append([]byte(nil), buf[l:l+int(al)]...)
		al += uint(l)
		ti.ValueSat, l = unpackBigint(buf[al:])
		al += uint(l)

		if d.is.IsBCH() && len(buf[al:]) > 0 {
			tokenLen, tl := unpackVarint(buf[al:])
			al += uint(tl)
			if tokenLen > 0 && len(buf[al:]) >= tokenLen {
				bcashToken, ll, err := bch.UnpackTokenData(buf[al:])
				if err == nil && ll == tokenLen {
					al += uint(ll)
					ti.BcashToken = bcashToken
				}
			}
		}

		return int(al)
	}
}

func (d *RocksDB) unpackTxOutput(to *TxOutput, buf []byte) int {
	al, l := unpackVarint(buf)
	if al < 0 {
		to.Spent = true
		al = ^al
	}
	to.AddrDesc = append([]byte(nil), buf[l:l+al]...)
	al += l
	to.ValueSat, l = unpackBigint(buf[al:])
	al += l

	if d.is.IsBCH() && len(buf[al:]) > 0 {
		tokenLen, tl := unpackVarint(buf[al:])
		al += tl
		if tokenLen > 0 && len(buf[al:]) >= tokenLen {
			bcashToken, ll, err := bch.UnpackTokenData(buf[al:])
			if err == nil && ll == tokenLen {
				al += ll
				to.BcashToken = bcashToken
			}
		}
	}

	if d.extendedIndex && to.Spent {
		l = d.chainParser.PackedTxidLen()
		to.SpentTxid, _ = d.chainParser.UnpackTxid(buf[al : al+l])
		al += l
		var i uint
		i, l = unpackVaruint(buf[al:])
		al += l
		to.SpentIndex = uint32(i)
		i, l = unpackVaruint(buf[al:])
		to.SpentHeight = uint32(i)
		al += l
	}
	return al
}

// packedTxInputLen returns the byte length of the packed input at the start of buf
// without allocating. Keep in sync with appendTxInput/unpackTxInput.
func (d *RocksDB) packedTxInputLen(buf []byte) int {
	if d.extendedIndex {
		al, pos := unpackVarint(buf)
		coinbase := al < 0
		if coinbase {
			al = ^al
		}
		pos += al                // addrDesc
		pos += int(buf[pos]) + 1 // value (1-byte length prefix + bytes)
		if d.is.IsBCH() {
			length, n := unpackVarint(buf[pos:])
			pos += n + length
		}
		if !coinbase {
			pos += d.chainParser.PackedTxidLen() // prev txid
			_, n := unpackVaruint(buf[pos:])     // prev vout
			pos += n
		}
		return pos
	}
	al, pos := unpackVaruint(buf)
	pos += int(al)           // addrDesc
	pos += int(buf[pos]) + 1 // value
	if d.is.IsBCH() {
		length, n := unpackVarint(buf[pos:])
		pos += n + length
	}
	return pos
}

// packedTxOutputLen returns the byte length of the packed output at the start of buf
// without allocating. Keep in sync with appendTxOutput/unpackTxOutput.
func (d *RocksDB) packedTxOutputLen(buf []byte) int {
	al, pos := unpackVarint(buf)
	spent := al < 0
	if spent {
		al = ^al
	}
	pos += al                // addrDesc
	pos += int(buf[pos]) + 1 // value
	if d.is.IsBCH() {
		length, n := unpackVarint(buf[pos:])
		pos += n + length
	}
	if d.extendedIndex && spent {
		pos += d.chainParser.PackedTxidLen() // spent txid
		_, n := unpackVaruint(buf[pos:])     // spent index
		pos += n
		_, n = unpackVaruint(buf[pos:]) // spent height
		pos += n
	}
	return pos
}

func (d *RocksDB) packTxIndexes(txi []txIndexes) []byte {
	buf := make([]byte, 0, 32)
	bvout := make([]byte, vlq.MaxLen32)
	// store the txs in reverse order for ordering from newest to oldest
	for j := len(txi) - 1; j >= 0; j-- {
		t := &txi[j]
		buf = append(buf, []byte(t.btxID)...)
		for i, index := range t.indexes {
			index <<= 1
			if i == len(t.indexes)-1 {
				index |= 1
			}
			l := packVarint32(index, bvout)
			buf = append(buf, bvout[:l]...)
		}
	}
	return buf
}

func (d *RocksDB) unpackTxIndexes(buf []byte) ([]txIndexes, error) {
	var retval []txIndexes
	txidUnpackedLen := d.chainParser.PackedTxidLen()
	for len(buf) > txidUnpackedLen {
		btxID := make([]byte, txidUnpackedLen)
		copy(btxID, buf[:txidUnpackedLen])
		indexes := make([]int32, 0, 16)
		buf = buf[txidUnpackedLen:]
		for {
			index, l := unpackVarint32(buf)
			indexes = append(indexes, index>>1)
			buf = buf[l:]
			if index&1 == 1 {
				break
			}
		}
		retval = append(retval, txIndexes{
			btxID:   btxID,
			indexes: indexes,
		})
	}
	// reverse the return values, packTxIndexes is storing it in reverse
	for i, j := 0, len(retval)-1; i < j; i, j = i+1, j-1 {
		retval[i], retval[j] = retval[j], retval[i]
	}
	return retval, nil
}

func (d *RocksDB) packOutpoints(outpoints []outpoint) []byte {
	buf := make([]byte, 0, 32)
	bvout := make([]byte, vlq.MaxLen32)
	for _, o := range outpoints {
		l := packVarint32(o.index, bvout)
		buf = append(buf, []byte(o.btxID)...)
		buf = append(buf, bvout[:l]...)
	}
	return buf
}

func (d *RocksDB) unpackNOutpoints(buf []byte) ([]outpoint, int, error) {
	txidUnpackedLen := d.chainParser.PackedTxidLen()
	n, p := unpackVaruint(buf)
	outpoints := make([]outpoint, n)
	for i := uint(0); i < n; i++ {
		if p+txidUnpackedLen >= len(buf) {
			return nil, 0, errors.New("Inconsistent data in unpackNOutpoints")
		}
		btxID := append([]byte(nil), buf[p:p+txidUnpackedLen]...)
		p += txidUnpackedLen
		vout, voutLen := unpackVarint32(buf[p:])
		p += voutLen
		outpoints[i] = outpoint{
			btxID: btxID,
			index: vout,
		}
	}
	return outpoints, p, nil
}

// Block index

// BlockInfo holds information about blocks kept in column height
type BlockInfo struct {
	Hash   string
	Time   int64
	Txs    uint32
	Size   uint32
	Height uint32 // Height is not packed!
}

func (d *RocksDB) packBlockInfo(block *BlockInfo) ([]byte, error) {
	packed := make([]byte, 0, 64)
	varBuf := make([]byte, vlq.MaxLen64)
	b, err := d.chainParser.PackBlockHash(block.Hash)
	if err != nil {
		return nil, err
	}
	pl := d.chainParser.PackedTxidLen()
	if len(b) != pl {
		glog.Warning("Non standard block hash for height ", block.Height, ", hash [", block.Hash, "]")
		if len(b) > pl {
			b = b[:pl]
		} else {
			b = append(b, make([]byte, pl-len(b))...)
		}
	}
	packed = append(packed, b...)
	packed = append(packed, packUint(uint32(block.Time))...)
	l := packVaruint(uint(block.Txs), varBuf)
	packed = append(packed, varBuf[:l]...)
	l = packVaruint(uint(block.Size), varBuf)
	packed = append(packed, varBuf[:l]...)
	return packed, nil
}

func (d *RocksDB) unpackBlockInfo(buf []byte) (*BlockInfo, error) {
	pl := d.chainParser.PackedTxidLen()
	// minimum length is PackedTxidLen + 4 bytes time + 1 byte txs + 1 byte size
	if len(buf) < pl+4+2 {
		return nil, nil
	}
	txid, err := d.chainParser.UnpackBlockHash(buf[:pl])
	if err != nil {
		return nil, err
	}
	t := unpackUint(buf[pl:])
	txs, l := unpackVaruint(buf[pl+4:])
	size, _ := unpackVaruint(buf[pl+4+l:])
	return &BlockInfo{
		Hash: txid,
		Time: int64(t),
		Txs:  uint32(txs),
		Size: uint32(size),
	}, nil
}

// GetBestBlock returns the block hash of the block with highest height in the db
func (d *RocksDB) GetBestBlock() (uint32, string, error) {
	it := d.db.NewIteratorCF(d.ro, d.cfh[cfHeight])
	defer it.Close()
	if it.SeekToLast(); it.Valid() {
		bestHeight := unpackUint(it.Key().Data())
		info, err := d.unpackBlockInfo(it.Value().Data())
		if info != nil {
			if glog.V(1) {
				glog.Infof("rocksdb: bestblock %d %+v", bestHeight, info)
			}
			return bestHeight, info.Hash, err
		}
	}
	return 0, "", nil
}

// GetBlockHash returns block hash at given height or empty string if not found
func (d *RocksDB) GetBlockHash(height uint32) (string, error) {
	key := packUint(height)
	val, err := d.db.GetCF(d.ro, d.cfh[cfHeight], key)
	if err != nil {
		return "", err
	}
	defer val.Free()
	info, err := d.unpackBlockInfo(val.Data())
	if info == nil {
		return "", err
	}
	return info.Hash, nil
}

// GetBlockInfo returns block info stored in db
func (d *RocksDB) GetBlockInfo(height uint32) (*BlockInfo, error) {
	key := packUint(height)
	val, err := d.db.GetCF(d.ro, d.cfh[cfHeight], key)
	if err != nil {
		return nil, err
	}
	defer val.Free()
	bi, err := d.unpackBlockInfo(val.Data())
	if err != nil || bi == nil {
		return nil, err
	}
	bi.Height = height
	return bi, err
}

func (d *RocksDB) writeHeightFromBlock(wb *grocksdb.WriteBatch, block *bchain.Block, op int) error {
	return d.writeHeight(wb, block.Height, &BlockInfo{
		Hash:   block.Hash,
		Time:   block.Time,
		Txs:    uint32(len(block.Txs)),
		Size:   uint32(block.Size),
		Height: block.Height,
	}, op)
}

func (d *RocksDB) writeHeight(wb *grocksdb.WriteBatch, height uint32, bi *BlockInfo, op int) error {
	key := packUint(height)
	switch op {
	case opInsert:
		val, err := d.packBlockInfo(bi)
		if err != nil {
			return err
		}
		wb.PutCF(d.cfh[cfHeight], key, val)
		d.is.UpdateBestHeight(height)
	case opDelete:
		wb.DeleteCF(d.cfh[cfHeight], key)
		d.is.UpdateBestHeight(height - 1)
	}
	return nil
}

// Disconnect blocks

func (d *RocksDB) disconnectTxAddressesInputs(wb *grocksdb.WriteBatch, btxID []byte, inputs []outpoint, txa *TxAddresses, txAddressesToUpdate map[string]*TxAddresses,
	getAddressBalance func(addrDesc bchain.AddressDescriptor) (*AddrBalance, error),
	addressFoundInTx func(addrDesc bchain.AddressDescriptor, btxID []byte) bool) error {
	var err error
	var balance *AddrBalance
	for i, t := range txa.Inputs {
		if len(t.AddrDesc) > 0 {
			input := &inputs[i]
			exist := addressFoundInTx(t.AddrDesc, btxID)
			s := string(input.btxID)
			sa, found := txAddressesToUpdate[s]
			if !found {
				sa, err = d.getTxAddresses(input.btxID)
				if err != nil {
					return err
				}
				if sa != nil {
					txAddressesToUpdate[s] = sa
				}
			}
			var inputHeight uint32
			if sa != nil {
				sa.Outputs[input.index].Spent = false
				inputHeight = sa.Height
			}
			if d.chainParser.IsAddrDescIndexable(t.AddrDesc) {
				balance, err = getAddressBalance(t.AddrDesc)
				if err != nil {
					return err
				}
				if balance != nil {
					// subtract number of txs only once
					if !exist {
						balance.Txs--
					}
					balance.SentSat.Sub(&balance.SentSat, &t.ValueSat)
					if balance.SentSat.Sign() < 0 {
						d.resetValueSatToZero(&balance.SentSat, t.AddrDesc, "sent amount")
					}
					balance.BalanceSat.Add(&balance.BalanceSat, &t.ValueSat)
					balance.addUtxoInDisconnect(&Utxo{
						BtxID:      input.btxID,
						Vout:       input.index,
						Height:     inputHeight,
						ValueSat:   t.ValueSat,
						BcashToken: t.BcashToken,
					})
				} else {
					ad, _, _ := d.chainParser.GetAddressesFromAddrDesc(t.AddrDesc)
					glog.Warningf("Balance for address %s (%s) not found", ad, t.AddrDesc)
				}
			}
		}
	}
	return nil
}

func (d *RocksDB) disconnectTxAddressesOutputs(wb *grocksdb.WriteBatch, btxID []byte, txa *TxAddresses,
	getAddressBalance func(addrDesc bchain.AddressDescriptor) (*AddrBalance, error),
	addressFoundInTx func(addrDesc bchain.AddressDescriptor, btxID []byte) bool) error {
	for i, t := range txa.Outputs {
		if len(t.AddrDesc) > 0 {
			exist := addressFoundInTx(t.AddrDesc, btxID)
			if d.chainParser.IsAddrDescIndexable(t.AddrDesc) {
				balance, err := getAddressBalance(t.AddrDesc)
				if err != nil {
					return err
				}
				if balance != nil {
					// subtract number of txs only once
					if !exist {
						balance.Txs--
					}
					balance.BalanceSat.Sub(&balance.BalanceSat, &t.ValueSat)
					if balance.BalanceSat.Sign() < 0 {
						d.resetValueSatToZero(&balance.BalanceSat, t.AddrDesc, "balance")
					}
					balance.markUtxoAsSpent(btxID, int32(i))
				} else {
					ad, _, _ := d.chainParser.GetAddressesFromAddrDesc(t.AddrDesc)
					glog.Warningf("Balance for address %s (%s) not found", ad, t.AddrDesc)
				}
			}
		}
	}
	return nil
}

func (d *RocksDB) disconnectBlockFilter(wb *grocksdb.WriteBatch, height uint32) error {
	blockHash, err := d.GetBlockHash(height)
	if err != nil {
		return err
	}
	blockHashBytes, err := hex.DecodeString(blockHash)
	if err != nil {
		return err
	}
	wb.DeleteCF(d.cfh[cfBlockFilter], blockHashBytes)
	return nil
}

func (d *RocksDB) disconnectBlock(height uint32, blockTxs []blockTxs) error {
	wb := grocksdb.NewWriteBatch()
	defer wb.Destroy()
	txAddressesToUpdate := make(map[string]*TxAddresses)
	txAddresses := make([]*TxAddresses, len(blockTxs))
	txsToDelete := make(map[string]struct{})

	balances := make(map[string]*AddrBalance)
	getAddressBalance := func(addrDesc bchain.AddressDescriptor) (*AddrBalance, error) {
		var err error
		s := string(addrDesc)
		b, fb := balances[s]
		if !fb {
			b, err = d.GetAddrDescBalance(addrDesc, addressBalanceDetailUTXOIndexed)
			if err != nil {
				return nil, err
			}
			balances[s] = b
		}
		return b, nil
	}

	// all addresses in the block are stored in blockAddressesTxs, together with a map of transactions where they appear
	blockAddressesTxs := make(map[string]map[string]struct{})
	// addressFoundInTx handles updates of the blockAddressesTxs map and returns true if the address+tx was already encountered
	addressFoundInTx := func(addrDesc bchain.AddressDescriptor, btxID []byte) bool {
		sAddrDesc := string(addrDesc)
		sBtxID := string(btxID)
		a, exist := blockAddressesTxs[sAddrDesc]
		if !exist {
			blockAddressesTxs[sAddrDesc] = map[string]struct{}{sBtxID: {}}
		} else {
			_, exist = a[sBtxID]
			if !exist {
				a[sBtxID] = struct{}{}
			}
		}
		return exist
	}

	glog.Info("Disconnecting block ", height, " containing ", len(blockTxs), " transactions")
	// when connecting block, outputs are processed first
	// when disconnecting, inputs must be reversed first
	for i := range blockTxs {
		btxID := blockTxs[i].btxID
		s := string(btxID)
		txsToDelete[s] = struct{}{}
		txa, err := d.getTxAddresses(btxID)
		if err != nil {
			return err
		}
		if txa == nil {
			ut, _ := d.chainParser.UnpackTxid(btxID)
			glog.Warning("TxAddress for txid ", ut, " not found")
			continue
		}
		txAddresses[i] = txa
		if err := d.disconnectTxAddressesInputs(wb, btxID, blockTxs[i].inputs, txa, txAddressesToUpdate, getAddressBalance, addressFoundInTx); err != nil {
			return err
		}
	}
	for i := range blockTxs {
		btxID := blockTxs[i].btxID
		txa := txAddresses[i]
		if txa == nil {
			continue
		}
		if err := d.disconnectTxAddressesOutputs(wb, btxID, txa, getAddressBalance, addressFoundInTx); err != nil {
			return err
		}
	}
	for a := range blockAddressesTxs {
		key := packAddressKey([]byte(a), height)
		wb.DeleteCF(d.cfh[cfAddresses], key)
	}
	key := packUint(height)
	wb.DeleteCF(d.cfh[cfBlockTxs], key)
	wb.DeleteCF(d.cfh[cfHeight], key)
	d.storeTxAddresses(wb, txAddressesToUpdate)
	d.storeBalancesDisconnect(wb, balances)
	for s := range txsToDelete {
		b := []byte(s)
		wb.DeleteCF(d.cfh[cfTransactions], b)
		wb.DeleteCF(d.cfh[cfTxAddresses], b)
	}
	if err := d.disconnectBlockFilter(wb, height); err != nil {
		return err
	}
	return d.WriteBatch(wb)
}

// DisconnectBlockRangeBitcoinType removes all data belonging to blocks in range lower-higher
// it is able to disconnect only blocks for which there are data in the blockTxs column
func (d *RocksDB) DisconnectBlockRangeBitcoinType(lower uint32, higher uint32) error {
	blocks := make([][]blockTxs, higher-lower+1)
	for height := lower; height <= higher; height++ {
		blockTxs, err := d.getBlockTxs(height)
		if err != nil {
			return err
		}
		if len(blockTxs) == 0 {
			return errors.Errorf("Cannot disconnect blocks with height %v and lower. It is necessary to rebuild index.", height)
		}
		blocks[height-lower] = blockTxs
	}
	for height := higher; height >= lower; height-- {
		err := d.disconnectBlock(height, blocks[height-lower])
		if err != nil {
			return err
		}
	}
	d.is.RemoveLastBlockTimes(int(higher-lower) + 1)
	d.invalidateImmatureCoinbase()
	glog.Infof("rocksdb: blocks %d-%d disconnected", lower, higher)
	return nil
}

func (d *RocksDB) storeBalancesDisconnect(wb *grocksdb.WriteBatch, balances map[string]*AddrBalance) {
	for _, b := range balances {
		if b != nil {
			// remove spent utxos
			us := make([]Utxo, 0, len(b.Utxos))
			for _, u := range b.Utxos {
				// remove utxos marked as spent
				if u.Vout >= 0 {
					us = append(us, u)
				}
			}
			b.Utxos = us
			// sort utxos by height
			sort.SliceStable(b.Utxos, func(i, j int) bool {
				return b.Utxos[i].Height < b.Utxos[j].Height
			})
		}
	}
	d.storeBalances(wb, balances)

}
func dirSize(path string) (int64, error) {
	var size int64
	err := filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil {
			if !info.IsDir() {
				size += info.Size()
			}
		}
		return err
	})
	return size, err
}

// limit the number of size on disk calculations by restricting it to once a minute
var databaseSizeOnDisk int64
var nextDatabaseSizeOnDisk time.Time
var databaseSizeOnDiskMux sync.Mutex

// DatabaseSizeOnDisk returns size of the database in bytes
func (d *RocksDB) DatabaseSizeOnDisk() int64 {
	databaseSizeOnDiskMux.Lock()
	defer databaseSizeOnDiskMux.Unlock()
	now := time.Now().UTC()
	if now.Before(nextDatabaseSizeOnDisk) {
		return databaseSizeOnDisk
	}
	size, err := dirSize(d.path)
	if err != nil {
		glog.Warning("rocksdb: DatabaseSizeOnDisk: ", err)
		return 0
	}
	databaseSizeOnDisk = size
	nextDatabaseSizeOnDisk = now.Add(60 * time.Second)
	return size
}

// GetTx returns transaction stored in db and height of the block containing it
func (d *RocksDB) GetTx(txid string) (*bchain.Tx, uint32, error) {
	key, err := d.chainParser.PackTxid(txid)
	if err != nil {
		return nil, 0, err
	}
	val, err := d.db.GetCF(d.ro, d.cfh[cfTransactions], key)
	if err != nil {
		return nil, 0, err
	}
	defer val.Free()
	data := val.Data()
	if len(data) > 4 {
		return d.chainParser.UnpackTx(data)
	}
	return nil, 0, nil
}

// PutTx stores transactions in db
func (d *RocksDB) PutTx(tx *bchain.Tx, height uint32, blockTime int64) error {
	key, err := d.chainParser.PackTxid(tx.Txid)
	if err != nil {
		return nil
	}
	buf, err := d.chainParser.PackTx(tx, height, blockTime)
	if err != nil {
		return err
	}
	err = d.db.PutCF(d.wo, d.cfh[cfTransactions], key, buf)
	if err == nil {
		d.is.AddDBColumnStats(cfTransactions, 1, int64(len(key)), int64(len(buf)))
	}
	return err
}

// DeleteTx removes transactions from db
func (d *RocksDB) DeleteTx(txid string) error {
	key, err := d.chainParser.PackTxid(txid)
	if err != nil {
		return nil
	}
	// use write batch so that this delete matches other deletes
	wb := grocksdb.NewWriteBatch()
	defer wb.Destroy()
	d.internalDeleteTx(wb, key)
	return d.WriteBatch(wb)
}

// internalDeleteTx checks if tx is cached and updates internal state accordingly
func (d *RocksDB) internalDeleteTx(wb *grocksdb.WriteBatch, key []byte) {
	val, err := d.db.GetCF(d.ro, d.cfh[cfTransactions], key)
	// ignore error, it is only for statistics
	if err == nil {
		l := len(val.Data())
		if l > 0 {
			d.is.AddDBColumnStats(cfTransactions, -1, int64(-len(key)), int64(-l))
		}
		defer val.Free()
	}
	wb.DeleteCF(d.cfh[cfTransactions], key)
}

// internal state
const internalStateKey = "internalState"

func (d *RocksDB) loadBlockTimes() ([]uint32, error) {
	var times []uint32
	it := d.db.NewIteratorCF(d.ro, d.cfh[cfHeight])
	defer it.Close()
	counter := uint32(0)
	time := uint32(0)
	for it.SeekToFirst(); it.Valid(); it.Next() {
		height := unpackUint(it.Key().Data())
		if height > counter {
			glog.Warning("gap in cfHeight: expecting ", counter, ", got ", height)
			for ; counter < height; counter++ {
				times = append(times, time)
			}
		}
		counter++
		info, err := d.unpackBlockInfo(it.Value().Data())
		if err != nil {
			return nil, err
		}
		if info != nil {
			time = uint32(info.Time)
		}
		times = append(times, time)
	}
	return times, nil
}

func (d *RocksDB) setBlockTimes() {
	start := time.Now()
	bt, err := d.loadBlockTimes()
	if err != nil {
		glog.Error("rocksdb: cannot load block times ", err)
		return
	}
	avgBlockPeriodSeconds := d.is.SetBlockTimes(bt)
	if d.metrics != nil {
		d.metrics.AvgBlockPeriod.Set(avgBlockPeriodSeconds)
	}
	glog.Info("rocksdb: processed block times in ", time.Since(start))
}

func (d *RocksDB) migrateVersion5To6(sc, nc *common.InternalStateColumn) error {
	// upgrade of DB 5 to 6 for BitcoinType coins is possible
	// columns transactions and fiatRates must be cleared as they are not compatible
	if d.chainParser.GetChainType() == bchain.ChainBitcoinType {
		if nc.Name == "transactions" {
			d.db.DeleteRangeCF(d.wo, d.cfh[cfTransactions], []byte{0}, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
		} else if nc.Name == "fiatRates" {
			d.db.DeleteRangeCF(d.wo, d.cfh[cfFiatRates], []byte{0}, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
		}
		glog.Infof("Column %s upgraded from v%d to v%d", nc.Name, sc.Version, dbVersion)
	} else {
		return errors.Errorf("DB version %v of column '%v' does not match the required version %v. DB is not compatible.", sc.Version, sc.Name, dbVersion)
	}
	return nil
}

func (d *RocksDB) migrateAddrContractsToV7(approxRows int64) error {
	glog.Info("MigrateAddrContracts: starting, will process approximately ", approxRows, " rows")
	var row int64
	var seekKey []byte
	// do not use cache
	ro := grocksdb.NewDefaultReadOptions()
	defer ro.Destroy()
	ro.SetFillCache(false)
	for {
		var addrDesc bchain.AddressDescriptor
		it := d.db.NewIteratorCF(ro, d.cfh[cfAddressContracts])
		if row == 0 {
			it.SeekToFirst()
		} else {
			glog.Info("MigrateAddrContracts: row ", row)
			it.Seek(seekKey)
			it.Next()
		}

		wb := grocksdb.NewWriteBatch()
		for count := 0; it.Valid() && count < refreshIterator; it.Next() {
			addrDesc = append([]byte{}, it.Key().Data()...)
			buf := it.Value().Data()
			count++
			row++
			acs, err := unpackAddrContractsV6(buf, addrDesc)
			if err != nil {
				glog.Error(err, ", ", hex.EncodeToString(buf))
				acs = &AddrContracts{}
			}
			repacked := packAddrContracts(acs)
			wb.PutCF(d.cfh[cfAddressContracts], addrDesc, repacked)
		}
		err := d.WriteBatch(wb)
		wb.Destroy()
		if err != nil {
			return errors.Errorf("error storing repacked data %v", err)
		}

		seekKey = addrDesc
		valid := it.Valid()
		it.Close()
		if !valid {
			break
		}
	}
	glog.Info("MigrateAddrContracts: finished, migrated ", row, " rows")
	return nil
}

func (d *RocksDB) migrateVersion6To7(sc, nc *common.InternalStateColumn) error {
	// DB v7 must migrate ethereum type column addressContracts
	if d.chainParser.GetChainType() == bchain.ChainEthereumType {
		if nc.Name == "addressContracts" {
			err := d.migrateAddrContractsToV7(sc.Rows)
			if err != nil {
				return err
			}
		} else if nc.Name == "transactions" {
			d.db.DeleteRangeCF(d.wo, d.cfh[cfTransactions], []byte{0}, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
		}
		glog.Infof("Column %s migrated from v%d to v%d", nc.Name, sc.Version, dbVersion)
	}
	return nil
}

// ensureV8Schema drops the addressAliases column family, obsolete since v8, if the database still has it.
func (d *RocksDB) ensureV8Schema() error {
	for i, h := range d.cfh {
		if h.Name() != cfAddressAliasesName {
			continue
		}
		if err := d.db.DropColumnFamily(h); err != nil {
			return errors.Annotate(err, "drop addressAliases column family")
		}
		h.Destroy()
		d.cfh = slices.Delete(d.cfh, i, i+1)
		glog.Info("rocksdb: dropped obsolete addressAliases column family")
		break
	}
	return nil
}

func (d *RocksDB) checkColumns(is *common.InternalState) ([]common.InternalStateColumn, error) {
	// make sure that column stats match the columns
	sc := is.DbColumns
	nc := make([]common.InternalStateColumn, len(cfNames))
	if err := d.ensureV8Schema(); err != nil {
		return nil, err
	}
	for i := 0; i < len(nc); i++ {
		nc[i].Name = cfNames[i]
		nc[i].Version = dbVersion
		if is.IsBCH() && (nc[i].Name == "addressBalance" || nc[i].Name == "txAddresses") {
			nc[i].Version = bcashTokenColumnVersion
		}
		for j := 0; j < len(sc); j++ {
			if sc[j].Name == nc[i].Name {
				// check the version of the column, if it does not match, the db is not compatible
				if sc[j].Version != nc[i].Version {
					if sc[j].Version == 5 && dbVersion == 6 {
						err := d.migrateVersion5To6(&sc[j], &nc[i])
						if err != nil {
							return nil, err
						}
					} else if sc[j].Version == 6 && nc[i].Version == dbVersion && dbVersion == 8 {
						if err := d.migrateVersion6To7(&sc[j], &nc[i]); err != nil {
							return nil, err
						}
					} else if sc[j].Version != 7 || nc[i].Version != dbVersion || dbVersion != 8 {
						// v7 to v8 changes no column format; columns versioned apart from dbVersion never upgrade in place
						return nil, errors.Errorf("DB version %v of column '%v' does not match the required version %v. DB is not compatible.", sc[j].Version, sc[j].Name, nc[i].Version)
					}
				}
				nc[i].Rows = sc[j].Rows
				nc[i].KeyBytes = sc[j].KeyBytes
				nc[i].ValueBytes = sc[j].ValueBytes
				nc[i].Updated = sc[j].Updated
				break
			}
		}
	}
	return nc, nil
}

// LoadInternalState loads from db internal state or initializes a new one if not yet stored
func (d *RocksDB) LoadInternalState(config *common.Config) (*common.InternalState, error) {
	val, err := d.db.GetCF(d.ro, d.cfh[cfDefault], []byte(internalStateKey))
	if err != nil {
		return nil, err
	}
	defer val.Free()
	data := val.Data()
	var is *common.InternalState
	if len(data) == 0 {
		is = &common.InternalState{
			Coin:                    config.CoinName,
			UtxoChecked:             true,
			SortedAddressContracts:  true,
			ExtendedIndex:           d.extendedIndex,
			BlockGolombFilterP:      config.BlockGolombFilterP,
			BlockFilterScripts:      config.BlockFilterScripts,
			BlockFilterUseZeroedKey: config.BlockFilterUseZeroedKey,
		}
	} else {
		is, err = common.UnpackInternalState(data)
		if err != nil {
			return nil, err
		}
		// verify that the rpc coin matches DB coin
		// running it mismatched would corrupt the database
		if is.Coin == "" {
			is.Coin = config.CoinName
		} else if is.Coin != config.CoinName {
			return nil, errors.Errorf("Coins do not match. DB coin %v, RPC coin %v", is.Coin, config.CoinName)
		}
		if is.ExtendedIndex != d.extendedIndex {
			return nil, errors.Errorf("ExtendedIndex setting does not match. DB extendedIndex %v, extendedIndex in options %v", is.ExtendedIndex, d.extendedIndex)
		}
		if is.BlockGolombFilterP != config.BlockGolombFilterP {
			return nil, errors.Errorf("BlockGolombFilterP does not match. DB BlockGolombFilterP %v, config BlockGolombFilterP %v", is.BlockGolombFilterP, config.BlockGolombFilterP)
		}
		if is.BlockFilterScripts != config.BlockFilterScripts {
			return nil, errors.Errorf("BlockFilterScripts does not match. DB BlockFilterScripts %v, config BlockFilterScripts  %v", is.BlockFilterScripts, config.BlockFilterScripts)
		}
		if is.BlockFilterUseZeroedKey != config.BlockFilterUseZeroedKey {
			return nil, errors.Errorf("BlockFilterUseZeroedKey does not match. DB BlockFilterUseZeroedKey %v, config BlockFilterUseZeroedKey  %v", is.BlockFilterUseZeroedKey, config.BlockFilterUseZeroedKey)
		}
	}
	is.CoinShortcut = config.CoinShortcut
	nc, err := d.checkColumns(is)
	if err != nil {
		return nil, err
	}
	is.DbColumns = nc

	d.is = is
	// set block times asynchronously (if not in unit test), it slows server startup for chains with large number of blocks
	if is.Coin == "coin-unittest" {
		d.setBlockTimes()
	} else {
		d.setBlockTimesWG.Add(1)
		go func() {
			defer d.setBlockTimesWG.Done()
			d.setBlockTimes()
		}()
	}
	// after load, reset the synchronization data
	is.IsSynchronized = false
	is.IsMempoolSynchronized = false
	var t time.Time
	is.LastMempoolSync = t
	is.SyncMode = false

	if config.CoinLabel == "" {
		is.CoinLabel = config.CoinName
	} else {
		is.CoinLabel = config.CoinLabel
	}
	is.Network = config.Network

	return is, nil
}

// SetInconsistentState sets the internal state to DbStateInconsistent or DbStateOpen based on inconsistent parameter
// db in left in DbStateInconsistent state cannot be used and must be recreated
func (d *RocksDB) SetInconsistentState(inconsistent bool) error {
	if d.is == nil {
		return errors.New("Internal state not created")
	}
	if inconsistent {
		d.is.DbState = common.DbStateInconsistent
	} else {
		d.is.DbState = common.DbStateOpen
	}
	return d.storeState(d.is)
}

// SetInternalState sets the InternalState to be used by db to collect internal state
func (d *RocksDB) SetInternalState(is *common.InternalState) {
	if d.is != is {
		d.is = is
	}
}

// GetInternalState gets the InternalState
func (d *RocksDB) GetInternalState() *common.InternalState {
	return d.is
}

// StoreInternalState stores the internal state to db
func (d *RocksDB) StoreInternalState(is *common.InternalState) error {
	if d.metrics != nil {
		for c := 0; c < len(cfNames); c++ {
			rows, keyBytes, valueBytes := d.is.GetDBColumnStatValues(c)
			d.metrics.DbColumnRows.With(common.Labels{"column": cfNames[c]}).Set(float64(rows))
			d.metrics.DbColumnSize.With(common.Labels{"column": cfNames[c]}).Set(float64(keyBytes + valueBytes))
		}
	}
	return d.storeState(is)
}

func (d *RocksDB) storeState(is *common.InternalState) error {
	buf, err := is.Pack()
	if err != nil {
		return err
	}
	return d.db.PutCF(d.wo, d.cfh[cfDefault], []byte(internalStateKey), buf)
}

func (d *RocksDB) computeColumnSize(col int, stopCompute chan os.Signal) (int64, int64, int64, error) {
	var rows, keysSum, valuesSum int64
	var seekKey []byte
	// do not use cache
	ro := grocksdb.NewDefaultReadOptions()
	defer ro.Destroy()
	ro.SetFillCache(false)
	for {
		var key []byte
		it := d.db.NewIteratorCF(ro, d.cfh[col])
		if rows == 0 {
			it.SeekToFirst()
		} else {
			glog.Info("db: Column ", cfNames[col], ": rows ", rows, ", key bytes ", keysSum, ", value bytes ", valuesSum, ", in progress...")
			it.Seek(seekKey)
			it.Next()
		}
		for count := 0; it.Valid() && count < refreshIterator; it.Next() {
			select {
			case <-stopCompute:
				return 0, 0, 0, errors.New("Interrupted")
			default:
			}
			key = append([]byte{}, it.Key().Data()...)
			count++
			rows++
			keysSum += int64(len(key))
			valuesSum += int64(len(it.Value().Data()))
		}
		seekKey = key
		valid := it.Valid()
		it.Close()
		if !valid {
			break
		}
	}
	return rows, keysSum, valuesSum, nil
}

// ComputeInternalStateColumnStats computes stats of all db columns and sets them to internal state
// can be very slow operation
func (d *RocksDB) ComputeInternalStateColumnStats(stopCompute chan os.Signal) error {
	start := time.Now()
	glog.Info("db: ComputeInternalStateColumnStats start")
	for c := 0; c < len(cfNames); c++ {
		rows, keysSum, valuesSum, err := d.computeColumnSize(c, stopCompute)
		if err != nil {
			return err
		}
		d.is.SetDBColumnStats(c, rows, keysSum, valuesSum)
		glog.Info("db: Column ", cfNames[c], ": rows ", rows, ", key bytes ", keysSum, ", value bytes ", valuesSum)
	}
	glog.Info("db: ComputeInternalStateColumnStats finished in ", time.Since(start))
	return nil
}

func reorderUtxo(utxos []Utxo, index int) {
	var from, to int
	for from = index; from >= 0; from-- {
		if !bytes.Equal(utxos[from].BtxID, utxos[index].BtxID) {
			break
		}
	}
	from++
	for to = index + 1; to < len(utxos); to++ {
		if !bytes.Equal(utxos[to].BtxID, utxos[index].BtxID) {
			break
		}
	}
	toSort := utxos[from:to]
	sort.SliceStable(toSort, func(i, j int) bool {
		return toSort[i].Vout < toSort[j].Vout
	})

}

func (d *RocksDB) fixUtxo(addrDesc bchain.AddressDescriptor, ba *AddrBalance) (bool, bool, error) {
	reorder := false
	var checksum big.Int
	var prevUtxo *Utxo
	for i := range ba.Utxos {
		utxo := &ba.Utxos[i]
		checksum.Add(&checksum, &utxo.ValueSat)
		if prevUtxo != nil {
			if prevUtxo.Vout > utxo.Vout && *(*int)(unsafe.Pointer(&utxo.BtxID[0])) == *(*int)(unsafe.Pointer(&prevUtxo.BtxID[0])) && bytes.Equal(utxo.BtxID, prevUtxo.BtxID) {
				reorderUtxo(ba.Utxos, i)
				reorder = true
			}
		}
		prevUtxo = utxo
	}
	if reorder {
		// get the checksum again after reorder
		checksum.SetInt64(0)
		for i := range ba.Utxos {
			utxo := &ba.Utxos[i]
			checksum.Add(&checksum, &utxo.ValueSat)
		}
	}
	if checksum.Cmp(&ba.BalanceSat) != 0 {
		var checksumFromTxs big.Int
		var utxos []Utxo
		err := d.GetAddrDescTransactions(addrDesc, 0, ^uint32(0), func(txid string, height uint32, indexes []int32) error {
			var ta *TxAddresses
			var err error
			// sort the indexes so that the utxos are appended in the reverse order
			sort.Slice(indexes, func(i, j int) bool {
				return indexes[i] > indexes[j]
			})
			for _, index := range indexes {
				// take only outputs
				if index < 0 {
					break
				}
				if ta == nil {
					ta, err = d.GetTxAddresses(txid)
					if err != nil {
						return err
					}
				}
				if ta == nil {
					return errors.New("DB inconsistency:  tx " + txid + ": not found in txAddresses")
				}
				if len(ta.Outputs) <= int(index) {
					glog.Warning("DB inconsistency:  txAddresses " + txid + " does not have enough outputs")
				} else {
					tao := &ta.Outputs[index]
					if !tao.Spent {
						bTxid, _ := d.chainParser.PackTxid(txid)
						checksumFromTxs.Add(&checksumFromTxs, &tao.ValueSat)
						utxos = append(utxos, Utxo{BtxID: bTxid, Height: height, Vout: index, ValueSat: tao.ValueSat})
						if checksumFromTxs.Cmp(&ba.BalanceSat) == 0 {
							return &StopIteration{}
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			return false, false, err
		}
		fixed := false
		if checksumFromTxs.Cmp(&ba.BalanceSat) == 0 {
			// reverse the utxos as they are added in descending order by height
			for i := len(utxos)/2 - 1; i >= 0; i-- {
				opp := len(utxos) - 1 - i
				utxos[i], utxos[opp] = utxos[opp], utxos[i]
			}
			ba.Utxos = utxos
			wb := grocksdb.NewWriteBatch()
			err = d.storeBalances(wb, map[string]*AddrBalance{string(addrDesc): ba})
			if err == nil {
				err = d.WriteBatch(wb)
			}
			wb.Destroy()
			if err != nil {
				return false, false, errors.Errorf("balance %s, checksum %s, from txa %s, txs %d, error storing fixed utxos %v", ba.BalanceSat.String(), checksum.String(), checksumFromTxs.String(), ba.Txs, err)
			}
			fixed = true
		}
		return fixed, false, errors.Errorf("balance %s, checksum %s, from txa %s, txs %d", ba.BalanceSat.String(), checksum.String(), checksumFromTxs.String(), ba.Txs)
	} else if reorder {
		wb := grocksdb.NewWriteBatch()
		err := d.storeBalances(wb, map[string]*AddrBalance{string(addrDesc): ba})
		if err == nil {
			err = d.WriteBatch(wb)
		}
		wb.Destroy()
		if err != nil {
			return false, false, errors.Errorf("error storing reordered utxos %v", err)
		}
	}
	return false, reorder, nil
}

// FixUtxos checks and fixes possible
func (d *RocksDB) FixUtxos(stop chan os.Signal) error {
	if d.chainParser.GetChainType() != bchain.ChainBitcoinType {
		glog.Info("FixUtxos: applicable only for bitcoin type coins")
		return nil
	}
	glog.Info("FixUtxos: starting")
	var row, errorsCount, fixedCount int64
	var seekKey []byte
	// do not use cache
	ro := grocksdb.NewDefaultReadOptions()
	defer ro.Destroy()
	ro.SetFillCache(false)
	for {
		var addrDesc bchain.AddressDescriptor
		it := d.db.NewIteratorCF(ro, d.cfh[cfAddressBalance])
		if row == 0 {
			it.SeekToFirst()
		} else {
			glog.Info("FixUtxos: row ", row, ", errors ", errorsCount)
			it.Seek(seekKey)
			it.Next()
		}
		for count := 0; it.Valid() && count < refreshIterator; it.Next() {
			select {
			case <-stop:
				return errors.New("Interrupted")
			default:
			}
			addrDesc = append([]byte{}, it.Key().Data()...)
			buf := it.Value().Data()
			count++
			row++
			if len(buf) < 3 {
				glog.Error("FixUtxos: row ", row, ", addrDesc ", addrDesc, ", empty data")
				errorsCount++
				continue
			}
			ba, err := d.unpackAddrBalance(buf, d.chainParser.PackedTxidLen(), AddressBalanceDetailUTXO)
			if err != nil {
				glog.Error("FixUtxos: row ", row, ", addrDesc ", addrDesc, ", unpackAddrBalance error ", err)
				errorsCount++
				continue
			}
			fixed, reordered, err := d.fixUtxo(addrDesc, ba)
			if err != nil {
				errorsCount++
				glog.Error("FixUtxos: row ", row, ", addrDesc ", addrDesc, ", error ", err, ", fixed ", fixed)
				if fixed {
					fixedCount++
				}
			} else if reordered {
				glog.Error("FixUtxos: row ", row, ", addrDesc ", addrDesc, " reordered")
				fixedCount++
			}
		}
		seekKey = addrDesc
		valid := it.Valid()
		it.Close()
		if !valid {
			break
		}
	}
	glog.Info("FixUtxos: finished, scanned ", row, " rows, found ", errorsCount, " errors, fixed ", fixedCount)
	return nil
}

func (d *RocksDB) storeBlockFilter(wb *grocksdb.WriteBatch, blockHash string, blockFilter []byte) error {
	blockHashBytes, err := hex.DecodeString(blockHash)
	if err != nil {
		return err
	}
	wb.PutCF(d.cfh[cfBlockFilter], blockHashBytes, blockFilter)
	return nil
}

func (d *RocksDB) GetBlockFilter(blockHash string) (string, error) {
	blockHashBytes, err := hex.DecodeString(blockHash)
	if err != nil {
		return "", err
	}
	val, err := d.db.GetCF(d.ro, d.cfh[cfBlockFilter], blockHashBytes)
	if err != nil {
		return "", err
	}
	defer val.Free()
	buf := val.Data()
	if buf == nil {
		return "", nil
	}
	return hex.EncodeToString(buf), nil
}

// Helpers

func packAddressKey(addrDesc bchain.AddressDescriptor, height uint32) []byte {
	buf := make([]byte, len(addrDesc)+packedHeightBytes)
	copy(buf, addrDesc)
	// pack height as binary complement to achieve ordering from newest to oldest block
	binary.BigEndian.PutUint32(buf[len(addrDesc):], ^height)
	return buf
}

func unpackAddressKey(key []byte) ([]byte, uint32, error) {
	i := len(key) - packedHeightBytes
	if i <= 0 {
		return nil, 0, errors.New("Invalid address key")
	}
	// height is packed in binary complement, convert it
	return key[:i], ^unpackUint(key[i : i+packedHeightBytes]), nil
}

func packUint(i uint32) []byte {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, i)
	return buf
}

func unpackUint(buf []byte) uint32 {
	return binary.BigEndian.Uint32(buf)
}

func packUint16(i uint16) []byte {
	buf := make([]byte, 2)
	binary.BigEndian.PutUint16(buf, i)
	return buf
}

func unpackUint16(buf []byte) uint16 {
	return binary.BigEndian.Uint16(buf)
}

func packVarint32(i int32, buf []byte) int {
	return vlq.PutInt(buf, int64(i))
}

func packVarint(i int, buf []byte) int {
	return vlq.PutInt(buf, int64(i))
}

func packVaruint(i uint, buf []byte) int {
	return vlq.PutUint(buf, uint64(i))
}

func unpackVarint32(buf []byte) (int32, int) {
	i, ofs := vlq.Int(buf)
	return int32(i), ofs
}

func unpackVarint(buf []byte) (int, int) {
	i, ofs := vlq.Int(buf)
	return int(i), ofs
}

func unpackVaruint(buf []byte) (uint, int) {
	i, ofs := vlq.Uint(buf)
	return uint(i), ofs
}

func packString(s string) []byte {
	varBuf := make([]byte, vlq.MaxLen64)
	l := len(s)
	i := packVaruint(uint(l), varBuf)
	buf := make([]byte, 0, i+l)
	buf = append(buf, varBuf[:i]...)
	buf = append(buf, s...)
	return buf
}

func unpackString(buf []byte) (string, int) {
	b, l := unpackStringBytes(buf)
	return string(b), l
}

// unpackStringBytes returns the packed string as a slice of buf, for comparisons that must not allocate
func unpackStringBytes(buf []byte) ([]byte, int) {
	sl, l := unpackVaruint(buf)
	so := l + int(sl)
	return buf[l:so], so
}

const (
	// number of bits in a big.Word
	wordBits = 32 << (uint64(^big.Word(0)) >> 63)
	// number of bytes in a big.Word
	wordBytes = wordBits / 8
	// max packed bigint words
	maxPackedBigintWords = (256 - wordBytes) / wordBytes
	maxPackedBigintBytes = 249
)

// big int is packed in BigEndian order without memory allocation as 1 byte length followed by bytes of big int
// number of written bytes is returned
// limitation: big ints longer than 248 bytes are truncated to 248 bytes
// caution: buffer must be big enough to hold the packed big int, buffer 249 bytes big is always safe
func packBigint(bi *big.Int, buf []byte) int {
	w := bi.Bits()
	lw := len(w)
	// zero returns only one byte - zero length
	if lw == 0 {
		buf[0] = 0
		return 1
	}
	// pack the most significant word in a special way - skip leading zeros
	w0 := w[lw-1]
	fb := 8
	mask := big.Word(0xff) << (wordBits - 8)
	for w0&mask == 0 {
		fb--
		mask >>= 8
	}
	for i := fb; i > 0; i-- {
		buf[i] = byte(w0)
		w0 >>= 8
	}
	// if the big int is too big (> 2^1984), the number of bytes would not fit to 1 byte
	// in this case, truncate the number, it is not expected to work with this big numbers as amounts
	s := 0
	if lw > maxPackedBigintWords {
		s = lw - maxPackedBigintWords
	}
	// pack the rest of the words in reverse order
	for j := lw - 2; j >= s; j-- {
		d := w[j]
		for i := fb + wordBytes; i > fb; i-- {
			buf[i] = byte(d)
			d >>= 8
		}
		fb += wordBytes
	}
	buf[0] = byte(fb)
	return fb + 1
}

func packedBigintLen(buf []byte) int {
	return int(buf[0]) + 1
}

func unpackBigint(buf []byte) (big.Int, int) {
	var r big.Int
	l := int(buf[0]) + 1
	r.SetBytes(buf[1:l])
	return r, l
}
