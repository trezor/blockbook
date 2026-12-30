package btc

import (
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/juju/errors"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/common"
)

// feeHTTPClient bounds each poll, including reading the body. Every provider polls
// from a single goroutine, so a request that never finishes would stop all further
// polls; http.DefaultClient has no timeout.
var feeHTTPClient = &http.Client{Timeout: 5 * time.Second}

type alternativeFeeProviderFee struct {
	blocks   int
	feePerKB int
}

type alternativeFeeProvider struct {
	fees                           []alternativeFeeProviderFee
	lastSync                       time.Time
	chain                          bchain.BlockChain
	mux                            sync.Mutex
	fallbackFeePerKBIfNotAvailable int
	metrics                        *common.Metrics
	name                           string
}

func (p *alternativeFeeProvider) observeRequest(status string) {
	if p.metrics == nil || p.metrics.AlternativeFeeProviderRequests == nil {
		return
	}
	p.metrics.AlternativeFeeProviderRequests.With(common.Labels{"provider": p.name, "status": status}).Inc()
}

type alternativeFeeProviderInterface interface {
	compareToDefault()
	estimateFee(blocks int) (big.Int, error)
}

func (p *alternativeFeeProvider) compareToDefault() {
	output := ""
	for _, fee := range p.fees {
		conservative, err := p.chain.(*BitcoinRPC).blockchainEstimateSmartFee(fee.blocks, true)
		if err != nil {
			glog.Error(err)
			return
		}
		economical, err := p.chain.(*BitcoinRPC).blockchainEstimateSmartFee(fee.blocks, false)
		if err != nil {
			glog.Error(err)
			return
		}
		output += fmt.Sprintf("Blocks %d: alternative %d, conservative %s, economical %s\n", fee.blocks, fee.feePerKB, conservative.String(), economical.String())
	}
	glog.Info("alternativeFeeProviderCompareToDefault\n", output)
}

func (p *alternativeFeeProvider) estimateFee(blocks int) (big.Int, error) {
	var r big.Int
	p.mux.Lock()
	defer p.mux.Unlock()
	if len(p.fees) == 0 {
		return r, errors.New("alternativeFeeProvider: no fees")
	}
	if p.lastSync.Before(time.Now().Add(time.Duration(-10) * time.Minute)) {
		return r, errors.Errorf("alternativeFeeProvider: Missing recent value, last sync at %v", p.lastSync)
	}
	for i := range p.fees {
		if p.fees[i].blocks >= blocks {
			r = *big.NewInt(int64(p.fees[i].feePerKB))
			return r, nil
		}
	}

	if p.fallbackFeePerKBIfNotAvailable > 0 {
		r = *big.NewInt(int64(p.fallbackFeePerKBIfNotAvailable))
		return r, nil
	}

	// use the last value as fallback
	r = *big.NewInt(int64(p.fees[len(p.fees)-1].feePerKB))
	return r, nil
}
