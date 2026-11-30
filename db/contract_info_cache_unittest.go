//go:build unittest

package db

import "github.com/trezor/blockbook/bchain"

// ResetContractInfoCache drops the package-level ContractInfo cache. A blockbook process holds one
// RocksDB, but tests build several and every instance reads through this one cache.
// TODO: move the cache onto the RocksDB struct so multi-DB tests need no reset.
func ResetContractInfoCache() {
	cachedContracts.reset()
}

// reset empties the cache; the package-level cache outlives a database instance,
// so tests must call it when opening a fresh database.
func (c *contractInfoLRU) reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	clear(c.items)
}

// GetContractInfoForAddress looks a contract up by its address string; tests assert stored state with it.
func (d *RocksDB) GetContractInfoForAddress(address string) (*bchain.ContractInfo, error) {
	contract, err := d.chainParser.GetAddrDescFromAddress(address)
	if err != nil || contract == nil {
		return nil, err
	}
	return d.GetContractInfo(contract, "")
}
