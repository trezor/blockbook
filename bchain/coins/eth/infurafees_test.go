package eth

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juju/errors"
	"github.com/trezor/blockbook/bchain"
)

func TestFeeStaleDurationDefaultsToTenMinutes(t *testing.T) {
	got := feeStaleDuration(10, 0)
	want := 10 * time.Minute
	if got != want {
		t.Fatalf("feeStaleDuration(10, 0) = %s, want %s", got, want)
	}
}

func TestFeeStaleDurationHonorsConfig(t *testing.T) {
	got := feeStaleDuration(10, 90)
	want := 90 * time.Second
	if got != want {
		t.Fatalf("feeStaleDuration(10, 90) = %s, want %s", got, want)
	}
}

func TestFeeStaleDurationClampsToPeriod(t *testing.T) {
	got := feeStaleDuration(60, 30)
	want := 60 * time.Second
	if got != want {
		t.Fatalf("feeStaleDuration(60, 30) = %s, want %s (must not be shorter than the poll period)", got, want)
	}
}

func TestInfuraFeeProviderUsesCachedFeesDuringStaleWindow(t *testing.T) {
	provider := &infuraFeeProvider{
		alternativeFeeProvider: &alternativeFeeProvider{
			ttl:               10 * time.Second,
			staleSyncDuration: feeStaleDuration(10, 0),
			fetch: func() (*bchain.Eip1559Fees, error) {
				return nil, errors.New("provider down")
			},
		},
	}

	provider.eip1559Fees = infuraFeesFromData(&infuraFeesResult{
		BaseFee: "10",
		Low: infuraFeeResult{
			MaxPriorityFeePerGas: "1",
			MaxFeePerGas:         "11",
		},
		Medium: infuraFeeResult{
			MaxPriorityFeePerGas: "2",
			MaxFeePerGas:         "12",
		},
		High: infuraFeeResult{
			MaxPriorityFeePerGas: "3",
			MaxFeePerGas:         "13",
		},
	})

	provider.mux.Lock()
	provider.lastSync = time.Now().Add(-9 * time.Minute)
	provider.mux.Unlock()

	fees, err := provider.GetEip1559Fees()
	if err != nil {
		t.Fatalf("GetEip1559Fees() error = %v", err)
	}
	if fees == nil {
		t.Fatal("GetEip1559Fees() returned nil fees inside stale window")
	}

	provider.mux.Lock()
	provider.lastSync = time.Now().Add(-11 * time.Minute)
	provider.mux.Unlock()

	fees, err = provider.GetEip1559Fees()
	if err != nil {
		t.Fatalf("GetEip1559Fees() error = %v", err)
	}
	if fees != nil {
		t.Fatal("GetEip1559Fees() returned fees after stale window")
	}
}

func TestProviderFeeConversionRejectsInvalidValues(t *testing.T) {
	for _, s := range []string{"-5", "NaN", "Inf", "9999999999", "x"} {
		if got := bigIntFromFloatString(s); got != nil {
			t.Errorf("bigIntFromFloatString(%q) = %s, want nil", s, got)
		}
	}
	if got := bigIntFromFloatString("2.5"); got == nil || got.Int64() != 2500000000 {
		t.Errorf(`bigIntFromFloatString("2.5") = %v, want 2500000000`, got)
	}
	for _, s := range []string{"-123", "not-a-number", ""} {
		if got := bigIntFromString(s); got != nil {
			t.Errorf("bigIntFromString(%q) = %s, want nil", s, got)
		}
	}
	if got := bigIntFromString("2500000000"); got == nil || got.Int64() != 2500000000 {
		t.Errorf(`bigIntFromString("2500000000") = %v, want 2500000000`, got)
	}
}

func TestValidEip1559Fees(t *testing.T) {
	data := func(maxFee string) *infuraFeesResult {
		tier := infuraFeeResult{MaxFeePerGas: maxFee, MaxPriorityFeePerGas: "1"}
		return &infuraFeesResult{BaseFee: "10", Low: tier, Medium: tier, High: tier}
	}
	if !validEip1559Fees(infuraFeesFromData(data("12"))) {
		t.Error("valid snapshot rejected")
	}
	// negative, overflowing, unparsable and below-tip max fees
	for _, maxFee := range []string{"-5", "9999999999", "", "0.5"} {
		if validEip1559Fees(infuraFeesFromData(data(maxFee))) {
			t.Errorf("snapshot with maxFeePerGas %q accepted", maxFee)
		}
	}
}

// TestProviderFetchFeesValidatesSnapshot runs real-shaped provider replies through fetchFees:
// good ones must pass the validation (no false rejects), bad ones must not be returned for caching.
func TestProviderFetchFeesValidatesSnapshot(t *testing.T) {
	infura := &infuraFeeProvider{alternativeFeeProvider: &alternativeFeeProvider{}, params: feeProviderParams{URL: "http://fees.test/"}}
	oneInch := &oneInchFeeProvider{alternativeFeeProvider: &alternativeFeeProvider{}, params: feeProviderParams{URL: "http://fees.test/"}}
	infuraFetch, oneInchFetch := infura.fetchFees, oneInch.fetchFees

	tests := []struct {
		name    string
		fetch   func() (*bchain.Eip1559Fees, error)
		reply   string
		wantErr bool
		// expected low tier maxFeePerGas in Wei, for valid replies
		wantLowMaxFee string
	}{
		{"infura mainnet", infuraFetch, `{
			"low": {"suggestedMaxPriorityFeePerGas": "0.01128", "suggestedMaxFeePerGas": "9.919888552"},
			"medium": {"suggestedMaxPriorityFeePerGas": "1.148315423", "suggestedMaxFeePerGas": "15.317625653"},
			"high": {"suggestedMaxPriorityFeePerGas": "2", "suggestedMaxFeePerGas": "24.78979967"},
			"estimatedBaseFee": "9.908608552",
			"latestPriorityFeeRange": ["0.05", "4"]}`, false, "9919888552"},
		{"infura L2 zero tip and sub-Gwei base fee", infuraFetch, `{
			"low": {"suggestedMaxPriorityFeePerGas": "0", "suggestedMaxFeePerGas": "0.000001"},
			"medium": {"suggestedMaxPriorityFeePerGas": "0", "suggestedMaxFeePerGas": "0.000002"},
			"high": {"suggestedMaxPriorityFeePerGas": "0.000001", "suggestedMaxFeePerGas": "0.000003"},
			"estimatedBaseFee": "0.000001"}`, false, "1000"},
		{"infura negative max fee", infuraFetch, `{
			"low": {"suggestedMaxPriorityFeePerGas": "1", "suggestedMaxFeePerGas": "11"},
			"medium": {"suggestedMaxPriorityFeePerGas": "2", "suggestedMaxFeePerGas": "-5"},
			"high": {"suggestedMaxPriorityFeePerGas": "3", "suggestedMaxFeePerGas": "13"},
			"estimatedBaseFee": "10"}`, true, ""},
		{"infura missing tier", infuraFetch, `{
			"low": {"suggestedMaxPriorityFeePerGas": "1", "suggestedMaxFeePerGas": "11"},
			"estimatedBaseFee": "10"}`, true, ""},
		// 1inch medium is served as the low tier
		{"1inch mainnet", oneInchFetch, `{
			"baseFee": "12456587953",
			"low": {"maxPriorityFeePerGas": "1000000", "maxFeePerGas": "14948905543"},
			"medium": {"maxPriorityFeePerGas": "2000000", "maxFeePerGas": "14949905543"},
			"high": {"maxPriorityFeePerGas": "5000000", "maxFeePerGas": "14952905543"},
			"instant": {"maxPriorityFeePerGas": "10000000", "maxFeePerGas": "29905811086"}}`, false, "14949905543"},
		{"1inch unparsable instant tier", oneInchFetch, `{
			"baseFee": "12456587953",
			"medium": {"maxPriorityFeePerGas": "2000000", "maxFeePerGas": "14949905543"},
			"high": {"maxPriorityFeePerGas": "5000000", "maxFeePerGas": "14952905543"},
			"instant": {"maxPriorityFeePerGas": "10000000", "maxFeePerGas": "abc"}}`, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubFeeTransport(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tt.reply))}, nil
			})
			fees, err := tt.fetch()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got fees %+v", fees)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := fees.Low.MaxFeePerGas.String(); got != tt.wantLowMaxFee {
				t.Errorf("low maxFeePerGas = %s, want %s", got, tt.wantLowMaxFee)
			}
		})
	}
}
