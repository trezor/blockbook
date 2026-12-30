//go:build unittest

package btc

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/trezor/blockbook/common"
)

func stubFeeTransport(t *testing.T, rt roundTripFunc) {
	orig := feeHTTPClient.Transport
	feeHTTPClient.Transport = rt
	t.Cleanup(func() { feeHTTPClient.Transport = orig })
}

// stalledBody sends the start of a response and then blocks until the request is canceled.
type stalledBody struct {
	io.Reader
	req *http.Request
}

func (b *stalledBody) Read(p []byte) (int, error) {
	if n, err := b.Reader.Read(p); err == nil {
		return n, nil
	}
	<-b.req.Context().Done()
	return 0, b.req.Context().Err()
}

func (b *stalledBody) Close() error { return nil }

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func Test_alternativeFeeProvidersTimeout(t *testing.T) {
	const url = "http://fees.test/"
	const mempoolSpaceResponse = `{"fastestFee":41,"halfHourFee":39,"hourFee":36,"economyFee":36,"minimumFee":20}`

	providers := []struct {
		name     string
		response string
		// newSync returns a function doing one fetch and processing its result
		newSync func(base *alternativeFeeProvider) func() error
	}{
		{
			name:     "mempoolspaceprecise",
			response: mempoolSpaceResponse,
			newSync: func(base *alternativeFeeProvider) func() error {
				p := &mempoolSpacePreciseFeeProvider{alternativeFeeProvider: base, params: mempoolSpacePreciseFeeParams{URL: url}}
				return func() error {
					var data mempoolSpacePreciseFeeResult
					err := p.getData(&data)
					if err == nil {
						p.processData(&data)
					}
					return err
				}
			},
		},
		{
			name:     "mempoolspace",
			response: mempoolSpaceResponse,
			newSync: func(base *alternativeFeeProvider) func() error {
				p := &mempoolSpaceFeeProvider{alternativeFeeProvider: base, params: mempoolSpaceFeeParams{URL: url}}
				return func() error {
					var data mempoolSpaceFeeResult
					err := p.mempoolSpaceFeeGetData(&data)
					if err == nil {
						p.mempoolSpaceFeeProcessData(&data)
					}
					return err
				}
			},
		},
		{
			name:     "mempoolspaceblock",
			response: `[{"blockSize":1604493,"blockVSize":997944.75,"nTx":3350,"totalFees":8333539,"medianFee":3.0,"feeRange":[1,2,3,4,5,6,7]}]`,
			newSync: func(base *alternativeFeeProvider) func() error {
				p := &mempoolSpaceBlockFeeProvider{alternativeFeeProvider: base, params: mempoolSpaceBlockFeeParams{URL: url}}
				return func() error {
					var data []mempoolSpaceBlockFeeResult
					err := p.getData(&data)
					if err == nil {
						p.processData(&data)
					}
					return err
				}
			},
		},
		{
			name:     "whatthefee",
			response: `{"index":[3,6],"columns":["0.0500","0.5000","0.9500"],"data":[[60,280,440],[20,180,440]]}`,
			newSync: func(base *alternativeFeeProvider) func() error {
				p := &whatTheFeeProvider{alternativeFeeProvider: base, params: whatTheFeeParams{URL: url}}
				return func() error {
					var data whatTheFeeServiceResult
					err := p.whatTheFeeGetData(&data)
					if err == nil {
						p.whatTheFeeProcessData(&data)
					}
					return err
				}
			},
		},
	}

	stalls := []struct {
		name   string
		status string
		stall  func(r *http.Request) (*http.Response, error)
	}{
		{
			name:   "no response",
			status: "network_error",
			stall: func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			},
		},
		{
			name:   "stalled body",
			status: "decode_error",
			stall: func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       &stalledBody{Reader: strings.NewReader(`{"fast`), req: r},
				}, nil
			},
		},
	}

	for _, provider := range providers {
		for _, stall := range stalls {
			t.Run(provider.name+"/"+stall.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					stalled := true
					stubFeeTransport(t, func(r *http.Request) (*http.Response, error) {
						if stalled {
							return stall.stall(r)
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(provider.response)),
						}, nil
					})
					// unregistered collector: GetMetrics registers globally and would collide across tests
					requests := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_fee_requests"}, []string{"provider", "status"})
					base := &alternativeFeeProvider{
						name:    provider.name,
						metrics: &common.Metrics{AlternativeFeeProviderRequests: requests},
					}
					sync := provider.newSync(base)

					start := time.Now()
					if err := sync(); err == nil {
						t.Fatal("expected an error from an unresponsive server")
					}
					if elapsed := time.Since(start); elapsed != 5*time.Second {
						t.Errorf("request returned after %v, want 5s", elapsed)
					}
					if got := counterValue(t, requests.WithLabelValues(provider.name, stall.status)); got != 1 {
						t.Errorf("requests with status %s = %v, want 1", stall.status, got)
					}

					// the next poll succeeds once the server recovers
					stalled = false
					if err := sync(); err != nil {
						t.Fatalf("unexpected error after recovery: %v", err)
					}
					if len(base.fees) == 0 || base.lastSync.IsZero() {
						t.Error("fees were not refreshed after recovery")
					}
					if got := counterValue(t, requests.WithLabelValues(provider.name, "ok")); got != 1 {
						t.Errorf("requests with status ok = %v, want 1", got)
					}
				})
			})
		}
	}
}
