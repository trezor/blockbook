package eth

import (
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
