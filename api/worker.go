package api

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/juju/errors"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/bch"
	"github.com/trezor/blockbook/bchain/coins/eth"
	"github.com/trezor/blockbook/common"
	"github.com/trezor/blockbook/db"
	"github.com/trezor/blockbook/fiat"
	"golang.org/x/sync/singleflight"
)

// Worker is handle to api worker
type Worker struct {
	db                *db.RocksDB
	txCache           *db.TxCache
	chain             bchain.BlockChain
	chainParser       bchain.BlockChainParser
	chainType         bchain.ChainType
	useAddressAliases bool
	// useEnsReverseAliases gates serving ENS reverse labels (EthereumType only).
	useEnsReverseAliases bool
	mempool              bchain.Mempool
	is                   *common.InternalState
	fiatRates            *fiat.FiatRates
	metrics              *common.Metrics
	xpubConfig           XpubConfig
	// contractProbeCache remembers contracts the chain reported as holding no token. The
	// index never records that verdict, so without the cache every request re-probes them.
	contractProbeCache *negativeProbeCache
	// contractProbeGroup collapses concurrent probes of the same contract into one read.
	contractProbeGroup singleflight.Group
}

var getTickersForTimestamps = func(fr *fiat.FiatRates, timestamps []int64, vsCurrency string, token string) (*[]*common.CurrencyRatesTicker, error) {
	return fr.GetTickersForTimestamps(timestamps, vsCurrency, token)
}

var getCurrentTicker = func(fr *fiat.FiatRates, vsCurrency string, token string) *common.CurrencyRatesTicker {
	return fr.GetCurrentTicker(vsCurrency, token)
}

// contractInfoCache is a temporary cache of contract information for ethereum token transfers
type contractInfoCache = map[string]*bchain.ContractInfo

// NewWorker creates new api worker
func NewWorker(db *db.RocksDB, chain bchain.BlockChain, mempool bchain.Mempool, txCache *db.TxCache, metrics *common.Metrics, is *common.InternalState, fiatRates *fiat.FiatRates) (*Worker, error) {
	// Resolve per-chain xpub config override, if any.
	xpubCfg := DefaultXpubConfig()
	if provider, ok := chain.(interface {
		XpubConfigOverride() *bchain.XpubConfig
	}); ok {
		if override := provider.XpubConfigOverride(); override != nil {
			xpubCfg = ApplyXpubConfig(override)
			glog.Infof("xpub: xpubConfig override applied: maxCacheEntries=%d maxCacheBytes=%d maxCacheExpirationSeconds=%d defaultAddressesGap=%d maxAddressesGap=%d",
				xpubCfg.MaxCacheEntries, xpubCfg.MaxCacheBytes, xpubCfg.MaxCacheExpirationSeconds, xpubCfg.DefaultAddressesGap, xpubCfg.MaxAddressesGap)
		}
	}
	w := &Worker{
		db:                   db,
		txCache:              txCache,
		chain:                chain,
		chainParser:          chain.GetChainParser(),
		chainType:            chain.GetChainParser().GetChainType(),
		useAddressAliases:    chain.GetChainParser().UseAddressAliases(),
		useEnsReverseAliases: chain.GetChainParser().UseEnsReverseAliases(),
		mempool:              mempool,
		is:                   is,
		fiatRates:            fiatRates,
		metrics:              metrics,
		xpubConfig:           xpubCfg,
		contractProbeCache:   newNegativeProbeCache(contractProbeCacheCapacity),
	}
	if w.chainType == bchain.ChainBitcoinType {
		w.initXpubCache()
	}
	return w, nil
}

func (w *Worker) getAddressesFromVout(vout *bchain.Vout) (bchain.AddressDescriptor, []string, bool, error) {
	addrDesc, err := w.chainParser.GetAddrDescFromVout(vout)
	if err != nil {
		return nil, nil, false, err
	}
	a, s, err := w.chainParser.GetAddressesFromAddrDesc(addrDesc)
	return addrDesc, a, s, err
}

// setSpendingTxToVout is helper function, that finds transaction that spent given output and sets it to the output
// there is no direct index for the operation, it must be found using addresses -> txaddresses -> tx
func (w *Worker) setSpendingTxToVout(vout *Vout, txid string, height uint32) error {
	err := w.db.GetAddrDescTransactions(vout.AddrDesc, height, maxUint32, func(t string, height uint32, indexes []int32) error {
		for _, index := range indexes {
			// take only inputs
			if index < 0 {
				index = ^index
				tsp, err := w.db.GetTxAddresses(t)
				if err != nil {
					return err
				} else if tsp == nil {
					glog.Warning("DB inconsistency:  tx ", t, ": not found in txAddresses")
				} else if len(tsp.Inputs) > int(index) {
					if tsp.Inputs[index].ValueSat.Cmp((*big.Int)(vout.ValueSat)) == 0 {
						spentTx, spentHeight, err := w.txCache.GetTransaction(t)
						if err != nil {
							glog.Warning("Tx ", t, ": not found")
						} else {
							if len(spentTx.Vin) > int(index) {
								// the outpoint must match, not just the tx: sibling outputs
								// sharing this address and value would match on txid alone
								if spentTx.Vin[index].Txid == txid && spentTx.Vin[index].Vout == uint32(vout.N) {
									vout.SpentTxID = t
									vout.SpentHeight = int(spentHeight)
									vout.SpentIndex = int(index)
									return &db.StopIteration{}
								}
							}
						}
					}
				}
			}
		}
		return nil
	})
	return err
}

// GetSpendingTxid returns transaction id of transaction that spent given output
func (w *Worker) GetSpendingTxid(txid string, n int) (string, error) {
	if w.db.HasExtendedIndex() {
		tsp, err := w.db.GetTxAddresses(txid)
		if err != nil {
			return "", err
		} else if tsp == nil {
			glog.Warning("DB inconsistency:  tx ", txid, ": not found in txAddresses")
			return "", NewAPIError(fmt.Sprintf("Txid %v not found", txid), false)
		}
		if n >= len(tsp.Outputs) || n < 0 {
			return "", NewAPIError(fmt.Sprintf("Passed incorrect vout index %v for tx %v, len vout %v", n, txid, len(tsp.Outputs)), false)
		}
		return tsp.Outputs[n].SpentTxid, nil
	}
	start := time.Now()
	tx, err := w.getTransaction(txid, false, false, nil)
	if err != nil {
		return "", err
	}
	if n >= len(tx.Vout) || n < 0 {
		return "", NewAPIError(fmt.Sprintf("Passed incorrect vout index %v for tx %v, len vout %v", n, tx.Txid, len(tx.Vout)), false)
	}
	// an unspent output has no spender, and the scan below has no early exit for
	// that case - it would walk the address index all the way to the chain tip
	if !tx.Vout[n].Spent {
		return "", nil
	}
	err = w.setSpendingTxToVout(&tx.Vout[n], tx.Txid, uint32(tx.Blockheight))
	if err != nil {
		return "", err
	}
	glog.V(1).Info("GetSpendingTxid ", txid, " ", n, ", ", time.Since(start))
	return tx.Vout[n].SpentTxID, nil
}

func aggregateAddress(m map[string]struct{}, a string) {
	if m != nil && len(a) > 0 {
		m[a] = struct{}{}
	}
}

func aggregateAddresses(m map[string]struct{}, addresses []string, isAddress bool) {
	if m != nil && isAddress {
		for _, a := range addresses {
			if len(a) > 0 {
				m[a] = struct{}{}
			}
		}
	}
}

func (w *Worker) newAddressesMapForAliases() map[string]struct{} {
	// return non nil map only if the chain supports address aliases
	if w.useAddressAliases {
		return make(map[string]struct{})
	}
	// returning nil disables the processing of the address aliases
	return nil
}

func (w *Worker) getTxChainExtraData(tx *bchain.Tx) (*TxChainExtraData, error) {
	payload, err := w.chainParser.GetChainExtraData(tx)
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		return nil, nil
	}

	return &TxChainExtraData{
		PayloadType: w.chainParser.GetChainExtraPayloadType(),
		Payload:     payload,
	}, nil
}

func (w *Worker) getAccountChainExtraData(addrDesc bchain.AddressDescriptor) (*AccountChainExtraData, error) {
	payload, err := w.chain.GetAddressChainExtraData(addrDesc)
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		return nil, nil
	}

	return &AccountChainExtraData{
		PayloadType: w.chainParser.GetChainExtraPayloadType(),
		Payload:     payload,
	}, nil
}

func (w *Worker) getAddressAliases(addresses map[string]struct{}) AddressAliasesMap {
	if len(addresses) > 0 {
		aliases := make(AddressAliasesMap)
		var t string
		if w.chainType == bchain.ChainEthereumType {
			t = "ENS"
		} else {
			t = "Alias"
		}
		for a := range addresses {
			if w.chainType == bchain.ChainEthereumType {
				addrDesc, err := w.chainParser.GetAddrDescFromAddress(a)
				if err != nil || addrDesc == nil {
					continue
				}
				ci, err := w.db.GetContractInfo(addrDesc, bchain.UnknownTokenStandard)
				if err == nil && ci != nil {
					if ci.Standard == bchain.UnhandledTokenStandard {
						ci, _, err = w.getContractDescriptorInfo(addrDesc, bchain.UnknownTokenStandard)
					}
					if err == nil && ci != nil && ci.Name != "" {
						aliases[a] = AddressAlias{Type: "Contract", Alias: ci.Name}
					}
				}
				// keep the contract/token name, skip the ENS label when disabled
				if !w.useEnsReverseAliases {
					continue
				}
			}
			n := w.db.GetAddressAlias(a)
			if len(n) > 0 {
				aliases[a] = AddressAlias{Type: t, Alias: n}
			}
		}
		return aliases
	}
	return nil
}

// GetTransaction reads transaction data from txid
func (w *Worker) GetTransaction(txid string, spendingTxs bool, specificJSON bool) (*Tx, error) {
	addresses := w.newAddressesMapForAliases()
	tx, err := w.getTransaction(txid, spendingTxs, specificJSON, addresses)
	if err != nil {
		return nil, err
	}
	tx.AddressAliases = w.getAddressAliases(addresses)
	return tx, nil
}

// GetTransactionFromBchainTx reads transaction data from a backend transaction.
func (w *Worker) GetTransactionFromBchainTx(bchainTx *bchain.Tx, height int, spendingTxs bool, specificJSON bool, addresses map[string]struct{}) (*Tx, error) {
	return w.getTransactionFromBchainTx(bchainTx, height, spendingTxs, specificJSON, addresses)
}

// GetRawTransaction gets raw transaction data in hex format from txid
func (w *Worker) GetRawTransaction(txid string) (string, error) {
	return w.chain.EthereumTypeGetRawTransaction(txid)
}

// getTransaction reads transaction data from txid
func (w *Worker) getTransaction(txid string, spendingTxs bool, specificJSON bool, addresses map[string]struct{}) (*Tx, error) {
	bchainTx, height, err := w.txCache.GetTransaction(txid)
	if err != nil {
		if err == bchain.ErrTxNotFound {
			return nil, NewAPIError(fmt.Sprintf("Transaction '%v' not found", txid), true)
		}
		return nil, NewAPIError(fmt.Sprintf("Transaction '%v' not found (%v)", txid, err), true)
	}
	return w.getTransactionFromBchainTx(bchainTx, height, spendingTxs, specificJSON, addresses)
}

func (w *Worker) getParsedEthereumInputData(data string) *bchain.EthereumParsedInputData {
	var err error
	var signatures *[]bchain.FourByteSignature
	fourBytes := eth.GetSignatureFromData(data)
	if fourBytes != 0 {
		signatures, err = w.db.GetFourByteSignatures(fourBytes)
		if err != nil {
			glog.Errorf("GetFourByteSignatures(%v) error %v", fourBytes, err)
			return nil
		}
		if signatures == nil {
			return nil
		}
	}
	return w.chainParser.ParseInputData(signatures, data)
}

// getConfirmationETA returns confirmation ETA in seconds and blocks
func (w *Worker) getConfirmationETA(tx *Tx) (int64, uint32) {
	var etaBlocks uint32
	var etaSeconds int64
	if w.chainType == bchain.ChainBitcoinType && tx.FeesSat != nil {
		_, _, mempoolSize := w.is.GetMempoolSyncState()
		// if there are a few transactions in the mempool, the estimate fee does not work well
		// and the tx is most probably going to be confirmed in the first block
		if mempoolSize < 32 {
			etaBlocks = 1
		} else {
			var txFeePerKB int64
			if tx.VSize > 0 {
				txFeePerKB = 1000 * tx.FeesSat.AsInt64() / int64(tx.VSize)
			} else if tx.Size > 0 {
				txFeePerKB = 1000 * tx.FeesSat.AsInt64() / int64(tx.Size)
			}
			if txFeePerKB > 0 {
				// binary search the estimate, split it to more common first 7 blocks and the rest up to 70 blocks
				var b int
				fee, _ := w.cachedEstimateFee(7, true)
				if fee.Int64() <= txFeePerKB {
					b = sort.Search(7, func(i int) bool {
						// fee is in sats/kB
						fee, _ := w.cachedEstimateFee(i+1, true)
						return fee.Int64() <= txFeePerKB
					})
					b += 1
				} else {
					b = sort.Search(63, func(i int) bool {
						fee, _ := w.cachedEstimateFee(i+7, true)
						return fee.Int64() <= txFeePerKB
					})
					b += 7
				}
				etaBlocks = uint32(b)
			}
		}
		etaSeconds = int64(etaBlocks * w.is.AvgBlockPeriod)
	}
	return etaSeconds, etaBlocks
}

func (w *Worker) GetAddrDescAndTokenFromVout(vout *bchain.Vout) (bchain.AddressDescriptor, *bchain.BcashToken, error) {
	if w.is.IsBCH() {
		return bch.GetAddrDescAndTokenFromVout(w.chainParser, vout)
	}

	addrDesc, err := w.chainParser.GetAddrDescFromVout(vout)
	return addrDesc, nil, err
}

func (w *Worker) GetAddressesAndTokenFromAddrDesc(addrDesc bchain.AddressDescriptor) (bchain.AddressDescriptor, []string, bool, *BcashToken, error) {
	if w.is.IsBCH() {
		addrDescRet, addresses, isAddress, bcashToken, err := bch.GetAddressesAndTokenFromAddrDesc(w.chainParser, addrDesc)
		if err != nil {
			return addrDescRet, addresses, isAddress, nil, err
		}
		apiBcashToken, err := w.convertToApiBcashToken(bcashToken)
		if err != nil {
			return addrDescRet, addresses, isAddress, nil, err
		}

		return addrDescRet, addresses, isAddress, apiBcashToken, nil
	}

	addresses, isAddress, err := w.chainParser.GetAddressesFromAddrDesc(addrDesc)
	return addrDesc, addresses, isAddress, nil, err
}

func (w *Worker) GetAddressesAndTokenFromVout(vout *bchain.Vout) (bchain.AddressDescriptor, []string, bool, *BcashToken, error) {
	if w.is.IsBCH() {
		addrDescRet, addresses, isAddress, bcashToken, err := bch.GetAddressesAndTokenFromVout(w.chainParser, vout)
		if err != nil {
			return addrDescRet, addresses, isAddress, nil, err
		}
		apiBcashToken, err := w.convertToApiBcashToken(bcashToken)
		if err != nil {
			return addrDescRet, addresses, isAddress, nil, err
		}
		return addrDescRet, addresses, isAddress, apiBcashToken, nil
	}

	addrDesc, addresses, isAddress, err := w.getAddressesFromVout(vout)
	return addrDesc, addresses, isAddress, nil, err
}

// isReplaceableInput reports whether an unconfirmed input lets the tx be replaced: UTXO inputs opt in via
// the BIP125 sequence, while any EVM tx is replaceable at its nonce and Suite gates cancel/speed-up on it.
func (w *Worker) isReplaceableInput(sequence uint32) bool {
	return w.chainType == bchain.ChainEthereumType || sequence < 0xffffffff-1
}

// getTransactionFromBchainTx reads transaction data from txid
func (w *Worker) getTransactionFromBchainTx(bchainTx *bchain.Tx, height int, spendingTxs bool, specificJSON bool, addresses map[string]struct{}) (*Tx, error) {
	var err error
	var ta *db.TxAddresses
	var tokens []TokenTransfer
	var ethSpecific *EthereumSpecific
	var blockhash string
	if bchainTx.Confirmations > 0 {
		if w.chainType == bchain.ChainBitcoinType {
			ta, err = w.db.GetTxAddresses(bchainTx.Txid)
			if err != nil {
				return nil, errors.Annotatef(err, "GetTxAddresses %v", bchainTx.Txid)
			}
		}
		blockhash, err = w.db.GetBlockHash(uint32(height))
		if err != nil {
			return nil, errors.Annotatef(err, "GetBlockHash %v", height)
		}
	}
	var valInSat, valOutSat, feesSat big.Int
	var pValInSat *big.Int
	vins := make([]Vin, len(bchainTx.Vin))
	rbf := false
	for i := range bchainTx.Vin {
		bchainVin := &bchainTx.Vin[i]
		vin := &vins[i]
		vin.Txid = bchainVin.Txid
		vin.N = i
		vin.Vout = bchainVin.Vout
		vin.Sequence = int64(bchainVin.Sequence)
		if bchainTx.Confirmations == 0 && w.isReplaceableInput(bchainVin.Sequence) {
			rbf = true
		}
		vin.Hex = bchainVin.ScriptSig.Hex
		vin.Coinbase = bchainVin.Coinbase
		if w.chainType == bchain.ChainBitcoinType {
			//  bchainVin.Txid=="" is coinbase transaction
			if bchainVin.Txid != "" {
				// load the spending address from TxAddresses; only the spent output
				// is needed, so avoid unpacking the whole previous-tx record
				output, err := w.db.GetTxAddressesOutput(bchainVin.Txid, vin.Vout)
				if err != nil {
					return nil, errors.Annotatef(err, "GetTxAddressesOutput %v", bchainVin.Txid)
				}
				if output == nil {
					// try to load from backend
					otx, _, err := w.txCache.GetTransaction(bchainVin.Txid)
					if err != nil {
						if err == bchain.ErrTxNotFound {
							// try to get AddrDesc using coin specific handling and continue processing the tx
							vin.AddrDesc = w.chainParser.GetAddrDescForUnknownInput(bchainTx, i)
							vin.AddrDesc, vin.Addresses, vin.IsAddress, vin.BcashToken, err = w.GetAddressesAndTokenFromAddrDesc(vin.AddrDesc)
							if err != nil {
								glog.Warning("GetAddressesFromAddrDesc tx ", bchainVin.Txid, ", addrDesc ", vin.AddrDesc, ": ", err)
							}
							aggregateAddresses(addresses, vin.Addresses, vin.IsAddress)
							continue
						}
						return nil, errors.Annotatef(err, "txCache.GetTransaction %v", bchainVin.Txid)
					}
					// mempool transactions are not in TxAddresses but confirmed should be there, log a problem
					// ignore when Confirmations==1, it may be just a timing problem
					if bchainTx.Confirmations > 1 {
						glog.Warning("DB inconsistency:  tx ", bchainVin.Txid, ": not found in txAddresses, confirmations ", bchainTx.Confirmations)
					}
					if len(otx.Vout) > int(vin.Vout) {
						vout := &otx.Vout[vin.Vout]
						vin.ValueSat = (*Amount)(&vout.ValueSat)
						vin.AddrDesc, vin.Addresses, vin.IsAddress, vin.BcashToken, err = w.GetAddressesAndTokenFromVout(vout)
						if err != nil {
							glog.Errorf("getAddressesFromVout error %v, vout %+v", err, vout)
						}
						aggregateAddresses(addresses, vin.Addresses, vin.IsAddress)
					}
				} else {
					vin.ValueSat = (*Amount)(&output.ValueSat)
					vin.AddrDesc = output.AddrDesc
					vin.Addresses, vin.IsAddress, err = output.Addresses(w.chainParser)
					if err != nil {
						glog.Errorf("output.Addresses error %v, tx %v, output %v", err, bchainVin.Txid, i)
					}
					if output.BcashToken != nil {
						vin.BcashToken, err = w.convertToApiBcashToken(output.BcashToken)
						if err != nil {
							return nil, errors.Annotatef(err, "convertToApiBcashToken %v", output.BcashToken)
						}
					}
					aggregateAddresses(addresses, vin.Addresses, vin.IsAddress)
				}
				if vin.ValueSat != nil {
					valInSat.Add(&valInSat, (*big.Int)(vin.ValueSat))
				}
			}
		} else if w.chainType == bchain.ChainEthereumType {
			if len(bchainVin.Addresses) > 0 {
				vin.AddrDesc, err = w.chainParser.GetAddrDescFromAddress(bchainVin.Addresses[0])
				if err != nil {
					glog.Errorf("GetAddrDescFromAddress error %v, tx %v, bchainVin %v", err, bchainTx.Txid, bchainVin)
				}
				vin.Addresses = bchainVin.Addresses
				vin.IsAddress = true
				aggregateAddresses(addresses, vin.Addresses, vin.IsAddress)
			}
		}
	}
	vouts := make([]Vout, len(bchainTx.Vout))
	for i := range bchainTx.Vout {
		bchainVout := &bchainTx.Vout[i]
		vout := &vouts[i]
		vout.N = i
		vout.Hex = bchainVout.ScriptPubKey.Hex
		var voutErr error

		if ta != nil && len(ta.Outputs) > i {
			output := &ta.Outputs[i]
			vout.ValueSat = (*Amount)(&output.ValueSat)
			vout.AddrDesc = output.AddrDesc
			vout.Addresses, vout.IsAddress, voutErr = output.Addresses(w.chainParser)
			if voutErr != nil {
				glog.V(2).Infof("output.Addresses error %v, %v, output %v, output %+v", voutErr, bchainTx.Txid, i, output)
			}
			if output.BcashToken != nil {
				vout.BcashToken, voutErr = w.convertToApiBcashToken(output.BcashToken)
				if voutErr != nil {
					glog.Errorf("convertToApiBcashToken error %v, tx %v, output %v, output %+v", voutErr, bchainTx.Txid, i, output)
				}
			}
		} else {
			vout.ValueSat = (*Amount)(&bchainVout.ValueSat)
			vout.AddrDesc, vout.Addresses, vout.IsAddress, vout.BcashToken, voutErr = w.GetAddressesAndTokenFromVout(bchainVout)
			if voutErr != nil {
				glog.V(2).Infof("getAddressesFromVout error %v, %v, output %v", voutErr, bchainTx.Txid, bchainVout.N)
			}
		}
		valOutSat.Add(&valOutSat, (*big.Int)(vout.ValueSat))
		aggregateAddresses(addresses, vout.Addresses, vout.IsAddress)
		if ta != nil {
			vout.Spent = ta.Outputs[i].Spent
			if vout.Spent {
				if w.db.HasExtendedIndex() {
					vout.SpentTxID = ta.Outputs[i].SpentTxid
					vout.SpentIndex = int(ta.Outputs[i].SpentIndex)
					vout.SpentHeight = int(ta.Outputs[i].SpentHeight)
				} else if spendingTxs {
					err = w.setSpendingTxToVout(vout, bchainTx.Txid, uint32(height))
					if err != nil {
						glog.Errorf("setSpendingTxToVout error %v, %v, output %v", err, vout.AddrDesc, vout.N)
					}
				}
			}
		}
	}
	if w.chainType == bchain.ChainBitcoinType {
		// for coinbase transactions valIn is 0
		feesSat.Sub(&valInSat, &valOutSat)
		if feesSat.Sign() == -1 {
			feesSat.SetUint64(0)
		}
		pValInSat = &valInSat
	} else if w.chainType == bchain.ChainEthereumType {
		tokenTransfers, err := w.chainParser.EthereumTypeGetTokenTransfersFromTx(bchainTx)
		if err != nil {
			glog.Errorf("GetTokenTransfersFromTx error %v, %v", err, bchainTx)
		}
		tokens = w.getEthereumTokensTransfers(tokenTransfers, addresses)
		ethTxData := w.chainParser.GetEthereumTxData(bchainTx)

		var internalData *bchain.EthereumInternalData
		if bchain.ProcessInternalTransactions {
			internalData, err = w.db.GetEthereumInternalData(bchainTx.Txid)
			if err != nil {
				return nil, err
			}
		}

		parsedInputData := w.getParsedEthereumInputData(ethTxData.Data)

		feesSat = *getEthereumFeesSat(ethTxData)
		if len(bchainTx.Vout) > 0 {
			valOutSat = bchainTx.Vout[0].ValueSat
		}
		ethSpecific = &EthereumSpecific{
			GasLimit:             ethTxData.GasLimit,
			GasPrice:             (*Amount)(ethTxData.GasPrice),
			EffectiveGasPrice:    (*Amount)(ethTxData.EffectiveGasPrice),
			MaxPriorityFeePerGas: (*Amount)(ethTxData.MaxPriorityFeePerGas),
			MaxFeePerGas:         (*Amount)(ethTxData.MaxFeePerGas),
			BaseFeePerGas:        (*Amount)(ethTxData.BaseFeePerGas),
			GasUsed:              ethTxData.GasUsed,
			L1Fee:                ethTxData.L1Fee,
			L1FeeScalar:          ethTxData.L1FeeScalar,
			L1GasPrice:           (*Amount)(ethTxData.L1GasPrice),
			L1GasUsed:            ethTxData.L1GasUsed,
			Nonce:                ethTxData.Nonce,
			Status:               ethTxData.Status,
			Data:                 ethTxData.Data,
			ParsedData:           parsedInputData,
		}
		if internalData != nil {
			ethSpecific.Type = internalData.Type
			ethSpecific.CreatedContract = internalData.Contract
			ethSpecific.Error = internalData.Error
			ethSpecific.InternalTransfers = make([]EthereumInternalTransfer, len(internalData.Transfers))
			for i := range internalData.Transfers {
				f := &internalData.Transfers[i]
				t := &ethSpecific.InternalTransfers[i]
				t.From = f.From
				aggregateAddress(addresses, t.From)
				t.To = f.To
				aggregateAddress(addresses, t.To)
				t.Type = f.Type
				t.Value = (*Amount)(&f.Value)
			}
		}

	}
	var sj json.RawMessage
	var chainExtraData *TxChainExtraData
	// return CoinSpecificData for all mempool transactions or if requested
	if specificJSON || bchainTx.Confirmations == 0 {
		sj, err = w.chain.GetTransactionSpecific(bchainTx)
		if err != nil {
			return nil, err
		}
	}
	chainExtraData, err = w.getTxChainExtraData(bchainTx)
	if err != nil {
		glog.Warningf("GetTxChainExtraData error %v, %v", err, bchainTx)
	}
	// Tron clears the gas fields, so the fee is the burned TRX from chainExtraData
	if chainExtraData != nil && chainExtraData.PayloadType == bchain.ChainExtraPayloadTypeTron {
		if fee, err := getTronFeesSat(chainExtraData.Payload); err != nil {
			glog.Warningf("getTronFeesSat error %v, %v", err, bchainTx.Txid)
		} else {
			feesSat = *fee
		}
	}
	bcashSpecific, err := w.bcashPostProcessApiTx(bchainTx.Txid, &vins, &vouts)
	if err != nil {
		return nil, errors.Annotatef(err, "bcashPostProcessApiTx %v", bchainTx.Txid)
	}

	r := &Tx{
		Blockhash:        blockhash,
		Blockheight:      height,
		Blocktime:        bchainTx.Blocktime,
		Confirmations:    bchainTx.Confirmations,
		FeesSat:          (*Amount)(&feesSat),
		Locktime:         bchainTx.LockTime,
		Txid:             bchainTx.Txid,
		ValueInSat:       (*Amount)(pValInSat),
		ValueOutSat:      (*Amount)(&valOutSat),
		Version:          bchainTx.Version,
		Size:             len(bchainTx.Hex) >> 1,
		VSize:            int(bchainTx.VSize),
		Hex:              bchainTx.Hex,
		Rbf:              rbf,
		Vin:              vins,
		Vout:             vouts,
		CoinSpecificData: sj,
		ChainExtraData:   chainExtraData,
		TokenTransfers:   tokens,
		EthereumSpecific: ethSpecific,
		BcashSpecific:    bcashSpecific,
	}
	if bchainTx.Confirmations == 0 {
		r.Blocktime = int64(w.mempool.GetTransactionTime(bchainTx.Txid))
		r.ConfirmationETASeconds, r.ConfirmationETABlocks = w.getConfirmationETA(r)
	}
	return r, nil
}

// GetTransactionFromMempoolTx converts bchain.MempoolTx to Tx, with limited amount of data
// it is not doing any request to backend or to db
func (w *Worker) GetTransactionFromMempoolTx(mempoolTx *bchain.MempoolTx) (*Tx, error) {
	var err error
	var valInSat, valOutSat, feesSat big.Int
	var pValInSat *big.Int
	var tokens []TokenTransfer
	var ethSpecific *EthereumSpecific
	var chainExtraData *TxChainExtraData
	addresses := w.newAddressesMapForAliases()
	vins := make([]Vin, len(mempoolTx.Vin))
	rbf := false
	for i := range mempoolTx.Vin {
		bchainVin := &mempoolTx.Vin[i]
		vin := &vins[i]
		vin.Txid = bchainVin.Txid
		vin.N = i
		vin.Vout = bchainVin.Vout
		vin.Sequence = int64(bchainVin.Sequence)
		if w.isReplaceableInput(bchainVin.Sequence) {
			rbf = true
		}
		vin.Hex = bchainVin.ScriptSig.Hex
		vin.Coinbase = bchainVin.Coinbase
		if w.chainType == bchain.ChainBitcoinType {
			//  bchainVin.Txid=="" is coinbase transaction
			if bchainVin.Txid != "" {
				vin.ValueSat = (*Amount)(&bchainVin.ValueSat)
				vin.AddrDesc = bchainVin.AddrDesc
				vin.AddrDesc, vin.Addresses, vin.IsAddress, vin.BcashToken, _ = w.GetAddressesAndTokenFromAddrDesc(vin.AddrDesc)
				if vin.ValueSat != nil {
					valInSat.Add(&valInSat, (*big.Int)(vin.ValueSat))
				}
				aggregateAddresses(addresses, vin.Addresses, vin.IsAddress)
			}
		} else if w.chainType == bchain.ChainEthereumType {
			if len(bchainVin.Addresses) > 0 {
				vin.AddrDesc, err = w.chainParser.GetAddrDescFromAddress(bchainVin.Addresses[0])
				if err != nil {
					glog.Errorf("GetAddrDescFromAddress error %v, tx %v, bchainVin %v", err, mempoolTx.Txid, bchainVin)
				}
				vin.Addresses = bchainVin.Addresses
				vin.IsAddress = true
				aggregateAddresses(addresses, vin.Addresses, vin.IsAddress)
			}
		}
	}
	vouts := make([]Vout, len(mempoolTx.Vout))
	for i := range mempoolTx.Vout {
		bchainVout := &mempoolTx.Vout[i]
		vout := &vouts[i]
		vout.N = i
		vout.ValueSat = (*Amount)(&bchainVout.ValueSat)
		valOutSat.Add(&valOutSat, &bchainVout.ValueSat)
		vout.Hex = bchainVout.ScriptPubKey.Hex
		vout.AddrDesc, vout.Addresses, vout.IsAddress, vout.BcashToken, err = w.GetAddressesAndTokenFromVout(bchainVout)
		if err != nil {
			glog.V(2).Infof("getAddressesFromVout error %v, %v, output %v", err, mempoolTx.Txid, bchainVout.N)
		}
		aggregateAddresses(addresses, vout.Addresses, vout.IsAddress)
	}
	if w.chainType == bchain.ChainBitcoinType {
		// for coinbase transactions valIn is 0
		feesSat.Sub(&valInSat, &valOutSat)
		if feesSat.Sign() == -1 {
			feesSat.SetUint64(0)
		}
		pValInSat = &valInSat
	} else if w.chainType == bchain.ChainEthereumType {
		if len(mempoolTx.Vout) > 0 {
			valOutSat = mempoolTx.Vout[0].ValueSat
		}
		tokens = w.getEthereumTokensTransfers(mempoolTx.TokenTransfers, addresses)
		ethTxData := w.chainParser.GetEthereumTxData(&bchain.Tx{
			Txid:             mempoolTx.Txid,
			CoinSpecificData: mempoolTx.CoinSpecificData,
		})
		ethSpecific = &EthereumSpecific{
			GasLimit:             ethTxData.GasLimit,
			GasPrice:             (*Amount)(ethTxData.GasPrice),
			MaxPriorityFeePerGas: (*Amount)(ethTxData.MaxPriorityFeePerGas),
			MaxFeePerGas:         (*Amount)(ethTxData.MaxFeePerGas),
			BaseFeePerGas:        (*Amount)(ethTxData.BaseFeePerGas),
			GasUsed:              ethTxData.GasUsed,
			Nonce:                ethTxData.Nonce,
			Status:               ethTxData.Status,
			Data:                 ethTxData.Data,
		}
	}
	chainExtraData, err = w.getTxChainExtraData(&bchain.Tx{
		Txid:             mempoolTx.Txid,
		CoinSpecificData: mempoolTx.CoinSpecificData,
	})
	if err != nil {
		glog.Warningf("GetTxChainExtraData error %v, %v", err, mempoolTx.Txid)
	}
	bcashSpecific, err := w.bcashPostProcessApiTx(mempoolTx.Txid, &vins, &vouts)
	if err != nil {
		return nil, errors.Annotatef(err, "bcashPostProcessApiTx %v", mempoolTx.Txid)
	}

	r := &Tx{
		Blocktime:        mempoolTx.Blocktime,
		FeesSat:          (*Amount)(&feesSat),
		Locktime:         mempoolTx.LockTime,
		Txid:             mempoolTx.Txid,
		ValueInSat:       (*Amount)(pValInSat),
		ValueOutSat:      (*Amount)(&valOutSat),
		Version:          mempoolTx.Version,
		Size:             len(mempoolTx.Hex) >> 1,
		VSize:            int(mempoolTx.VSize),
		Hex:              mempoolTx.Hex,
		Rbf:              rbf,
		Vin:              vins,
		Vout:             vouts,
		ChainExtraData:   chainExtraData,
		TokenTransfers:   tokens,
		EthereumSpecific: ethSpecific,
		AddressAliases:   w.getAddressAliases(addresses),
		BcashSpecific:    bcashSpecific,
	}
	r.ConfirmationETASeconds, r.ConfirmationETABlocks = w.getConfirmationETA(r)
	return r, nil
}

func (w *Worker) GetContractInfo(contract string, standardFromContext bchain.TokenStandardName) (*bchain.ContractInfo, bool, error) {
	cd, err := w.chainParser.GetAddrDescFromAddress(contract)
	if err != nil {
		return nil, false, err
	}
	return w.getContractDescriptorInfo(cd, standardFromContext)
}

func (w *Worker) getContractDescriptorInfo(cd bchain.AddressDescriptor, standardFromContext bchain.TokenStandardName) (*bchain.ContractInfo, bool, error) {
	return w.getProbedContractDescriptorInfo(cd, standardFromContext, nil)
}

// getProbedContractDescriptorInfo serves contract metadata from the index, falling back to a chain
// read. probes carries what a batched pre-pass resolved; nil means read the chain per contract.
func (w *Worker) getProbedContractDescriptorInfo(cd bchain.AddressDescriptor, standardFromContext bchain.TokenStandardName, probes contractInfoProbes) (*bchain.ContractInfo, bool, error) {
	contractInfo, err := w.db.GetContractInfo(cd, standardFromContext)
	if err != nil {
		return nil, false, err
	}
	if contractInfo == nil {
		bestHeight, reorgGen := w.contractProbeCacheState()
		// already reported as holding no token: nothing left to read, and nothing to warn about
		if w.contractProbeCache.contains(string(cd), bestHeight, reorgGen) {
			return w.unknownContractInfo(cd), false, nil
		}
		// log warning only if the contract should have been known from processing of the internal data
		if bchain.ProcessInternalTransactions {
			glog.Warningf("Contract %v %v not found in DB", cd, standardFromContext)
		}
		contractInfo, err = w.resolveContractInfo(cd, probes)
		if contractInfo == nil {
			if err != nil {
				// a failed read says nothing about the contract, so it must not be cached
				glog.Errorf("GetContractInfo from chain error %v, contract %v", err, cd)
			} else {
				w.contractProbeCache.add(string(cd), bestHeight, w.negativeProbeTTLBlocks(defaultNegativeProbeTTL), reorgGen)
			}
			return w.unknownContractInfo(cd), false, nil
		}
		if standardFromContext != bchain.UnknownTokenStandard && contractInfo.Standard == bchain.UnknownTokenStandard {
			contractInfo.Standard = standardFromContext
			contractInfo.Type = standardFromContext
		}
		if err = w.db.StoreContractInfo(contractInfo); err != nil {
			glog.Errorf("StoreContractInfo error %v, contract %v", err, cd)
		}
	} else if contractNeedsChainRefresh(contractInfo) {
		// fix contract name/symbol that was parsed as a string consisting of zeroes
		blockchainContractInfo, err := w.resolveContractInfo(cd, probes)
		if err != nil {
			glog.Errorf("GetContractInfo from chain error %v, contract %v", err, cd)
		} else {
			if blockchainContractInfo != nil && len(blockchainContractInfo.Name) > 0 && blockchainContractInfo.Name[0] != 0 {
				contractInfo.Name = blockchainContractInfo.Name
			} else {
				contractInfo.Name = ""
			}
			if blockchainContractInfo != nil && len(blockchainContractInfo.Symbol) > 0 && blockchainContractInfo.Symbol[0] != 0 {
				contractInfo.Symbol = blockchainContractInfo.Symbol
			} else {
				contractInfo.Symbol = ""
			}
			if blockchainContractInfo != nil {
				contractInfo.Decimals = blockchainContractInfo.Decimals
			} else if contractInfo.Decimals == 0 && contractInfo.Standard == bchain.UnhandledTokenStandard {
				// contract metadata could not be read on-chain; fall back to the coin's
				// default decimals (18 for ERC-20) instead of persisting an ambiguous 0
				// for a token whose true precision is simply unknown (trezor/blockbook#1577)
				contractInfo.Decimals = w.chainParser.AmountDecimals()
			}
			if contractInfo.Standard == bchain.UnhandledTokenStandard {
				glog.Infof("Contract %v %v [%s] handled", cd, standardFromContext, contractInfo.Name)
				contractInfo.Standard = standardFromContext
				contractInfo.Type = standardFromContext
			}
			if err = w.db.StoreContractInfo(contractInfo); err != nil {
				glog.Errorf("StoreContractInfo error %v, contract %v", err, cd)
			}
		}
	}
	// never surface an unresolved contract (still Unhandled because its metadata
	// could not be fetched, e.g. a transient RPC error above) with a bare 0
	// decimals; use the coin default instead. Genuinely 0-decimal tokens always
	// carry a resolved (handled) standard, so they are unaffected (trezor/blockbook#1577)
	if contractInfo.Decimals == 0 && contractInfo.Standard == bchain.UnhandledTokenStandard {
		contractInfo.Decimals = w.chainParser.AmountDecimals()
	}
	// unresolved contracts already returned above, with validContract false
	return contractInfo, true, nil
}

// getEthereumTokensTransfers maps parsed transfers to the API shape. Addresses and value come from
// the log or calldata, so a transfer whose contract metadata cannot be read is kept with the coin's
// decimals rather than dropped or left as a zero value (trezor/blockbook#1715).
func (w *Worker) getEthereumTokensTransfers(transfers bchain.TokenTransfers, addresses map[string]struct{}) []TokenTransfer {
	tokens := make([]TokenTransfer, 0, len(transfers))
	if len(transfers) > 0 {
		sort.Sort(transfers)
		contractCache := make(contractInfoCache)
		for i := range transfers {
			t := transfers[i]
			standard := bchain.EthereumTokenStandardMap[t.Standard]
			contractInfo, ok := contractCache[t.Contract]
			if !ok {
				info, _, err := w.GetContractInfo(t.Contract, standard)
				if err != nil {
					glog.Errorf("getContractInfo error %v, contract %v", err, t.Contract)
					info = &bchain.ContractInfo{Standard: standard, Decimals: w.chainParser.AmountDecimals()}
				}
				contractInfo = info
				contractCache[t.Contract] = info
			}
			var value *Amount
			var values []MultiTokenValue
			if t.Standard == bchain.MultiToken {
				values = make([]MultiTokenValue, len(t.MultiTokenValues))
				for j := range values {
					values[j].Id = (*Amount)(&t.MultiTokenValues[j].Id)
					values[j].Value = (*Amount)(&t.MultiTokenValues[j].Value)
				}
			} else {
				value = (*Amount)(&t.Value)
			}
			aggregateAddress(addresses, t.From)
			aggregateAddress(addresses, t.To)
			tokens = append(tokens, TokenTransfer{
				Type:             standard,
				Standard:         standard,
				Contract:         t.Contract,
				From:             t.From,
				To:               t.To,
				Value:            value,
				MultiTokenValues: values,
				Decimals:         contractInfo.Decimals,
				Name:             contractInfo.Name,
				Symbol:           contractInfo.Symbol,
			})
		}
	}
	return tokens
}

func (w *Worker) GetEthereumTokenURI(contract string, id string) (string, *bchain.ContractInfo, error) {
	cd, err := w.chainParser.GetAddrDescFromAddress(contract)
	if err != nil {
		return "", nil, err
	}
	tokenId, ok := parseTokenID(id)
	if !ok {
		return "", nil, errors.New("Invalid token id")
	}
	uri, err := w.chain.GetTokenURI(cd, tokenId)
	if err != nil {
		return "", nil, err
	}
	ci, _, err := w.getContractDescriptorInfo(cd, bchain.UnknownTokenStandard)
	if err != nil {
		return "", nil, err
	}
	return uri, ci, nil
}

// parseTokenID accepts a decimal uint256; the length bound (78 digits) runs before the superlinear decimal parse.
func parseTokenID(id string) (*big.Int, bool) {
	if len(id) > 78 {
		return nil, false
	}
	tokenID, ok := new(big.Int).SetString(id, 10)
	if !ok || tokenID.Sign() < 0 || tokenID.BitLen() > 256 {
		return nil, false
	}
	return tokenID, true
}

// maxFilteredAddressScanNonMatching caps entries a filtered walk may skip; matches are already bounded by maxResults.
var maxFilteredAddressScanNonMatching = 200000

// errFilteredScanLimit is public so callers narrow from/to instead of reading a short page as the end of history.
var errFilteredScanLimit = NewAPIError("Filtered history is too large to scan, narrow the range with from/to", true)

func (w *Worker) getAddressTxids(addrDesc bchain.AddressDescriptor, mempool bool, filter *AddressFilter, maxResults int) ([]string, error) {
	var err error
	txids := make([]string, 0, 4)
	var callback db.GetTransactionsCallback
	if filter.Vout == AddressFilterVoutOff {
		callback = func(txid string, height uint32, indexes []int32) error {
			txids = append(txids, txid)
			if len(txids) >= maxResults {
				return &db.StopIteration{}
			}
			return nil
		}
	} else {
		nonMatching := 0
		callback = func(txid string, height uint32, indexes []int32) error {
			for _, index := range indexes {
				vout := index
				if vout < 0 {
					vout = ^vout
				}
				if (filter.Vout == AddressFilterVoutInputs && index < 0) ||
					(filter.Vout == AddressFilterVoutOutputs && index >= 0) ||
					(vout == int32(filter.Vout)) {
					txids = append(txids, txid)
					if len(txids) >= maxResults {
						return &db.StopIteration{}
					}
					return nil
				}
			}
			nonMatching++
			if nonMatching > maxFilteredAddressScanNonMatching {
				return errFilteredScanLimit
			}
			return nil
		}
	}
	if mempool {
		uniqueTxs := make(map[string]struct{})
		o, err := w.mempool.GetAddrDescTransactions(addrDesc)
		if err != nil {
			return nil, err
		}
		for _, m := range o {
			if _, found := uniqueTxs[m.Txid]; !found {
				l := len(txids)
				callback(m.Txid, 0, []int32{m.Vout})
				if len(txids) > l {
					uniqueTxs[m.Txid] = struct{}{}
				}
			}
		}
	} else {
		to := filter.ToHeight
		if to == 0 {
			to = maxUint32
		}
		err = w.db.GetAddrDescTransactions(addrDesc, filter.FromHeight, to, callback)
		if err != nil {
			return nil, err
		}
	}
	return txids, nil
}

func (t *Tx) getAddrVoutValue(addrDesc bchain.AddressDescriptor) *big.Int {
	var val big.Int
	for _, vout := range t.Vout {
		if bytes.Equal(vout.AddrDesc, addrDesc) && vout.ValueSat != nil {
			val.Add(&val, (*big.Int)(vout.ValueSat))
		}
	}
	return &val
}
func (t *Tx) getAddrEthereumTypeMempoolInputValue(addrDesc bchain.AddressDescriptor) *big.Int {
	var val big.Int
	if len(t.Vin) > 0 && len(t.Vout) > 0 && bytes.Equal(t.Vin[0].AddrDesc, addrDesc) {
		val.Add(&val, (*big.Int)(t.Vout[0].ValueSat))
		// add maximum possible fee (the used value is not yet known)
		if t.EthereumSpecific != nil && t.EthereumSpecific.GasLimit != nil && t.EthereumSpecific.GasPrice != nil {
			var fees big.Int
			fees.Mul((*big.Int)(t.EthereumSpecific.GasPrice), t.EthereumSpecific.GasLimit)
			val.Add(&val, &fees)
		}
	}
	return &val
}

func (t *Tx) getAddrVinValue(addrDesc bchain.AddressDescriptor) *big.Int {
	var val big.Int
	for _, vin := range t.Vin {
		if bytes.Equal(vin.AddrDesc, addrDesc) && vin.ValueSat != nil {
			val.Add(&val, (*big.Int)(vin.ValueSat))
		}
	}
	return &val
}

// GetUniqueTxids removes duplicate transactions
func GetUniqueTxids(txids []string) []string {
	ut := make([]string, len(txids))
	txidsMap := make(map[string]struct{})
	i := 0
	for _, txid := range txids {
		_, e := txidsMap[txid]
		if !e {
			ut[i] = txid
			i++
			txidsMap[txid] = struct{}{}
		}
	}
	return ut[0:i]
}

func (w *Worker) convertToApiBcashToken(t *bchain.BcashToken) (*BcashToken, error) {
	var r *BcashToken = nil
	if t != nil {
		r = &BcashToken{
			Category: hex.EncodeToString(t.Category),
			Amount:   (Amount)(t.Amount.AsBigInt()),
		}

		tokenMeta, err := w.db.GetBcashTokenMeta(t.Category)
		if err != nil {
			return nil, errors.Annotatef(err, "GetBcashTokenMeta %x", t.Category)
		}
		if tokenMeta != nil {
			r.Name = tokenMeta.Name
			r.Description = tokenMeta.Description
			r.Symbol = tokenMeta.Symbol
			r.Decimals = int(tokenMeta.Decimals)
			r.Website = tokenMeta.Website
			r.Icon = tokenMeta.Icon
		}

		if t.Nft != nil {
			r.Nft = &BcashTokenNft{
				Capability: string(t.Nft.Capability),
				Commitment: hex.EncodeToString(t.Nft.Commitment),
			}

			tokenNftMeta, err := w.db.GetBcashTokenNftMeta(t.Category, t.Nft.Commitment)
			if err != nil {
				return nil, errors.Annotatef(err, "GetBcashTokenNftMeta %x %x", t.Category, t.Nft.Commitment)
			}
			if tokenNftMeta != nil {
				r.Nft.Name = tokenNftMeta.Name
				r.Nft.Description = tokenNftMeta.Description
				r.Nft.Icon = tokenNftMeta.Icon
			}
		}
	}
	return r, nil
}

func (w *Worker) convertToBchainBcashToken(t *BcashToken) (*bchain.BcashToken, error) {
	if t == nil {
		return nil, nil
	}

	category, err := hex.DecodeString(t.Category)
	if err != nil {
		return nil, err
	}

	r := &bchain.BcashToken{
		Category: category,
		Amount:   common.Amount(t.Amount),
	}
	if t.Nft != nil {
		commitment, err := hex.DecodeString(t.Nft.Commitment)
		if err != nil {
			return nil, err
		}
		r.Nft = &bchain.BcashTokenNft{
			Capability: bchain.BcashNFTCapabilityLabel(t.Nft.Capability),
			Commitment: commitment,
		}
	}

	return r, nil
}

func (w *Worker) bcashPostProcessApiTx(txId string, vins *[]Vin, vouts *[]Vout) (*bchain.BcashSpecific, error) {
	if !w.is.IsBCH() {
		return nil, nil
	}

	var tokenVins []*bchain.BcashToken
	var tokenVouts []*bchain.BcashToken
	nVinTokens := 0
	nVoutTokens := 0

	if len(*vins) > 0 {
		tokenVins = make([]*bchain.BcashToken, len(*vins))
		for i := range *vins {
			if (*vins)[i].BcashToken == nil {
				continue
			}
			token, err := w.convertToBchainBcashToken((*vins)[i].BcashToken)
			if err != nil {
				glog.Errorf("convertToBchainBcashToken error %v, tx %v, vin %v", err, txId, i)
				return nil, err
			}
			tokenVins[i] = token
			nVinTokens++
		}
	}

	if len(*vouts) > 0 {
		tokenVouts = make([]*bchain.BcashToken, len(*vouts))
		for i := range *vouts {
			if (*vouts)[i].BcashToken == nil {
				continue
			}
			token, err := w.convertToBchainBcashToken((*vouts)[i].BcashToken)
			if err != nil {
				glog.Errorf("convertToBchainBcashToken error %v, tx %v, vout %v", err, txId, i)
				return nil, err
			}
			tokenVouts[i] = token
			nVoutTokens++
		}
	}

	if nVinTokens == 0 && nVoutTokens == 0 {
		return nil, nil
	}

	bcashSpecific := &bchain.BcashSpecific{}
	if nVinTokens > 0 {
		bcashSpecific.TokenVins = tokenVins
	}
	if nVoutTokens > 0 {
		bcashSpecific.TokenVouts = tokenVouts
	}
	return bcashSpecific, nil
}

func (w *Worker) txFromTxAddress(txid string, ta *db.TxAddresses, bi *db.BlockInfo, bestheight uint32, addresses map[string]struct{}) *Tx {
	var err error
	var valInSat, valOutSat, feesSat big.Int
	vins := make([]Vin, len(ta.Inputs))
	for i := range ta.Inputs {
		tai := &ta.Inputs[i]
		vin := &vins[i]
		vin.N = i
		vin.ValueSat = (*Amount)(&tai.ValueSat)
		valInSat.Add(&valInSat, &tai.ValueSat)
		vin.Addresses, vin.IsAddress, err = tai.Addresses(w.chainParser)
		if tai.BcashToken != nil {
			vin.BcashToken, err = w.convertToApiBcashToken(tai.BcashToken)
			if err != nil {
				glog.Errorf("convertToApiBcashToken error %v, tx %v, input %v, tai %+v", err, txid, i, tai)
			}
		}
		if err != nil {
			glog.Errorf("tai.Addresses error %v, tx %v, input %v, tai %+v", err, txid, i, tai)
		}
		if w.db.HasExtendedIndex() {
			vin.Txid = tai.Txid
			vin.Vout = tai.Vout
		}
		aggregateAddresses(addresses, vin.Addresses, vin.IsAddress)
	}
	vouts := make([]Vout, len(ta.Outputs))
	for i := range ta.Outputs {
		tao := &ta.Outputs[i]
		vout := &vouts[i]
		vout.N = i
		vout.ValueSat = (*Amount)(&tao.ValueSat)
		valOutSat.Add(&valOutSat, &tao.ValueSat)
		vout.Addresses, vout.IsAddress, err = tao.Addresses(w.chainParser)
		if tao.BcashToken != nil {
			vout.BcashToken, err = w.convertToApiBcashToken(tao.BcashToken)
			if err != nil {
				glog.Errorf("convertToApiBcashToken error %v, tx %v, output %v, tao %+v", err, txid, i, tao)
			}
		}
		if err != nil {
			glog.Errorf("tai.Addresses error %v, tx %v, output %v, tao %+v", err, txid, i, tao)
		}
		vout.Spent = tao.Spent
		if vout.Spent && w.db.HasExtendedIndex() {
			vout.SpentTxID = tao.SpentTxid
			vout.SpentIndex = int(tao.SpentIndex)
			vout.SpentHeight = int(tao.SpentHeight)
		}
		aggregateAddresses(addresses, vout.Addresses, vout.IsAddress)
	}
	// for coinbase transactions valIn is 0
	feesSat.Sub(&valInSat, &valOutSat)
	if feesSat.Sign() == -1 {
		feesSat.SetUint64(0)
	}
	bcashSpecific, err := w.bcashPostProcessApiTx(txid, &vins, &vouts)
	if err != nil {
		glog.Errorf("bcashPostProcessApiTx error %v, tx %v", err, txid)
	}
	r := &Tx{
		Blockhash:     bi.Hash,
		Blockheight:   int(ta.Height),
		Blocktime:     bi.Time,
		Confirmations: bestheight - ta.Height + 1,
		FeesSat:       (*Amount)(&feesSat),
		Txid:          txid,
		ValueInSat:    (*Amount)(&valInSat),
		ValueOutSat:   (*Amount)(&valOutSat),
		Vin:           vins,
		Vout:          vouts,
		BcashSpecific: bcashSpecific,
	}
	if w.chainParser.SupportsVSize() {
		r.VSize = int(ta.VSize)
	} else {
		r.Size = int(ta.VSize)
	}
	return r
}

func computePaging(count, page, itemsOnPage int) (Paging, int, int, int) {

	if page < 0 {
		page = 0
	}
	if itemsOnPage <= 0 {
		itemsOnPage = 1
	}
	if count < 0 {
		count = 0
	}

	safeMultiply := func(a, b int) int {
		const maxSafeInt = 1000000000
		if a > 0 && b > 0 {
			if a > maxSafeInt/b {
				return maxSafeInt
			}
			return a * b
		}
		return 0
	}

	totalPages := (count - 1) / itemsOnPage
	if totalPages < 0 {
		totalPages = 0
	}

	from := safeMultiply(page, itemsOnPage)

	if from >= count {
		page = totalPages
		from = safeMultiply(page, itemsOnPage)
	}

	to := safeMultiply(page+1, itemsOnPage)
	if to > count {
		to = count
	}

	return Paging{
		ItemsOnPage: itemsOnPage,
		Page:        page + 1,
		TotalPages:  totalPages + 1,
	}, from, to, page
}

// computeAccountPaging pages over mempool entries followed by confirmed txids as a single
// sequence, so that a page never exceeds itemsOnPage and no tx falls between two pages.
func computeAccountPaging(mempoolCount, confirmedCount, page, itemsOnPage int) (pg Paging, mempoolFrom, mempoolTo, confirmedFrom, confirmedTo, normalizedPage int) {
	pg, from, to, normalizedPage := computePaging(mempoolCount+confirmedCount, page, itemsOnPage)
	mempoolFrom, mempoolTo = clampRange(from, to, mempoolCount)
	confirmedFrom, confirmedTo = clampRange(from-mempoolCount, to-mempoolCount, confirmedCount)
	return
}

// clampRange limits a window of the merged sequence to the bounds of one of its parts.
func clampRange(from, to, length int) (int, int) {
	from = min(max(from, 0), length)
	return from, min(max(to, from), length)
}

func (w *Worker) getEthereumContractBalance(addrDesc bchain.AddressDescriptor, index int, c *db.AddrContract, details AccountDetails, ticker *common.CurrencyRatesTicker, secondaryCoin string, erc20Balance *big.Int, erc20Batched bool, probes contractInfoProbes) (*Token, error) {
	standard := bchain.EthereumTokenStandardMap[c.Standard]
	ci, validContract, err := w.getProbedContractDescriptorInfo(c.Contract, standard, probes)
	if err != nil {
		return nil, errors.Annotatef(err, "getEthereumContractBalance %v", c.Contract)
	}
	t := Token{
		Contract:      ci.Contract,
		Name:          ci.Name,
		Symbol:        ci.Symbol,
		Type:          standard,
		Standard:      standard,
		Transfers:     int(c.Txs),
		Decimals:      ci.Decimals,
		ContractIndex: strconv.Itoa(index),
	}
	// return contract balances/values only at or above AccountDetailsTokenBalances
	if details >= AccountDetailsTokenBalances && validContract {
		if c.Standard == bchain.FungibleToken {
			// get Erc20 Contract Balance from blockchain, balance obtained from adding and subtracting transfers is not correct
			// Prefer pre-fetched batch balance when available to avoid redundant RPC calls.
			// If the contract was already part of a batch attempt, skip the per-contract fallback:
			// a nil result there indicates the call failed or returned an unparseable value, and
			// retrying as a single call would only amplify RPC load without changing the outcome.
			b := erc20Balance
			if b == nil && !erc20Batched {
				b, err = w.chain.EthereumTypeGetErc20ContractBalance(addrDesc, c.Contract)
				if err != nil {
					// return nil, nil, nil, errors.Annotatef(err, "EthereumTypeGetErc20ContractBalance %v %v", addrDesc, c.Contract)
					if errors.Cause(err) == eth.ErrInvalidErc20Balance {
						// Benign and high-volume: unparseable/empty balanceOf from a dead or non-ERC20-conforming
						// token. Tracked via the "invalid" metric; logged at V(2) to avoid flooding logs.
						glog.V(2).Infof("EthereumTypeGetErc20ContractBalance addr %v, contract %v, %v", addrDesc, c.Contract, err)
					} else {
						glog.Warningf("EthereumTypeGetErc20ContractBalance addr %v, contract %v, %v", addrDesc, c.Contract, err)
					}
				}
			}
			if b != nil {
				t.BalanceSat = (*Amount)(b)
				if secondaryCoin != "" {
					baseRate, found := w.GetContractBaseRate(ticker, t.Contract, 0)
					if found {
						value, err := strconv.ParseFloat(t.BalanceSat.DecimalString(t.Decimals), 64)
						if err == nil {
							t.BaseValue = value * baseRate
							if ticker != nil {
								secondaryRate, found := ticker.Rates[secondaryCoin]
								if found {
									t.SecondaryValue = t.BaseValue * float64(secondaryRate)
								}
							}
						}
					}
				}
			}
		} else {
			if len(c.Ids) > 0 {
				ids := make([]Amount, len(c.Ids))
				for j := range ids {
					ids[j] = (Amount)(c.Ids[j])
				}
				t.Ids = ids
			}
			if len(c.MultiTokenValues) > 0 {
				idValues := make([]MultiTokenValue, len(c.MultiTokenValues))
				for j := range idValues {
					idValues[j].Id = (*Amount)(&c.MultiTokenValues[j].Id)
					idValues[j].Value = (*Amount)(&c.MultiTokenValues[j].Value)
				}
				t.MultiTokenValues = idValues
			}
		}
	}

	return &t, nil
}

func hasEthereumTokenHoldingsField(t *Token) bool {
	if t == nil {
		return false
	}
	if t.BalanceSat != nil {
		return true
	}
	if len(t.Ids) > 0 {
		return true
	}
	return len(t.MultiTokenValues) > 0
}

// a fallback method in case internal transactions are not processed and there is no indexed info about contract balance for an address
func (w *Worker) getEthereumContractBalanceFromBlockchain(addrDesc, contract bchain.AddressDescriptor, details AccountDetails) (*Token, error) {
	var b *big.Int
	ci, validContract, err := w.getContractDescriptorInfo(contract, bchain.UnknownTokenStandard)
	if err != nil {
		return nil, errors.Annotatef(err, "GetContractInfo %v", contract)
	}
	// do not read contract balances etc in case of Basic option
	if details >= AccountDetailsTokenBalances && validContract {
		b, err = w.chain.EthereumTypeGetErc20ContractBalance(addrDesc, contract)
		if err != nil {
			// return nil, nil, nil, errors.Annotatef(err, "EthereumTypeGetErc20ContractBalance %v %v", addrDesc, c.Contract)
			if errors.Cause(err) == eth.ErrInvalidErc20Balance {
				glog.V(2).Infof("EthereumTypeGetErc20ContractBalance addr %v, contract %v, %v", addrDesc, contract, err)
			} else {
				glog.Warningf("EthereumTypeGetErc20ContractBalance addr %v, contract %v, %v", addrDesc, contract, err)
			}
		}
	} else {
		b = nil
	}
	return &Token{
		Type:          ci.Standard,
		Standard:      ci.Standard,
		BalanceSat:    (*Amount)(b),
		Contract:      ci.Contract,
		Name:          ci.Name,
		Symbol:        ci.Symbol,
		Transfers:     0,
		Decimals:      ci.Decimals,
		ContractIndex: "0",
	}, nil
}

// GetContractBaseRate returns contract rate in base coin from the ticker or DB at the timestamp. Zero timestamp means now.
func (w *Worker) GetContractBaseRate(ticker *common.CurrencyRatesTicker, token string, timestamp int64) (float64, bool) {
	if ticker == nil {
		return 0, false
	}
	rate, found := ticker.GetTokenRate(token)
	if !found {
		if timestamp == 0 {
			ticker = w.fiatRates.GetCurrentTicker("", token)
		} else {
			tickers, err := w.fiatRates.GetTickersForTimestamps([]int64{timestamp}, "", token)
			if err != nil || tickers == nil || len(*tickers) == 0 {
				ticker = nil
			} else {
				ticker = (*tickers)[0]
			}
		}
		if ticker == nil {
			return 0, false
		}
		rate, found = ticker.GetTokenRate(token)
	}

	return float64(rate), found
}

type ethereumTypeAddressData struct {
	tokens               Tokens
	contractInfo         *bchain.ContractInfo
	nonce                string
	confirmedNonce       string
	nonContractTxs       int
	internalTxs          int
	totalResults         int
	tokensBaseValue      float64
	tokensSecondaryValue float64
	stakingPools         []StakingPool
}

func (w *Worker) getSecondaryTicker(secondaryCoin string) *common.CurrencyRatesTicker {
	// Secondary fiat values are computed only when a secondary currency is
	// requested, so skip ticker lookup otherwise.
	if secondaryCoin == "" || w.fiatRates == nil {
		return nil
	}
	return getCurrentTicker(w.fiatRates, "", "")
}

func (w *Worker) getEthereumTypeAddressBalances(addrDesc bchain.AddressDescriptor, details AccountDetails, filter *AddressFilter, secondaryCoin string) (*db.AddrBalance, *ethereumTypeAddressData, error) {
	var ba *db.AddrBalance
	var nPending, nConfirmed uint64
	var confirmedNonceOK bool
	// unknown number of results for paging initially
	d := ethereumTypeAddressData{totalResults: -1}
	// details=basic consumes only the header counters; nothing it returns reads the contract array
	ca, err := w.db.GetAddrDescContracts(addrDesc, details == AccountDetailsBasic)
	if err != nil {
		return nil, nil, NewAPIError(fmt.Sprintf("Address not found, %v", err), true)
	}
	// Always fetch the native balance from the backend.
	b, err := w.chain.EthereumTypeGetBalance(addrDesc)
	if err != nil {
		return nil, nil, errors.Annotatef(err, "EthereumTypeGetBalance %v", addrDesc)
	}
	var filterDesc bchain.AddressDescriptor
	if filter.Contract != "" {
		// Optional contract filter narrows token balances and tx paging to a single contract.
		filterDesc, err = w.chainParser.GetAddrDescFromAddress(filter.Contract)
		if err != nil {
			return nil, nil, NewAPIError(fmt.Sprintf("Invalid contract filter, %v", err), true)
		}
	}
	if ca != nil {
		// Address has indexed contract/tx data; include totals and nonce.
		ba = &db.AddrBalance{
			Txs: uint32(ca.TotalTxs),
		}
		if b != nil {
			ba.BalanceSat = *b
		}
		nPending, nConfirmed, confirmedNonceOK, err = w.chain.EthereumTypeGetNonces(addrDesc, filter.WithConfirmedNonce, filter.PrivatePendingNonces...)
		if err != nil {
			return nil, nil, errors.Annotatef(err, "EthereumTypeGetNonces %v", addrDesc)
		}
		ticker := w.getSecondaryTicker(secondaryCoin)
		var erc20Balances map[string]*big.Int
		if details >= AccountDetailsTokenBalances && len(ca.Contracts) > 1 {
			// Batch ERC20 balanceOf calls to cut per-contract RPC; fallback is single-call per contract.
			erc20Contracts := make([]bchain.AddressDescriptor, 0, len(ca.Contracts))
			for i := range ca.Contracts {
				c := &ca.Contracts[i]
				// Only fungible tokens are eligible; respect a contract filter if present.
				if c.Standard != bchain.FungibleToken || w.chainParser.EthereumTypeIsIgnoredContract(c.Contract) {
					continue
				}
				if len(filterDesc) > 0 && !bytes.Equal(filterDesc, c.Contract) {
					continue
				}
				erc20Contracts = append(erc20Contracts, c.Contract)
			}
			if len(erc20Contracts) > 1 {
				balances, err := w.chain.EthereumTypeGetErc20ContractBalances(addrDesc, erc20Contracts)
				if err != nil {
					glog.Warningf("EthereumTypeGetErc20ContractBalances addr %v: %v", addrDesc, err)
				} else if len(balances) == len(erc20Contracts) {
					// Record every batched contract as a key, even when the value is nil. Map presence
					// signals that the batch already covered this contract so the consumer must not
					// fall back to a single call - that fallback was the source of N-fold RPC
					// amplification when batches returned per-element errors or unparseable results.
					erc20Balances = make(map[string]*big.Int, len(erc20Contracts))
					for i, bal := range balances {
						erc20Balances[string(erc20Contracts[i])] = bal
					}
				}
			}
		}
		if details > AccountDetailsBasic {
			// a single-contract filter is never worth a batch - the per-contract path is as cheap
			var probes contractInfoProbes
			if len(filterDesc) == 0 {
				probes = w.prefetchContractInfos(ca.Contracts)
			}
			d.tokens = make([]Token, len(ca.Contracts))
			var j int
			for i := range ca.Contracts {
				c := &ca.Contracts[i]
				// skip, not remove: filter.Vout below relies on the index into ca.Contracts
				if w.chainParser.EthereumTypeIsIgnoredContract(c.Contract) {
					continue
				}
				if len(filterDesc) > 0 {
					if !bytes.Equal(filterDesc, c.Contract) {
						continue
					}
					// filter only transactions of this contract
					filter.Vout = i + db.ContractIndexOffset
				}
				// Use prefetched batch balances when available. Map presence (not value) marks the
				// contract as batched so the helper skips its per-contract RPC fallback.
				var erc20Balance *big.Int
				var erc20Batched bool
				if erc20Balances != nil {
					erc20Balance, erc20Batched = erc20Balances[string(c.Contract)]
				}
				t, err := w.getEthereumContractBalance(addrDesc, i+db.ContractIndexOffset, c, details, ticker, secondaryCoin, erc20Balance, erc20Batched, probes)
				if err != nil {
					return nil, nil, err
				}
				// tokenBalances responses should not contain metadata-only tokens
				// without any holdings field.
				if details >= AccountDetailsTokenBalances && !hasEthereumTokenHoldingsField(t) {
					continue
				}
				d.tokens[j] = *t
				d.tokensBaseValue += t.BaseValue
				d.tokensSecondaryValue += t.SecondaryValue
				j++
			}
			d.tokens = d.tokens[:j]
			sort.Sort(d.tokens)
			w.enrichTokenProtocols(d.tokens, filter.Protocols)
		}
		d.contractInfo, err = w.db.GetContractInfo(addrDesc, bchain.UnknownTokenStandard)
		if err != nil {
			return nil, nil, err
		}
		if d.contractInfo != nil && d.contractInfo.Standard == bchain.UnhandledTokenStandard {
			d.contractInfo, _, err = w.getContractDescriptorInfo(addrDesc, bchain.UnknownTokenStandard)
			if err != nil {
				return nil, nil, err
			}
		}
		if filter.FromHeight == 0 && filter.ToHeight == 0 {
			// compute total results for paging
			if filter.Vout == AddressFilterVoutOff {
				d.totalResults = int(ca.TotalTxs)
			} else if filter.Vout == 0 {
				d.totalResults = int(ca.NonContractTxs)
			} else if filter.Vout == db.InternalTxIndexOffset {
				d.totalResults = int(ca.InternalTxs)
			} else if filter.Vout >= db.ContractIndexOffset && filter.Vout-db.ContractIndexOffset < len(ca.Contracts) {
				d.totalResults = int(ca.Contracts[filter.Vout-db.ContractIndexOffset].Txs)
			} else if filter.Vout == AddressFilterVoutQueryNotNecessary {
				d.totalResults = 0
			}
		}
		d.nonContractTxs = int(ca.NonContractTxs)
		d.internalTxs = int(ca.InternalTxs)
	} else {
		// addresses without any normal transactions can have internal transactions that were not processed and therefore balance
		if b != nil {
			ba = &db.AddrBalance{
				BalanceSat: *b,
			}
		}
		// A fresh address has no indexed data only because it has never sent a transaction (every
		// sender is recorded in the index), so both its pending and confirmed nonce are 0 - the same
		// value the indexed path would fetch, without a backend call. When the caller opted in,
		// surface the confirmed nonce as "0" for symmetry with the indexed path; omitting it would be
		// indistinguishable from the feature not being deployed. nPending/nConfirmed are already 0.
		confirmedNonceOK = filter.WithConfirmedNonce
	}
	// returns 0 for unknown address
	d.nonce = strconv.Itoa(int(nPending))
	// confirmed nonce is gated and best-effort: surfaced only when the caller opted in
	// and the backend lookup succeeded; otherwise it is left empty and omitted
	if confirmedNonceOK {
		d.confirmedNonce = strconv.Itoa(int(nConfirmed))
	}
	// special handling if filtering for a contract, return the contract details even though the address had no transactions with it
	if len(d.tokens) == 0 && len(filterDesc) > 0 && details >= AccountDetailsTokens {
		// Query the backend directly to return contract metadata/balance for filtered views.
		t, err := w.getEthereumContractBalanceFromBlockchain(addrDesc, filterDesc, details)
		if err != nil {
			return nil, nil, err
		}
		d.tokens = []Token{*t}
		// switch off query for transactions, there are no transactions
		filter.Vout = AddressFilterVoutQueryNotNecessary
		d.totalResults = -1
	}
	// if staking pool enabled, fetch the staking pool details
	if details >= AccountDetailsBasic {
		if len(w.chain.EthereumTypeGetSupportedStakingPools()) > 0 {
			// Staking pools are fetched separately and do not participate in ERC20 batching.
			d.stakingPools, err = w.getStakingPoolsData(addrDesc)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	return ba, &d, nil
}

func (w *Worker) getStakingPoolsData(addrDesc bchain.AddressDescriptor) ([]StakingPool, error) {
	var pools []StakingPool
	if len(w.chain.EthereumTypeGetSupportedStakingPools()) > 0 {
		sp, err := w.chain.EthereumTypeGetStakingPoolsData(addrDesc)
		if err != nil {
			return nil, err
		}
		for i := range sp {
			p := &sp[i]
			pools = append(pools, StakingPool{
				Contract:                p.Contract,
				Name:                    p.Name,
				PendingBalance:          (*Amount)(&p.PendingBalance),
				PendingDepositedBalance: (*Amount)(&p.PendingDepositedBalance),
				DepositedBalance:        (*Amount)(&p.DepositedBalance),
				WithdrawTotalAmount:     (*Amount)(&p.WithdrawTotalAmount),
				ClaimableAmount:         (*Amount)(&p.ClaimableAmount),
				RestakedReward:          (*Amount)(&p.RestakedReward),
				AutocompoundBalance:     (*Amount)(&p.AutocompoundBalance),
			})
		}
	}
	return pools, nil
}

func (w *Worker) txFromTxid(txid string, bestHeight uint32, option AccountDetails, blockInfo *db.BlockInfo, addresses map[string]struct{}) (*Tx, error) {
	var tx *Tx
	var err error
	// only ChainBitcoinType supports TxHistoryLight
	if option == AccountDetailsTxHistoryLight && w.chainType == bchain.ChainBitcoinType {
		ta, err := w.db.GetTxAddresses(txid)
		if err != nil {
			return nil, errors.Annotatef(err, "GetTxAddresses %v", txid)
		}
		if ta == nil {
			glog.Warning("DB inconsistency:  tx ", txid, ": not found in txAddresses")
			// as fallback, get tx from backend
			tx, err = w.getTransaction(txid, false, false, addresses)
			if err != nil {
				return nil, errors.Annotatef(err, "getTransaction %v", txid)
			}
		} else {
			if blockInfo == nil {
				blockInfo, err = w.db.GetBlockInfo(ta.Height)
				if err != nil {
					return nil, errors.Annotatef(err, "GetBlockInfo %v", ta.Height)
				}
				if blockInfo == nil {
					glog.Warning("DB inconsistency:  block height ", ta.Height, ": not found in db")
					// provide empty BlockInfo to return the rest of tx data
					blockInfo = &db.BlockInfo{}
				}
			}
			tx = w.txFromTxAddress(txid, ta, blockInfo, bestHeight, addresses)
		}
	} else {
		tx, err = w.getTransaction(txid, false, false, addresses)
		if err != nil {
			return nil, errors.Annotatef(err, "getTransaction %v", txid)
		}
	}
	return tx, nil
}

func (w *Worker) getAddrDescAndNormalizeAddress(address string) (bchain.AddressDescriptor, string, error) {
	addrDesc, err := w.chainParser.GetAddrDescFromAddress(address)
	if err != nil {
		// try if the address is not address descriptor converted to string
		var errAd error
		addrDesc, errAd = bchain.AddressDescriptorFromString(address)
		if errAd != nil {
			return nil, "", NewAPIError(fmt.Sprintf("Invalid address, %v", err), true)
		}
	}
	// convert the address to the format defined by the parser
	addresses, _, err := w.chainParser.GetAddressesFromAddrDesc(addrDesc)
	if err != nil {
		glog.V(2).Infof("GetAddressesFromAddrDesc error %v, %v", err, addrDesc)
	}
	if len(addresses) == 1 {
		address = addresses[0]
	}
	return addrDesc, address, nil
}

func isOwnAddress(address string, addresses []string) bool {
	if len(addresses) == 1 {
		return address == addresses[0]
	}
	return false
}

func setIsOwnAddress(tx *Tx, address string) {
	for j := range tx.Vin {
		vin := &tx.Vin[j]
		if isOwnAddress(address, vin.Addresses) {
			vin.IsOwn = true
		}
	}
	for j := range tx.Vout {
		vout := &tx.Vout[j]
		if isOwnAddress(address, vout.Addresses) {
			vout.IsOwn = true
		}
	}
}

func (w *Worker) getBchTokenSummary(ba *db.AddrBalance, option AccountDetails) (*Tokens, error) {
	if !w.is.IsBCH() {
		return nil, nil
	}

	if ba == nil || len(ba.Utxos) == 0 {
		return nil, nil
	}

	tokensMap := make(map[string]*Token)
	for i := range ba.Utxos {
		u := &ba.Utxos[i]
		if u.BcashToken == nil {
			continue
		}

		t, found := tokensMap[string(u.BcashToken.Category)]
		if !found {
			t = &Token{
				Category: hex.EncodeToString(u.BcashToken.Category),
				Type:     bchain.CashTokenStandard,
				Standard: bchain.CashTokenStandard,
			}

			tokenMeta, err := w.db.GetBcashTokenMeta(u.BcashToken.Category)
			if err != nil {
				return nil, errors.Annotatef(err, "GetBcashTokenMeta %x", u.BcashToken.Category)
			}
			if tokenMeta != nil {
				t.Name = tokenMeta.Name
				t.Description = tokenMeta.Description
				t.Symbol = tokenMeta.Symbol
				t.Decimals = int(tokenMeta.Decimals)
				t.Website = tokenMeta.Website
				t.Icon = tokenMeta.Icon
			}

			if option >= AccountDetailsTokenBalances {
				t.BalanceSat = (*Amount)(big.NewInt(0))
				t.Commitments = make([]string, 0)
			}

			tokensMap[string(u.BcashToken.Category)] = t
		}

		if option >= AccountDetailsTokenBalances {
			t.BalanceSat = (*Amount)(new(big.Int).Add((*big.Int)(t.BalanceSat), (*big.Int)(&u.BcashToken.Amount)))
			if u.BcashToken.Nft != nil {
				hexCommitment := hex.EncodeToString(u.BcashToken.Nft.Commitment)
				t.Commitments = append(t.Commitments, hexCommitment)

				nft, err := w.db.GetBcashTokenNftMeta(u.BcashToken.Category, u.BcashToken.Nft.Commitment)
				if err != nil {
					return nil, err
				}

				if nft != nil {
					if t.Nfts == nil {
						t.Nfts = make(map[string]Nft, 0)
					}
					t.Nfts[hexCommitment] = *nft
				}
			}
		}
	}

	if len(tokensMap) == 0 {
		return nil, nil
	}

	tokens := make(Tokens, 0, len(tokensMap))

	// Collect and sort the map keys (categories)
	keys := make([]string, 0, len(tokensMap))
	for k := range tokensMap {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i] < keys[j]
	})

	for _, category := range keys {
		t := tokensMap[category]
		if len(t.Commitments) > 1 {
			// sort by length and then alphabetically
			sort.Slice(t.Commitments, func(i, j int) bool {
				if len(t.Commitments[i]) == len(t.Commitments[j]) {
					return t.Commitments[i] < t.Commitments[j]
				}
				return len(t.Commitments[i]) < len(t.Commitments[j])
			})
		}
		tokens = append(tokens, *t)
	}

	return &tokens, nil
}

// GetAddress computes address value and gets transactions for given address
func (w *Worker) GetAddress(address string, page int, txsOnPage int, option AccountDetails, filter *AddressFilter, secondaryCoin string) (*Address, error) {
	if w.chainType == bchain.ChainEthereumType && strings.HasSuffix(strings.ToLower(address), ".eth") {
		ensResolver, ok := w.chain.(interface {
			ResolveENS(string) (*bchain.ENSResolution, error)
			CheckENSExpiration(string) (bool, error)
		})
		if !ok {
			return nil, fmt.Errorf("ENS resolution not supported for this chain")
		}

		expired, err := ensResolver.CheckENSExpiration(address)
		if err != nil {
			glog.Errorf("ENS expiration check failed for %s: %v", address, err)
			return nil, errors.New("ENS name not found")
		}
		if expired {
			return nil, errors.New("ENS name expired")
		}

		ensRes, err := ensResolver.ResolveENS(address)
		if err != nil {
			glog.Errorf("ENS resolution failed for %s: %v", address, err)
			return nil, errors.New("ENS name not found")
		}

		if ensRes == nil || ensRes.Address == "" {
			return nil, fmt.Errorf("ENS name not found: %s", address)
		}

		ensName := address
		address = ensRes.Address
		glog.Infof("ENS resolved %s to %s", ensName, ensRes.Address)
	}
	start := time.Now()
	page--
	if page < 0 {
		page = 0
	}
	var (
		ba                       *db.AddrBalance
		txm                      []string
		mempoolTxs               []*Tx
		mempoolTxCount           int
		txs                      []*Tx
		txids                    []string
		accountChainExtraData    *AccountChainExtraData
		pg                       Paging
		uBalSat                  big.Int
		uBalSending              big.Int
		uBalReceiving            big.Int
		totalReceived, totalSent *big.Int
		unconfirmedTxs           int
		totalResults             int
	)
	ed := &ethereumTypeAddressData{}
	addrDesc, address, err := w.getAddrDescAndNormalizeAddress(address)
	if err != nil {
		return nil, err
	}
	accountChainExtraData, err = w.getAccountChainExtraData(addrDesc)
	if err != nil {
		glog.Warningf("GetAccountChainExtraData error %v, %v", err, address)
	}
	if w.chainType == bchain.ChainEthereumType {
		ba, ed, err = w.getEthereumTypeAddressBalances(addrDesc, option, filter, secondaryCoin)
		if err != nil {
			return nil, err
		}
		totalResults = ed.totalResults
	} else {
		// ba can be nil if the address is only in mempool!
		utxoOption := db.AddressBalanceDetailNoUTXO
		if option >= AccountDetailsTokens {
			utxoOption = db.AddressBalanceDetailUTXO
		}
		ba, err = w.db.GetAddrDescBalance(addrDesc, db.AddressBalanceDetail(utxoOption))
		if err != nil {
			return nil, NewAPIError(fmt.Sprintf("Address not found, %v", err), true)
		}
		if ba != nil {
			// totalResults is known only if there is no filter
			if filter.Vout == AddressFilterVoutOff && filter.FromHeight == 0 && filter.ToHeight == 0 {
				totalResults = int(ba.Txs)
			} else {
				totalResults = -1
			}

			if option >= AccountDetailsTokenBalances {
				tokens, err := w.getBchTokenSummary(ba, option)
				if err != nil {
					return nil, NewAPIError(err.Error(), true)
				}

				if tokens != nil {
					ed.tokens = *tokens
				}
			}
		}
	}
	// address only in mempool; the paged sequence is then the pending txs alone
	if ba == nil {
		ba = &db.AddrBalance{}
	}
	addresses := w.newAddressesMapForAliases()
	// process mempool, only if toHeight is not specified
	if filter.ToHeight == 0 && !filter.OnlyConfirmed {
		txm, err = w.getAddressTxids(addrDesc, true, filter, maxInt)
		if err != nil {
			return nil, errors.Annotatef(err, "getAddressTxids %v true", addrDesc)
		}
		if option == AccountDetailsBasic {
			// Basic detail: skip per-tx loading. The count is the raw mempool
			// index length; it may include entries that have just been confirmed
			// but not yet evicted from the mempool. unconfirmedBalance/sending/
			// receiving are not computed and will be omitted from the response.
			unconfirmedTxs = len(txm)
		} else {
			for _, txid := range txm {
				tx, err := w.getTransaction(txid, false, true, addresses)
				// mempool transaction may fail
				if err != nil || tx == nil {
					glog.Warning("GetTransaction in mempool: ", err)
				} else {
					// skip already confirmed txs, mempool may be out of sync
					if tx.Confirmations == 0 {
						unconfirmedTxs++
						uBalReceiving.Add(&uBalReceiving, tx.getAddrVoutValue(addrDesc))
						// ethereum has a different logic - value not in input and add maximum possible fees
						if w.chainType == bchain.ChainEthereumType {
							uBalSending.Add(&uBalSending, tx.getAddrEthereumTypeMempoolInputValue(addrDesc))
						} else {
							uBalSending.Add(&uBalSending, tx.getAddrVinValue(addrDesc))
						}
						if option >= AccountDetailsTxidHistory {
							// entries past (page+1)*txsOnPage can never fall into the page window;
							// not retaining them bounds memory on addresses with a huge pending set
							if filter.Vout == AddressFilterVoutQueryNotNecessary || len(mempoolTxs) < (page+1)*txsOnPage {
								mempoolTxs = append(mempoolTxs, tx)
							}
							mempoolTxCount++
						}
					}
				}
			}
		}
	}
	appendMempoolTxs := func(from, to int) {
		for _, tx := range mempoolTxs[from:to] {
			if option == AccountDetailsTxidHistory {
				txids = append(txids, tx.Txid)
			} else if option >= AccountDetailsTxHistoryLight {
				setIsOwnAddress(tx, address)
				txs = append(txs, tx)
			}
		}
	}
	// get tx history if requested by option or check mempool if there are some transactions for a new address
	if option >= AccountDetailsTxidHistory && filter.Vout != AddressFilterVoutQueryNotNecessary {
		txc, err := w.getAddressTxids(addrDesc, false, filter, (page+1)*txsOnPage)
		if err == errFilteredScanLimit {
			// unwrapped: the servers recognise public errors only by a plain *APIError assertion
			return nil, err
		}
		if err != nil {
			return nil, errors.Annotatef(err, "getAddressTxids %v false", addrDesc)
		}
		bestheight, _, err := w.db.GetBestBlock()
		if err != nil {
			return nil, errors.Annotatef(err, "GetBestBlock")
		}
		var from, to, mempoolFrom, mempoolTo int
		pg, mempoolFrom, mempoolTo, from, to, page = computeAccountPaging(mempoolTxCount, len(txc), page, txsOnPage)
		// len(txc) >= txsOnPage means txc may have been truncated by maxResults, so the exact
		// TotalPages must come from totalResults; the mempool is always fetched in full
		if len(txc) >= txsOnPage {
			if totalResults < 0 {
				pg.TotalPages = -1
			} else {
				pg, _, _, _ = computePaging(totalResults+mempoolTxCount, page, txsOnPage)
			}
		}
		// mempool txs take the first slots of the paged sequence, before confirmed history
		appendMempoolTxs(mempoolFrom, mempoolTo)
		for i := from; i < to; i++ {
			txid := txc[i]
			if option == AccountDetailsTxidHistory {
				txids = append(txids, txid)
			} else {
				tx, err := w.txFromTxid(txid, bestheight, option, nil, addresses)
				if err != nil {
					return nil, err
				}
				setIsOwnAddress(tx, address)
				txs = append(txs, tx)
			}
		}
	} else if page == 0 {
		// no confirmed history is queried, so there is nothing to page against
		appendMempoolTxs(0, len(mempoolTxs))
	}
	if w.chainType == bchain.ChainBitcoinType {
		totalReceived = ba.ReceivedSat()
		totalSent = &ba.SentSat
	}
	var secondaryRate, totalSecondaryValue, totalBaseValue, secondaryValue float64
	if secondaryCoin != "" {
		ticker := w.fiatRates.GetCurrentTicker("", "")
		balance, err := strconv.ParseFloat((*Amount)(&ba.BalanceSat).DecimalString(w.chainParser.AmountDecimals()), 64)
		if ticker != nil && err == nil {
			r, found := ticker.Rates[secondaryCoin]
			if found {
				secondaryRate = float64(r)
			}
		}
		secondaryValue = secondaryRate * balance
		if w.chainType == bchain.ChainEthereumType {
			totalBaseValue += balance + ed.tokensBaseValue
			totalSecondaryValue = secondaryRate * totalBaseValue
		}
	}
	var unconfirmedBalanceSat, immatureBalanceSat *Amount
	if option > AccountDetailsBasic {
		uBalSat.Sub(&uBalReceiving, &uBalSending)
		unconfirmedBalanceSat = (*Amount)(&uBalSat)
	}
	if w.chainType == bchain.ChainBitcoinType && ba.BalanceSat.Sign() > 0 {
		immature, err := w.db.GetImmatureCoinbaseBalance(addrDesc)
		if err != nil {
			return nil, errors.Annotatef(err, "GetImmatureCoinbaseBalance %v", addrDesc)
		}
		immatureBalanceSat = amountOrNil(immature)
	}
	var contractInfoBestHeight uint32
	if ed.contractInfo != nil {
		h, _, err := w.db.GetBestBlock()
		if err != nil {
			return nil, errors.Annotatef(err, "GetBestBlock")
		}
		contractInfoBestHeight = h
	}
	r := &Address{
		Paging:                pg,
		AddrStr:               address,
		BalanceSat:            (*Amount)(&ba.BalanceSat),
		TotalReceivedSat:      (*Amount)(totalReceived),
		TotalSentSat:          (*Amount)(totalSent),
		Txs:                   int(ba.Txs),
		NonTokenTxs:           ed.nonContractTxs,
		InternalTxs:           ed.internalTxs,
		UnconfirmedBalanceSat: unconfirmedBalanceSat,
		UnconfirmedTxs:        unconfirmedTxs,
		UnconfirmedSending:    amountOrNil(&uBalSending),
		UnconfirmedReceiving:  amountOrNil(&uBalReceiving),
		ImmatureBalanceSat:    immatureBalanceSat,
		Transactions:          txs,
		Txids:                 txids,
		Tokens:                ed.tokens,
		SecondaryValue:        secondaryValue,
		TokensBaseValue:       ed.tokensBaseValue,
		TokensSecondaryValue:  ed.tokensSecondaryValue,
		TotalBaseValue:        totalBaseValue,
		TotalSecondaryValue:   totalSecondaryValue,
		ContractInfo:          contractInfoResultFromBchain(ed.contractInfo, contractInfoBestHeight),
		Nonce:                 ed.nonce,
		ConfirmedNonce:        ed.confirmedNonce,
		AddressAliases:        w.getAddressAliases(addresses),
		StakingPools:          ed.stakingPools,
		ChainExtraData:        accountChainExtraData,
	}
	// keep address backward compatible, set deprecated Erc20Contract value if ERC20 token
	if ed.contractInfo != nil && ed.contractInfo.Standard == bchain.ERC20TokenStandard {
		r.Erc20Contract = r.ContractInfo
	}
	glog.V(1).Info("GetAddress-", option, " ", address, ", ", time.Since(start))
	return r, nil
}

// isCoinbaseTx reports whether the indexed tx is a coinbase
func (w *Worker) isCoinbaseTx(txid string) (bool, error) {
	ta, err := w.db.GetTxAddresses(txid)
	if err != nil || ta == nil {
		return false, err
	}
	return db.IsCoinbaseTxAddresses(ta), nil
}

// Returns either the Amount or nil if the number is zero
func amountOrNil(num *big.Int) *Amount {
	if num.Cmp(big.NewInt(0)) == 0 {
		return nil
	}
	return (*Amount)(num)
}

func (w *Worker) balanceHistoryHeightsFromTo(fromTimestamp, toTimestamp int64) (uint32, uint32, uint32, uint32) {
	fromUnix := uint32(0)
	toUnix := maxUint32
	fromHeight := uint32(0)
	toHeight := maxUint32
	if fromTimestamp != 0 {
		fromUnix = uint32(fromTimestamp)
		fromHeight = w.is.GetBlockHeightOfTime(fromUnix)
	}
	if toTimestamp != 0 {
		toUnix = uint32(toTimestamp)
		toHeight = w.is.GetBlockHeightOfTime(toUnix)
	}
	return fromUnix, fromHeight, toUnix, toHeight
}

func (w *Worker) processInternalTransactionsForBalanceHistory(addrDesc bchain.AddressDescriptor, txid string, bh *BalanceHistory) error {
	if !bchain.ProcessInternalTransactions {
		return nil
	}

	internalData, err := w.db.GetEthereumInternalData(txid)
	if err != nil {
		return err
	}
	if internalData == nil {
		return nil
	}

	for i := range internalData.Transfers {
		f := &internalData.Transfers[i]
		txAddrDesc, err := w.chainParser.GetAddrDescFromAddress(f.From)
		if err != nil {
			return err
		}
		if bytes.Equal(addrDesc, txAddrDesc) {
			(*big.Int)(bh.SentSat).Add((*big.Int)(bh.SentSat), &f.Value)
			if f.From == f.To {
				(*big.Int)(bh.SentToSelfSat).Add((*big.Int)(bh.SentToSelfSat), &f.Value)
			}
		}

		txAddrDesc, err = w.chainParser.GetAddrDescFromAddress(f.To)
		if err != nil {
			return err
		}
		if bytes.Equal(addrDesc, txAddrDesc) {
			(*big.Int)(bh.ReceivedSat).Add((*big.Int)(bh.ReceivedSat), &f.Value)
		}
	}

	return nil
}

// getEthereumFeesSat computes the transaction fee actually paid, in the smallest
// unit of the chain. On L2 networks (Arbitrum, Optimism, Base, ...) the transaction
// gasPrice is only the bid price, while the receipt's effectiveGasPrice is the price
// actually charged, so it is preferred when available. Rollups that report a separate
// L1 data fee (l1Fee, e.g. the OP stack) have it added on top. Mempool transactions
// have no gasUsed yet and therefore no fee.
func getEthereumFeesSat(ethTxData *bchain.EthereumTxData) *big.Int {
	feesSat := new(big.Int)
	if ethTxData.GasUsed == nil {
		return feesSat
	}
	gasPrice := ethTxData.GasPrice
	if ethTxData.EffectiveGasPrice != nil && ethTxData.EffectiveGasPrice.Sign() > 0 {
		gasPrice = ethTxData.EffectiveGasPrice
	}
	if gasPrice != nil {
		feesSat.Mul(gasPrice, ethTxData.GasUsed)
	}
	if ethTxData.L1Fee != nil {
		feesSat.Add(feesSat, ethTxData.L1Fee)
	}
	return feesSat
}

func addEthereumFeesToBalanceHistory(ethTxData *bchain.EthereumTxData, bh *BalanceHistory) {
	(*big.Int)(bh.SentSat).Add((*big.Int)(bh.SentSat), getEthereumFeesSat(ethTxData))
}

func (w *Worker) processPrimaryVoutForBalanceHistory(
	addrDesc bchain.AddressDescriptor,
	bchainTx *bchain.Tx,
	selfAddrDesc map[string]struct{},
	bh *BalanceHistory,
) (bool, error) {
	countSentToSelf := false
	if len(bchainTx.Vout) == 0 {
		return countSentToSelf, nil
	}
	bchainVout := &bchainTx.Vout[0]
	if len(bchainVout.ScriptPubKey.Addresses) == 0 {
		return countSentToSelf, nil
	}

	txAddrDesc, err := w.chainParser.GetAddrDescFromAddress(bchainVout.ScriptPubKey.Addresses[0])
	if err != nil {
		return false, err
	}
	if bytes.Equal(addrDesc, txAddrDesc) {
		(*big.Int)(bh.ReceivedSat).Add((*big.Int)(bh.ReceivedSat), &bchainVout.ValueSat)
	}
	if _, found := selfAddrDesc[string(txAddrDesc)]; found {
		countSentToSelf = true
	}
	return countSentToSelf, nil
}

func (w *Worker) processEthereumLikeBalanceHistory(
	addrDesc bchain.AddressDescriptor,
	txid string,
	bchainTx *bchain.Tx,
	selfAddrDesc map[string]struct{},
	ethTxData *bchain.EthereumTxData,
	bh *BalanceHistory,
) error {
	// Ethereum-like transactions carry one primary transfer in Vout[0].
	// Principal movement is accounted only for successful/unknown-status txs.
	var value big.Int
	if len(bchainTx.Vout) > 0 {
		value = bchainTx.Vout[0].ValueSat
	}

	countSentToSelf := false
	includeTransferAmount := ethTxData.Status == bchain.TxStatusOK || ethTxData.Status == bchain.TxStatusUnknown
	if includeTransferAmount {
		var err error
		countSentToSelf, err = w.processPrimaryVoutForBalanceHistory(addrDesc, bchainTx, selfAddrDesc, bh)
		if err != nil {
			return err
		}

		// Internal transfers are shared accounting for Ethereum-like families.
		if err := w.processInternalTransactionsForBalanceHistory(addrDesc, txid, bh); err != nil {
			return err
		}
	}

	for i := range bchainTx.Vin {
		bchainVin := &bchainTx.Vin[i]
		if len(bchainVin.Addresses) == 0 {
			continue
		}

		txAddrDesc, err := w.chainParser.GetAddrDescFromAddress(bchainVin.Addresses[0])
		if err != nil {
			return err
		}
		if !bytes.Equal(addrDesc, txAddrDesc) {
			continue
		}

		if includeTransferAmount {
			(*big.Int)(bh.SentSat).Add((*big.Int)(bh.SentSat), &value)
			if countSentToSelf {
				if _, found := selfAddrDesc[string(txAddrDesc)]; found {
					(*big.Int)(bh.SentToSelfSat).Add((*big.Int)(bh.SentToSelfSat), &value)
				}
			}
		}
		// Fees always reduce spendable balance for sender-side matches.
		addEthereumFeesToBalanceHistory(ethTxData, bh)
	}

	return nil
}

func (w *Worker) processEthereumTypeBalanceHistory(
	addrDesc bchain.AddressDescriptor,
	txid string,
	bchainTx *bchain.Tx,
	selfAddrDesc map[string]struct{},
	bh *BalanceHistory,
) error {
	ethTxData := w.chainParser.GetEthereumTxData(bchainTx)

	switch w.chainParser.GetChainExtraPayloadType() {
	case bchain.ChainExtraPayloadTypeTron:
		return w.processTronBalanceHistory(addrDesc, txid, bchainTx, selfAddrDesc, ethTxData, bh)
	default:
		return w.processEthereumLikeBalanceHistory(addrDesc, txid, bchainTx, selfAddrDesc, ethTxData, bh)
	}
}

func (w *Worker) processBitcoinTypeBalanceHistory(
	addrDesc bchain.AddressDescriptor,
	ta *db.TxAddresses,
	selfAddrDesc map[string]struct{},
	bh *BalanceHistory,
) {
	countSentToSelf := false
	// detect if this input is the first of selfAddrDesc
	// to not to count sentToSelf multiple times if counting multiple xpub addresses
	ownInputIndex := -1
	for i := range ta.Inputs {
		tai := &ta.Inputs[i]
		if _, found := selfAddrDesc[string(tai.AddrDesc)]; found {
			if ownInputIndex < 0 {
				ownInputIndex = i
			}
		}
		if bytes.Equal(addrDesc, tai.AddrDesc) {
			(*big.Int)(bh.SentSat).Add((*big.Int)(bh.SentSat), &tai.ValueSat)
			if ownInputIndex == i {
				countSentToSelf = true
			}
		}
	}
	for i := range ta.Outputs {
		tao := &ta.Outputs[i]
		if bytes.Equal(addrDesc, tao.AddrDesc) {
			(*big.Int)(bh.ReceivedSat).Add((*big.Int)(bh.ReceivedSat), &tao.ValueSat)
		}
		if countSentToSelf {
			if _, found := selfAddrDesc[string(tao.AddrDesc)]; found {
				(*big.Int)(bh.SentToSelfSat).Add((*big.Int)(bh.SentToSelfSat), &tao.ValueSat)
			}
		}
	}
}

func (w *Worker) balanceHistoryForTxid(addrDesc bchain.AddressDescriptor, txid string, fromUnix, toUnix uint32, selfAddrDesc map[string]struct{}) (*BalanceHistory, error) {
	var time uint32
	var err error
	var ta *db.TxAddresses
	var bchainTx *bchain.Tx
	var height uint32
	if w.chainType == bchain.ChainBitcoinType {
		ta, err = w.db.GetTxAddresses(txid)
		if err != nil {
			return nil, err
		}
		if ta == nil {
			glog.Warning("DB inconsistency:  tx ", txid, ": not found in txAddresses")
			return nil, nil
		}
		height = ta.Height
	} else if w.chainType == bchain.ChainEthereumType {
		var h int
		bchainTx, h, err = w.txCache.GetTransaction(txid)
		if err != nil {
			return nil, err
		}
		if bchainTx == nil {
			glog.Warning("Inconsistency:  tx ", txid, ": not found in the blockchain")
			return nil, nil
		}
		height = uint32(h)
	}
	time = w.is.GetBlockTime(height)
	if time < fromUnix || time >= toUnix {
		return nil, nil
	}
	bh := BalanceHistory{
		Time:          time,
		Txs:           1,
		ReceivedSat:   &Amount{},
		SentSat:       &Amount{},
		SentToSelfSat: &Amount{},
		Txid:          txid,
	}
	if w.chainType == bchain.ChainBitcoinType {
		w.processBitcoinTypeBalanceHistory(addrDesc, ta, selfAddrDesc, &bh)
	} else if w.chainType == bchain.ChainEthereumType {
		if err := w.processEthereumTypeBalanceHistory(addrDesc, txid, bchainTx, selfAddrDesc, &bh); err != nil {
			return nil, err
		}
	}
	return &bh, nil
}

// DefaultBalanceHistoryMaxTxsREST / DefaultBalanceHistoryMaxTxsWS cap how many
// transactions a single balance-history request may aggregate, split by transport.
// The cap bounds per-request DB work (one read per aggregated transaction). REST is
// tighter (open, unauthenticated surface); WS is generous because Trezor Suite
// requests full account history over WS for its balance graph. Override or disable
// (0) via <NET>_{WS,REST}_BALANCE_HISTORY_MAX_TXS (<NET>_BALANCE_HISTORY_MAX_TXS
// sets both).
const (
	DefaultBalanceHistoryMaxTxsREST = 100000
	DefaultBalanceHistoryMaxTxsWS   = 1000000
)

// Transport labels for the balance-history metrics, identifying which surface
// served a request. Passed by the caller (the worker is transport-agnostic).
const (
	BalanceHistoryTransportWS   = "ws"
	BalanceHistoryTransportREST = "rest"
)

// GetBalanceHistory returns history of balance for given address. maxTxs bounds
// how many transactions in the requested range may be aggregated (0 = unlimited);
// the caller supplies the transport-specific cap (WS vs REST). transport labels
// the emitted metrics with the serving surface.
func (w *Worker) GetBalanceHistory(address string, fromTimestamp, toTimestamp int64, currencies []string, groupBy uint32, maxTxs int, transport string) (BalanceHistories, error) {
	var err error
	currencies, err = normalizeFiatCurrencies(currencies)
	if err != nil {
		return nil, err
	}
	bhs := make(BalanceHistories, 0)
	start := time.Now()
	addrDesc, _, err := w.getAddrDescAndNormalizeAddress(address)
	if err != nil {
		return nil, err
	}
	// do not get balance history for contracts
	if w.chainType == bchain.ChainEthereumType {
		ci, err := w.db.GetContractInfo(addrDesc, bchain.UnknownTokenStandard)
		if err != nil {
			return nil, err
		}
		if ci != nil {
			glog.Info("GetBalanceHistory ", address, " is a contract, skipping")
			return nil, NewAPIError("GetBalanceHistory for a contract not allowed", true)
		}
	}
	fromUnix, fromHeight, toUnix, toHeight := w.balanceHistoryHeightsFromTo(fromTimestamp, toTimestamp)
	if fromHeight >= toHeight {
		return bhs, nil
	}
	// Bound the work: each transaction in the range costs a DB read below, so an
	// unbounded scan over a heavy address is a cheap-to-send DoS. Fetch at most
	// one more than the cap so the overflow is detectable, then reject rather
	// than silently truncate (which would return a wrong balance history).
	maxResults := maxInt
	if maxTxs > 0 {
		maxResults = maxTxs + 1
	}
	txs, err := w.getAddressTxids(addrDesc, false, &AddressFilter{Vout: AddressFilterVoutOff, FromHeight: fromHeight, ToHeight: toHeight}, maxResults)
	if err != nil {
		return nil, err
	}
	if w.metrics != nil {
		w.metrics.BalanceHistoryTxs.With(common.Labels{"transport": transport, "path": "address"}).Observe(float64(len(txs)))
	}
	if maxTxs > 0 && len(txs) > maxTxs {
		if w.metrics != nil {
			w.metrics.BalanceHistoryCapExceeded.With(common.Labels{"transport": transport, "path": "address"}).Inc()
		}
		return nil, NewAPIError(fmt.Sprintf("balance history spans more than %d transactions in the requested range; narrow the from/to range", maxTxs), true)
	}
	selfAddrDesc := map[string]struct{}{string(addrDesc): {}}
	for txi := len(txs) - 1; txi >= 0; txi-- {
		bh, err := w.balanceHistoryForTxid(addrDesc, txs[txi], fromUnix, toUnix, selfAddrDesc)
		if err != nil {
			return nil, err
		}
		if bh != nil {
			bhs = append(bhs, *bh)
		}
	}
	bha := bhs.SortAndAggregate(groupBy)
	if w.metrics != nil {
		w.metrics.BalanceHistoryPoints.With(common.Labels{"path": "address"}).Observe(float64(len(bha)))
	}
	w.setFiatRateToBalanceHistories(bha, currencies, "address")
	glog.V(1).Info("GetBalanceHistory ", address, ", blocks ", fromHeight, "-", toHeight, ", count ", len(bha), ", ", time.Since(start))
	return bha, nil
}

func (w *Worker) waitForBackendSync() {
	// wait a short time if blockbook is synchronizing with backend
	inSync, _, _, _ := w.is.GetSyncState()
	count := 30
	for !inSync && count > 0 {
		time.Sleep(time.Millisecond * 100)
		count--
		inSync, _, _, _ = w.is.GetSyncState()
	}
}

func (w *Worker) getAddrDescUtxo(addrDesc bchain.AddressDescriptor, ba *db.AddrBalance, onlyConfirmed bool, onlyMempool bool, knownBestHeight *uint32) (Utxos, error) {
	w.waitForBackendSync()
	var err error
	utxos := make(Utxos, 0, 8)
	// Store mempool outpoints so they are not duplicated from index in case of
	// import of new block while processing utxos, issue #275.
	inMempool := make(map[string]struct{})
	// outputs could be spent in mempool, record and check mempool spends
	spentInMempool := make(map[string]struct{})
	if !onlyConfirmed {
		// get utxo from mempool
		txm, err := w.getAddressTxids(addrDesc, true, &AddressFilter{Vout: AddressFilterVoutOff}, maxInt)
		if err != nil {
			return nil, err
		}
		if len(txm) > 0 {
			mc := make([]*bchain.Tx, len(txm))
			for i, txid := range txm {
				// get mempool txs and process their inputs to detect spends between mempool txs
				bchainTx, _, err := w.txCache.GetTransaction(txid)
				// mempool transaction may fail
				if err != nil {
					glog.Error("GetTransaction in mempool ", txid, ": ", err)
				} else {
					mc[i] = bchainTx
					// get outputs spent by the mempool tx
					for i := range bchainTx.Vin {
						vin := &bchainTx.Vin[i]
						spentInMempool[vin.Txid+":"+strconv.Itoa(int(vin.Vout))] = struct{}{}
					}
				}
			}
			for _, bchainTx := range mc {
				if bchainTx != nil {
					for i := range bchainTx.Vout {
						vout := &bchainTx.Vout[i]
						vad, bcashToken, err := w.GetAddrDescAndTokenFromVout(vout)
						if err == nil && bytes.Equal(addrDesc, vad) {
							// report only outpoints that are not spent in mempool
							_, e := spentInMempool[bchainTx.Txid+":"+strconv.Itoa(i)]
							if !e {
								coinbase := false
								if len(bchainTx.Vin) == 1 && len(bchainTx.Vin[0].Coinbase) > 0 {
									coinbase = true
								}
								utxos = append(utxos, Utxo{
									Txid:       bchainTx.Txid,
									Vout:       int32(i),
									AmountSat:  (*Amount)(&vout.ValueSat),
									Locktime:   bchainTx.LockTime,
									Coinbase:   coinbase,
									BcashToken: bcashToken,
								})
								inMempool[bchainTx.Txid+":"+strconv.Itoa(i)] = struct{}{}
							}
						}
					}
				}
			}
		}
	}
	if !onlyMempool {
		// get utxo from index
		if ba == nil {
			ba, err = w.db.GetAddrDescBalance(addrDesc, db.AddressBalanceDetailUTXO)
			if err != nil {
				return nil, NewAPIError(fmt.Sprintf("Address not found, %v", err), true)
			}
		}
		// ba can be nil if the address is only in mempool!
		if ba != nil && len(ba.Utxos) > 0 {
			var bestheight int
			if knownBestHeight != nil {
				bestheight = int(*knownBestHeight)
			} else {
				b, _, err := w.db.GetBestBlock()
				if err != nil {
					return nil, err
				}
				bestheight = int(b)
			}
			var checksum big.Int
			checksum.Set(&ba.BalanceSat)
			// go backwards to get the newest first
			for i := len(ba.Utxos) - 1; i >= 0; i-- {
				utxo := &ba.Utxos[i]
				txid, err := w.chainParser.UnpackTxid(utxo.BtxID)
				if err != nil {
					return nil, err
				}
				_, e := spentInMempool[txid+":"+strconv.Itoa(int(utxo.Vout))]
				if !e {
					confirmations := bestheight - int(utxo.Height) + 1
					coinbase := false
					// for performance reasons, check coinbase transactions only in minimum confirmantion range
					if confirmations < w.chainParser.MinimumCoinbaseConfirmations() {
						if coinbase, err = w.isCoinbaseTx(txid); err != nil {
							return nil, err
						}
					}
					_, e = inMempool[txid+":"+strconv.Itoa(int(utxo.Vout))]
					if !e {
						utxos = append(utxos, Utxo{
							Txid:          txid,
							Vout:          utxo.Vout,
							AmountSat:     (*Amount)(&utxo.ValueSat),
							Height:        int(utxo.Height),
							Confirmations: confirmations,
							Coinbase:      coinbase,
							BcashToken:    utxo.BcashToken,
						})
					}
				}
				checksum.Sub(&checksum, &utxo.ValueSat)
			}
			if checksum.Uint64() != 0 {
				glog.Warning("DB inconsistency:  ", addrDesc, ": checksum is not zero, checksum=", checksum.Int64())
			}
		}
	}
	return utxos, nil
}

// GetAddressUtxo returns unspent outputs for given address
func (w *Worker) GetAddressUtxo(address string, onlyConfirmed bool) (Utxos, error) {
	if w.chainType != bchain.ChainBitcoinType {
		return nil, NewAPIError("Not supported", true)
	}
	start := time.Now()
	addrDesc, err := w.chainParser.GetAddrDescFromAddress(address)
	if err != nil {
		return nil, NewAPIError(fmt.Sprintf("Invalid address '%v', %v", address, err), true)
	}
	r, err := w.getAddrDescUtxo(addrDesc, nil, onlyConfirmed, false, nil)
	if err != nil {
		return nil, err
	}
	glog.V(1).Info("GetAddressUtxo ", address, ", ", len(r), " utxos, ", time.Since(start))
	return r, nil
}

// GetBlocks returns BlockInfo for blocks on given page
func (w *Worker) GetBlocks(page int, blocksOnPage int) (*Blocks, error) {
	start := time.Now()
	page--
	if page < 0 {
		page = 0
	}
	b, _, err := w.db.GetBestBlock()
	bestheight := int(b)
	if err != nil {
		return nil, errors.Annotatef(err, "GetBestBlock")
	}
	pg, from, to, page := computePaging(bestheight+1, page, blocksOnPage)
	r := &Blocks{Paging: pg}
	r.Blocks = make([]db.BlockInfo, to-from)
	for i := from; i < to; i++ {
		bi, err := w.db.GetBlockInfo(uint32(bestheight - i))
		if err != nil {
			return nil, err
		}
		if bi == nil {
			r.Blocks = r.Blocks[:i]
			break
		}
		r.Blocks[i-from] = *bi
	}
	glog.V(1).Info("GetBlocks page ", page, ", ", time.Since(start))
	return r, nil
}

// getBlockHashBlockID returns block hash from block height or block hash
func (w *Worker) getBlockHashBlockID(bid string) string {
	// try to decide if passed string (bid) is block height or block hash
	// if it's a number, must be less than int32
	var hash string
	height, err := strconv.Atoi(bid)
	if err == nil && height < int(maxUint32) {
		hash, err = w.db.GetBlockHash(uint32(height))
		if err != nil {
			hash = bid
		}
	} else {
		hash = bid
	}
	return hash
}

// getBlockInfoFromBlockID returns block info from block height or block hash
func (w *Worker) getBlockInfoFromBlockID(bid string) (*bchain.BlockInfo, error) {
	hash := w.getBlockHashBlockID(bid)
	if hash == "" {
		return nil, NewAPIError("Block not found", true)
	}
	bi, err := w.chain.GetBlockInfo(hash)
	return bi, err
}

// GetFeeStats returns statistics about block fees
func (w *Worker) GetFeeStats(bid string) (*FeeStats, error) {
	// txSpecific extends Tx with an additional Size and Vsize info
	type txSpecific struct {
		*bchain.Tx
		Vsize int `json:"vsize,omitempty"`
		Size  int `json:"size,omitempty"`
	}

	start := time.Now()
	bi, err := w.getBlockInfoFromBlockID(bid)
	if err != nil {
		if err == bchain.ErrBlockNotFound {
			return nil, NewAPIError("Block not found", true)
		}
		return nil, NewAPIError(fmt.Sprintf("Block not found, %v", err), true)
	}

	feesPerKb := make([]int64, 0, len(bi.Txids))
	totalFeesSat := big.NewInt(0)
	averageFeePerKb := int64(0)

	for _, txid := range bi.Txids {
		// Get a raw JSON with transaction details, including size, vsize, hex
		txSpecificJSON, err := w.chain.GetTransactionSpecific(&bchain.Tx{Txid: txid})
		if err != nil {
			return nil, errors.Annotatef(err, "GetTransactionSpecific")
		}

		// Serialize the raw JSON into TxSpecific struct
		var txSpec txSpecific
		err = json.Unmarshal(txSpecificJSON, &txSpec)
		if err != nil {
			return nil, errors.Annotatef(err, "Unmarshal")
		}

		// Calculate the TX size in bytes
		txSize := 0
		if txSpec.Vsize > 0 {
			txSize = txSpec.Vsize
		} else if txSpec.Size > 0 {
			txSize = txSpec.Size
		} else if txSpec.Hex != "" {
			txSize = len(txSpec.Hex) / 2
		} else {
			errMsg := "Cannot determine the transaction size from neither Vsize, Size nor Hex! Txid: " + txid
			return nil, NewAPIError(errMsg, true)
		}

		// Get values of TX inputs and outputs
		txAddresses, err := w.db.GetTxAddresses(txid)
		if err != nil {
			return nil, errors.Annotatef(err, "GetTxAddresses")
		}

		// Calculate total fees in Satoshis
		feeSat := big.NewInt(0)
		for _, input := range txAddresses.Inputs {
			feeSat = feeSat.Add(&input.ValueSat, feeSat)
		}

		// Zero inputs means it's a Coinbase TX - skip it
		if feeSat.Cmp(big.NewInt(0)) == 0 {
			continue
		}

		for _, output := range txAddresses.Outputs {
			feeSat = feeSat.Sub(feeSat, &output.ValueSat)
		}
		totalFeesSat.Add(totalFeesSat, feeSat)

		// Convert feeSat to fee per kilobyte and add to an array for decile calculation
		feePerKb := int64(float64(feeSat.Int64()) / float64(txSize) * 1000)
		averageFeePerKb += feePerKb
		feesPerKb = append(feesPerKb, feePerKb)
	}

	var deciles [11]int64
	n := len(feesPerKb)

	if n > 0 {
		averageFeePerKb /= int64(n)

		// Sort fees and calculate the deciles
		sort.Slice(feesPerKb, func(i, j int) bool { return feesPerKb[i] < feesPerKb[j] })
		for k := 0; k <= 10; k++ {
			index := int(math.Floor(0.5+float64(k)*float64(n+1)/10)) - 1
			if index < 0 {
				index = 0
			} else if index >= n {
				index = n - 1
			}
			deciles[k] = feesPerKb[index]
		}
	}

	glog.V(1).Info("GetFeeStats ", bid, " (", len(feesPerKb), " txs), ", time.Since(start))

	return &FeeStats{
		TxCount:         len(feesPerKb),
		AverageFeePerKb: averageFeePerKb,
		TotalFeesSat:    (*Amount)(totalFeesSat),
		DecilesFeePerKb: deciles,
	}, nil
}

// GetBlock returns paged data about block
func (w *Worker) GetBlock(bid string, page int, txsOnPage int) (*Block, error) {
	start := time.Now()
	page--
	if page < 0 {
		page = 0
	}
	bi, err := w.getBlockInfoFromBlockID(bid)
	if err != nil {
		if err == bchain.ErrBlockNotFound {
			return nil, NewAPIError("Block not found", true)
		}
		return nil, NewAPIError(fmt.Sprintf("Block not found, %v", err), true)
	}
	dbi := &db.BlockInfo{
		Hash:   bi.Hash,
		Height: bi.Height,
		Time:   bi.Time,
	}
	txCount := len(bi.Txids)
	bestheight, _, err := w.db.GetBestBlock()
	if err != nil {
		return nil, errors.Annotatef(err, "GetBestBlock")
	}
	pg, from, to, page := computePaging(txCount, page, txsOnPage)
	txs := make([]*Tx, to-from)
	txi := 0
	addresses := w.newAddressesMapForAliases()
	for i := from; i < to; i++ {
		txs[txi], err = w.txFromTxid(bi.Txids[i], bestheight, AccountDetailsTxHistoryLight, dbi, addresses)
		if err != nil {
			return nil, err
		}
		txi++
	}
	if bi.Prev == "" && bi.Height != 0 {
		bi.Prev, _ = w.db.GetBlockHash(bi.Height - 1)
	}
	if bi.Next == "" && bi.Height != bestheight {
		bi.Next, _ = w.db.GetBlockHash(bi.Height + 1)
	}
	txs = txs[:txi]
	bi.Txids = nil
	glog.V(1).Info("GetBlock ", bid, ", page ", page, ", ", time.Since(start))
	return &Block{
		Paging: pg,
		BlockInfo: BlockInfo{
			Hash:          bi.Hash,
			Prev:          bi.Prev,
			Next:          bi.Next,
			Height:        bi.Height,
			Confirmations: bi.Confirmations,
			Size:          bi.Size,
			Time:          bi.Time,
			Bits:          bi.Bits,
			Difficulty:    string(bi.Difficulty),
			MerkleRoot:    bi.MerkleRoot,
			Nonce:         string(bi.Nonce),
			Txids:         bi.Txids,
			Version:       bi.Version,
		},
		TxCount:        txCount,
		Transactions:   txs,
		AddressAliases: w.getAddressAliases(addresses),
	}, nil
}

// GetBlockRaw returns paged data about block
func (w *Worker) GetBlockRaw(bid string) (*BlockRaw, error) {
	hash := w.getBlockHashBlockID(bid)
	if hash == "" {
		return nil, NewAPIError("Block not found", true)
	}
	hex, err := w.chain.GetBlockRaw(hash)
	if err != nil {
		if err == bchain.ErrBlockNotFound {
			return nil, NewAPIError("Block not found", true)
		}
		return nil, err
	}
	return &BlockRaw{Hex: hex}, err
}

// GetBlockFiltersBatch returns array of block filter data in the format ["height:hash:filter",...] if blocks greater than bestKnownBlockHash
func (w *Worker) GetBlockFiltersBatch(bestKnownBlockHash string, pageSize int) ([]string, error) {
	if w.is.BlockGolombFilterP == 0 {
		return nil, NewAPIError("Not supported", true)
	}
	if pageSize > 10000 {
		return nil, NewAPIError("pageSize max 10000", true)
	}
	if pageSize <= 0 {
		pageSize = 1000
	}
	bi, err := w.chain.GetBlockInfo(bestKnownBlockHash)
	if err != nil {
		return nil, err
	}
	bestHeight, _, err := w.db.GetBestBlock()
	if err != nil {
		return nil, err
	}
	from := bi.Height + 1
	to := bestHeight + 1
	if from >= to {
		return []string{}, nil
	}
	if to-from > uint32(pageSize) {
		to = from + uint32(pageSize)
	}
	r := make([]string, 0, to-from)
	for i := from; i < to; i++ {
		blockHash, err := w.db.GetBlockHash(uint32(i))
		if err != nil {
			return nil, err
		}
		blockFilter, err := w.db.GetBlockFilter(blockHash)
		if err != nil {
			return nil, err
		}
		r = append(r, fmt.Sprintf("%d:%s:%s", i, blockHash, blockFilter))
	}
	return r, err
}

// ComputeFeeStats computes fee distribution in defined blocks and logs them to log
func (w *Worker) ComputeFeeStats(blockFrom, blockTo int, stopCompute chan os.Signal) error {
	bestheight, _, err := w.db.GetBestBlock()
	if err != nil {
		return errors.Annotatef(err, "GetBestBlock")
	}
	for block := blockFrom; block <= blockTo; block++ {
		hash, err := w.db.GetBlockHash(uint32(block))
		if err != nil {
			return err
		}
		bi, err := w.chain.GetBlockInfo(hash)
		if err != nil {
			return err
		}
		// process only blocks with enough transactions
		if len(bi.Txids) > 20 {
			dbi := &db.BlockInfo{
				Hash:   bi.Hash,
				Height: bi.Height,
				Time:   bi.Time,
			}
			txids := bi.Txids
			if w.chainType == bchain.ChainBitcoinType {
				// skip the coinbase transaction
				txids = txids[1:]
			}
			fees := make([]int64, len(txids))
			sum := int64(0)
			for i, txid := range txids {
				select {
				case <-stopCompute:
					glog.Info("ComputeFeeStats interrupted at height ", block)
					return db.ErrOperationInterrupted
				default:
					tx, err := w.txFromTxid(txid, bestheight, AccountDetailsTxHistoryLight, dbi, nil)
					if err != nil {
						return err
					}
					fee := tx.FeesSat.AsInt64()
					fees[i] = fee
					sum += fee
				}
			}
			sort.Slice(fees, func(i, j int) bool { return fees[i] < fees[j] })
			step := float64(len(fees)) / 10
			percentils := ""
			for i := float64(0); i < float64(len(fees)+1); i += step {
				ii := int(math.Round(i))
				if ii >= len(fees) {
					ii = len(fees) - 1
				}
				percentils += "," + strconv.FormatInt(fees[ii], 10)
			}
			glog.Info(block, ",", time.Unix(bi.Time, 0).Format(time.RFC3339), ",", len(bi.Txids), ",", sum, ",", float64(sum)/float64(len(bi.Txids)), percentils)
		}
	}
	return nil
}

func nonZeroTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

const (
	systemInfoSyncStartGrace = 5 * time.Second
	systemInfoStaleBlocks    = 12
	// systemInfoMinStale floors the window systemInfoStaleBlocks derives from the chain
	// cadence. Twelve block times is 3s on Arbitrum and 1.2s on Robinhood, under ordinary
	// RPC and GC jitter. eth.TipStaleThreshold clamps its analogous window the same way,
	// and the floor is what lets a fast chain's configured cadence be corrected downwards
	// without tightening this check.
	systemInfoMinStale = 30 * time.Second
	// systemInfoSyncedGap is the floor for how far the indexed height may trail the backend
	// tip and still count as synchronized. It covers the one-block window between the tip
	// advancing and that block being connected, which would otherwise flap the status.
	systemInfoSyncedGap = 1
	// systemInfoSyncedGapWindow turns that floor into wall clock. One block is 12s of slack
	// on Ethereum but 0.25s on Arbitrum, where an excursion peaking at 211 blocks - 53s of
	// real lag - read as out-of-sync and paged. Same value as systemInfoMinStale on purpose:
	// under 30s is jitter for both checks.
	systemInfoSyncedGapWindow = systemInfoMinStale
	// systemInfoMinBlockPeriod floors the cadence the window is divided by, capping the
	// derived tolerance at 300 blocks. 100ms is the fastest cadence any supported chain
	// configures (Robinhood); anything smaller is a misconfigured averageBlockTimeMs or
	// a degenerate observed average.
	systemInfoMinBlockPeriod = 100 * time.Millisecond
)

// systemInfoInSync decides the externally reported in-sync state from the raw
// IsSynchronized flag plus a freshness/tip check. The tip rescue (out-of-sync -> synced)
// applies to any chain with a known block period, not only EVM: the raw flag is cleared for
// the whole of every resync iteration, so without it a chain that takes longer than the
// start grace to connect a batch reads out-of-sync mid-iteration even though its index is
// at the tip. The demotion (synced -> out-of-sync on a stale index) stays EVM-only; see the
// comment on it. A chain with no configured cadence (blockPeriod <= 0) keeps the raw flag.
func systemInfoInSync(inSync bool, initialSync bool, chainType bchain.ChainType, bestHeight uint32, backendBlocks int, lastBlockTime, startSync, now time.Time, blockPeriod time.Duration) bool {
	if !inSync && !initialSync {
		// If less than 5 seconds into syncing, return inSync=true to avoid short
		// out-of-sync reports that confuse monitoring.
		if startSync.Add(systemInfoSyncStartGrace).After(now) {
			inSync = true
		}
	}

	if blockPeriod <= 0 {
		return inSync
	}
	// Neither input path validates the cadence beyond > 0, and the gap tolerance below
	// scales linearly with it, so floor it to bound what a bad value can buy.
	if blockPeriod < systemInfoMinBlockPeriod {
		blockPeriod = systemInfoMinBlockPeriod
	}

	threshold := systemInfoStaleBlocks * blockPeriod
	if threshold < systemInfoMinStale {
		threshold = systemInfoMinStale
	}
	isFresh := !lastBlockTime.Add(threshold).Before(now)

	// Tolerate the blocks the chain produces inside the window, never fewer than one.
	// Derived from the constant, not from threshold above: 12 block times divided by the
	// block time is 12 blocks on every chain, which would stretch Bitcoin to two hours.
	syncedGap := int64(systemInfoSyncedGap)
	if lag := int64(systemInfoSyncedGapWindow / blockPeriod); lag > syncedGap {
		syncedGap = lag
	}

	// A sync loop can stay inside ResyncIndex while new blocks keep arriving. If the indexed
	// height is at (or close behind) the backend tip and the index was updated recently,
	// report the externally observable state as synchronized. int64 avoids underflow if the
	// backend reports a lower tip.
	gap := int64(backendBlocks) - int64(bestHeight)
	// A negative gap is the steady state for RefreshSyncMetrics, whose backend tip is a
	// snapshot from the end of the previous resync iteration, so the same distance is
	// tolerated in both directions. backendBlocks > 0 keeps the rescue from firing before
	// any tip was observed.
	if gap < 0 {
		// Bounded, not clamped to zero: disconnect/reconnect churn refreshes LastSync,
		// so an index far past a live tip would read fresh indefinitely.
		gap = -gap
	}
	if !inSync && !initialSync && backendBlocks > 0 && gap <= syncedGap && isFresh {
		return true
	}

	// Demote a synced-but-stale index on EVM chains only. Their tip arrives over a newHeads
	// subscription that can die silently, their spacing is near-deterministic, and 12 block
	// times floored at 30s leaves large headroom. UTXO block arrival is Poisson: a natural
	// gap past 12 mean spacings is ~6e-6 per block, and Bitcoin's configured 600s against
	// an observed ~682s makes the window tighter than nominal, so across the fleet this
	// would demote healthy nodes a few times a year and page via blockbookApiInSync. A
	// stalled UTXO indexer is caught by BlockbookIndexStalled (blockbook_best_height against
	// blockbook_backend_best_height), which is chain-agnostic and does not read this flag.
	if inSync && !isFresh && chainType == bchain.ChainEthereumType {
		return false
	}

	return inSync
}

// syncBlockPeriod returns the block cadence the sync freshness checks normalize by.
// It prefers the configured averageBlockTimeMs - stable, available before enough blocks
// are observed, sub-second capable, and the same value the tip watchdog uses - and falls
// back to the observed average. Shared by GetSystemInfo and RefreshSyncMetrics so the
// /api/ inSync field and the blockbook_synchronized gauge cannot disagree.
func syncBlockPeriod(chain bchain.BlockChain, is *common.InternalState) time.Duration {
	// Fractional seconds: the integer GetAvgBlockPeriod truncates a sub-second cadence to
	// 0, and a 0 here makes systemInfoInSync return at blockPeriod <= 0, silently skipping
	// the freshness and tip-gap checks on exactly the sub-second EVM chains this targets.
	blockPeriod := time.Duration(is.GetAvgBlockPeriodSeconds() * float64(time.Second))
	if p, ok := chain.(interface {
		AverageBlockTimeDuration() (time.Duration, error)
	}); ok {
		if d, err := p.AverageBlockTimeDuration(); err == nil && d > 0 {
			blockPeriod = d
		}
	}
	return blockPeriod
}

// syncChainType returns the chain type systemInfoInSync gates its demotion on. A chain or
// parser that is not wired up yet (startup, and the unit tests) degrades to the UTXO type,
// which is the side of the gate that leaves the raw flag alone.
func syncChainType(chain bchain.BlockChain) bchain.ChainType {
	if chain == nil {
		return bchain.ChainBitcoinType
	}
	if p := chain.GetChainParser(); p != nil {
		return p.GetChainType()
	}
	return bchain.ChainBitcoinType
}

// RefreshSyncMetrics publishes the sync-state gauges from internal state and the cached
// backend info with no backend round trip, so it can run on a short timer. These gauges
// used to be written only by the ~15-minute app-info loop, which needs three RPCs, so a
// stall stayed invisible for up to 16 minutes. backend_best_height is held back until a
// height has been observed, since a 0 reads as "no blocks produced" to the stuck rules.
func RefreshSyncMetrics(is *common.InternalState, chain bchain.BlockChain, metrics *common.Metrics) {
	if is == nil || metrics == nil {
		return
	}
	// One locked snapshot: taking backend info, the initial-sync flag and the sync state
	// through separate accessors let a concurrent resync land between them and tear the
	// backend-vs-indexed height comparison.
	bi, initialSync, isSynchronized, bestHeight, lastSync, startSync := is.GetSyncMetricsSnapshot()
	// Note: a cached BackendError is deliberately not forced to inSync=false here. That
	// force was sticky for up to a full resync period after the backend recovered (bi is
	// only refreshed at the end of a resync iteration) and disagreed with /api, which
	// re-queries live. A genuine backend outage freezes bi.Blocks and lastSync, so the
	// freshness check below degrades EVM chains to 0 on its own; a stalled backend is the
	// job of blockbook_tip_age_seconds and the backend-stuck rules, not this gauge.
	inSync := systemInfoInSync(isSynchronized, initialSync, syncChainType(chain), bestHeight,
		bi.Blocks, lastSync, startSync, time.Now().UTC(), syncBlockPeriod(chain, is))

	metrics.BlockbookBestHeight.Set(float64(bestHeight))
	if bi.Blocks > 0 {
		metrics.BackendBestHeight.Set(float64(bi.Blocks))
	}
	synchronized := 0.0
	if inSync {
		synchronized = 1
	}
	metrics.Synchronized.Set(synchronized)
	initial := 0.0
	if initialSync {
		initial = 1
	}
	metrics.InitialSync.Set(initial)
}

// GetSystemInfo returns information about system
func (w *Worker) GetSystemInfo(internal bool) (*SystemInfo, error) {
	start := time.Now().UTC()
	vi := common.GetVersionInfo()
	inSync, bestHeight, lastBlockTime, startSync := w.is.GetSyncState()
	blockPeriod := syncBlockPeriod(w.chain, w.is)
	inSyncMempool, lastMempoolTime, mempoolSize := w.is.GetMempoolSyncState()
	ci, err := w.chain.GetChainInfo()
	var backendError string
	if err != nil {
		glog.Error("GetChainInfo error ", err)
		// served verbatim on /api/ and /, and a dial error carries the full backend url
		backendError = common.RedactURLs(errors.Annotatef(err, "GetChainInfo").Error())
		ci = &bchain.ChainInfo{}
		// set not in sync in case of backend error
		inSync = false
		inSyncMempool = false
	} else {
		inSync = systemInfoInSync(inSync, w.is.GetInitialSync(), w.chainType, bestHeight, ci.Blocks, lastBlockTime, startSync, time.Now().UTC(), blockPeriod)
	}
	var columnStats []common.InternalStateColumn
	var internalDBSize int64
	if internal {
		columnStats = w.is.GetAllDBColumnStats()
		internalDBSize = w.is.DBSizeTotal()
	}
	var currentFiatRatesTime time.Time
	ct := w.fiatRates.GetCurrentTicker("", "")
	if ct != nil {
		currentFiatRatesTime = ct.Timestamp
	}
	blockbookInfo := &BlockbookInfo{
		Coin:                         w.is.Coin,
		Network:                      w.is.GetNetwork(),
		Host:                         w.is.Host,
		Version:                      vi.Version,
		GitCommit:                    vi.GitCommit,
		BuildTime:                    vi.BuildTime,
		SyncMode:                     w.is.SyncMode,
		InitialSync:                  w.is.GetInitialSync(),
		InSync:                       inSync,
		BestHeight:                   bestHeight,
		LastBlockTime:                lastBlockTime,
		InSyncMempool:                inSyncMempool,
		LastMempoolTime:              lastMempoolTime,
		MempoolSize:                  mempoolSize,
		Decimals:                     w.chainParser.AmountDecimals(),
		HasFiatRates:                 w.is.HasFiatRates,
		HasTokenFiatRates:            w.is.HasTokenFiatRates,
		CurrentFiatRatesTime:         nonZeroTime(currentFiatRatesTime),
		HistoricalFiatRatesTime:      nonZeroTime(w.is.HistoricalFiatRatesTime),
		HistoricalTokenFiatRatesTime: nonZeroTime(w.is.HistoricalTokenFiatRatesTime),
		SupportedStakingPools:        w.chain.EthereumTypeGetSupportedStakingPools(),
		DbSize:                       w.db.DatabaseSizeOnDisk(),
		DbSizeFromColumns:            internalDBSize,
		DbColumns:                    columnStats,
		About:                        Text.BlockbookAbout,
	}
	backendInfo := &common.BackendInfo{
		BackendError:     backendError,
		BestBlockHash:    ci.Bestblockhash,
		Blocks:           ci.Blocks,
		Chain:            ci.Chain,
		Difficulty:       ci.Difficulty,
		Headers:          ci.Headers,
		ProtocolVersion:  ci.ProtocolVersion,
		SizeOnDisk:       ci.SizeOnDisk,
		Subversion:       ci.Subversion,
		Timeoffset:       ci.Timeoffset,
		Version:          ci.Version,
		Warnings:         ci.Warnings,
		ConsensusVersion: ci.ConsensusVersion,
		Consensus:        ci.Consensus,
	}
	w.is.SetBackendInfo(backendInfo)
	glog.V(1).Info("GetSystemInfo, ", time.Since(start))
	return &SystemInfo{blockbookInfo, backendInfo}, nil
}

// GetMempool returns a page of mempool txids
func (w *Worker) GetMempool(page int, itemsOnPage int) (*MempoolTxids, error) {
	page--
	if page < 0 {
		page = 0
	}
	entries := w.mempool.GetAllEntries()
	pg, from, to, _ := computePaging(len(entries), page, itemsOnPage)
	r := &MempoolTxids{
		Paging:      pg,
		MempoolSize: len(entries),
	}
	r.Mempool = make([]MempoolTxid, to-from)
	for i := from; i < to; i++ {
		entry := &entries[i]
		r.Mempool[i-from] = MempoolTxid{
			Txid: entry.Txid,
			Time: int64(entry.Time),
		}
	}
	return r, nil
}

type bitcoinTypeEstimatedFee struct {
	timestamp int64
	fee       big.Int
	lock      sync.Mutex
}

const estimatedFeeCacheSize = 300

var estimatedFeeCache [estimatedFeeCacheSize]bitcoinTypeEstimatedFee
var estimatedFeeConservativeCache [estimatedFeeCacheSize]bitcoinTypeEstimatedFee

func (w *Worker) cachedEstimateFee(blocks int, conservative bool) (big.Int, error) {
	var s *bitcoinTypeEstimatedFee
	if conservative {
		s = &estimatedFeeConservativeCache[blocks]
	} else {
		s = &estimatedFeeCache[blocks]
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	// 10 seconds cache
	threshold := time.Now().Unix() - 10
	if s.timestamp >= threshold {
		return s.fee, nil
	}
	fee, err := w.chain.EstimateSmartFee(blocks, conservative)
	if err == nil {
		s.timestamp = time.Now().Unix()
		s.fee = fee
		// store metrics for the first 32 block estimates
		if blocks < 33 {
			w.metrics.EstimatedFee.With(common.Labels{
				"blocks":       strconv.Itoa(blocks),
				"conservative": strconv.FormatBool(conservative),
			}).Set(float64(fee.Int64()))
		}
	}
	return fee, err
}

// EstimateFee returns a fee estimation for given number of blocks
// it uses 10 second cache to reduce calls to the backend
func (w *Worker) EstimateFee(blocks int, conservative bool) (big.Int, error) {
	if blocks >= estimatedFeeCacheSize {
		return w.chain.EstimateSmartFee(blocks, conservative)
	}
	return w.cachedEstimateFee(blocks, conservative)
}

func getTronFeesSat(data json.RawMessage) (*big.Int, error) {
	var extra bchain.TronChainExtraData
	if err := json.Unmarshal(data, &extra); err != nil {
		return nil, err
	}
	fee := new(big.Int)
	if extra.TotalFee != "" {
		if _, ok := fee.SetString(extra.TotalFee, 10); !ok || fee.Sign() < 0 {
			return nil, errors.Errorf("invalid Tron totalFee %q", extra.TotalFee)
		}
	}
	return fee, nil
}
