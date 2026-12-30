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

// feeProviderHTTPClient bounds each poll, so a blackholed provider (e.g. an IP ban
// dropping SYNs) cannot stall the poll loop for the OS connect timeout.
var feeProviderHTTPClient = &http.Client{Timeout: 10 * time.Second}

// maxPollBackoff stays below estimateFee's 10 min staleness limit,
// so the first poll after an outage still lands before the fees expire.
const maxPollBackoff = 5 * time.Minute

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

// pollLoop calls poll forever, backing off exponentially on consecutive failures
// so that a rate-limiting provider (429) is not hammered into banning us.
func (p *alternativeFeeProvider) pollLoop(period time.Duration, poll func() bool) {
	failures, counter := 0, 0
	for {
		if poll() {
			if counter%60 == 0 {
				p.compareToDefault()
			}
			counter++
			failures = 0
		} else {
			failures++
		}
		time.Sleep(nextPollDelay(period, failures))
	}
}

// nextPollDelay doubles period per consecutive failure, capped at maxPollBackoff (or period if longer).
func nextPollDelay(period time.Duration, failures int) time.Duration {
	limit := max(maxPollBackoff, period)
	delay := period
	for i := 0; i < failures && delay < limit; i++ {
		delay *= 2
	}
	return min(delay, limit)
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
