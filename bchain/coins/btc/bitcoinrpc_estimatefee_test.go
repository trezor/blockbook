package btc

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/trezor/blockbook/bchain"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newLegacyFeeRPC wires a BitcoinRPC to an in-process backend (no listening socket)
// configured like dogecoind: only the legacy estimatefee is available.
func newLegacyFeeRPC(backend func(body string) string) *BitcoinRPC {
	cfg := &Configuration{SupportsEstimateFee: true}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(backend(string(body)))),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	})
	return &BitcoinRPC{
		BaseChain:    &bchain.BaseChain{Parser: NewBitcoinParser(GetChainParams("main"), cfg)},
		client:       http.Client{Transport: transport},
		rpcURL:       "http://backend",
		ChainConfig:  cfg,
		RPCMarshaler: JSONMarshalerV1{},
	}
}

// Replies are what dogecoind 1.14.9 returned live on 2026-09-10.
func fakeLegacyEstimateFee(requests *[]string) func(string) string {
	return func(body string) string {
		*requests = append(*requests, body)
		switch body {
		case `{"method":"estimatefee","params":[1]}`:
			return `{"result":-1,"error":null,"id":1}`
		case `{"method":"estimatefee","params":[2]}`:
			return `{"result":0.50427075,"error":null,"id":1}`
		case `{"method":"estimatefee","params":[8]}`:
			return `{"result":0.01002515,"error":null,"id":1}`
		default:
			return `{"result":-1,"error":null,"id":1}`
		}
	}
}

func TestEstimateFeeLegacyRemapsOneBlock(t *testing.T) {
	var requests []string
	b := newLegacyFeeRPC(fakeLegacyEstimateFee(&requests))

	tests := []struct {
		name    string
		call    func() (fee string, err error)
		wantReq string
		want    string
	}{
		{"EstimateFee(1) asks for 2", func() (string, error) { f, e := b.EstimateFee(1); return f.String(), e },
			`{"method":"estimatefee","params":[2]}`, "50427075"},
		{"EstimateSmartFee(1) falls back to estimatefee 2", func() (string, error) { f, e := b.EstimateSmartFee(1, true); return f.String(), e },
			`{"method":"estimatefee","params":[2]}`, "50427075"},
		{"other targets pass through", func() (string, error) { f, e := b.EstimateFee(8); return f.String(), e },
			`{"method":"estimatefee","params":[8]}`, "1002515"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests = requests[:0]
			fee, err := tt.call()
			if err != nil {
				t.Fatal(err)
			}
			if fee != tt.want {
				t.Errorf("fee = %s, want %s", fee, tt.want)
			}
			if len(requests) != 1 || requests[0] != tt.wantReq {
				t.Errorf("requests = %q, want [%s]", requests, tt.wantReq)
			}
		})
	}
}

func TestEstimateFeeLegacyNegativeIsError(t *testing.T) {
	var requests []string
	b := newLegacyFeeRPC(fakeLegacyEstimateFee(&requests))

	if fee, err := b.EstimateFee(1008); !errors.Is(err, bchain.ErrNoFeeEstimate) {
		t.Errorf("expected ErrNoFeeEstimate for result -1, got fee %s, err %v", fee.String(), err)
	}
	if _, err := b.LongTermFeeRate(); err == nil {
		t.Error("expected error for result -1 from LongTermFeeRate")
	}
}

// A node without an estimate omits feerate (modern Core) or returns -1 (older forks);
// neither may reach clients as a fee.
func TestEstimateSmartFeeNoEstimateIsError(t *testing.T) {
	reply := ""
	b := newLegacyFeeRPC(func(string) string { return reply })
	b.ChainConfig.SupportsEstimateFee = false
	b.ChainConfig.SupportsEstimateSmartFee = true

	for _, reply = range []string{
		`{"result":{"errors":["Insufficient data or no feerate found"],"blocks":2},"error":null,"id":1}`,
		`{"result":{"feerate":-1,"blocks":2},"error":null,"id":1}`,
		`{"result":{"feerate":0,"blocks":2},"error":null,"id":1}`,
	} {
		if fee, err := b.EstimateSmartFee(2, true); !errors.Is(err, bchain.ErrNoFeeEstimate) {
			t.Errorf("%s: expected ErrNoFeeEstimate, got fee %s, err %v", reply, fee.String(), err)
		}
		if _, err := b.LongTermFeeRate(); err == nil {
			t.Errorf("%s: expected error from LongTermFeeRate", reply)
		}
	}
	reply = `{"result":{"feerate":0.00001234,"blocks":2},"error":null,"id":1}`
	fee, err := b.EstimateSmartFee(2, true)
	if err != nil || fee.String() != "1234" {
		t.Errorf("fee = %s, %v; want 1234, nil", fee.String(), err)
	}
}
