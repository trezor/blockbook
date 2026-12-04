//go:build unittest

package api

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/linxGnu/grocksdb"
	"github.com/trezor/blockbook/bchain/coins/eth"
	"github.com/trezor/blockbook/common"
	"github.com/trezor/blockbook/db"
	"github.com/trezor/blockbook/fiat"
)

func requireAPIError(t *testing.T, err error, wantPublic bool) *APIError {
	t.Helper()
	if err == nil {
		t.Fatal("expected API error, got nil")
	}
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("expected *APIError, got %T (%v)", err, err)
	}
	if apiErr.Public != wantPublic {
		t.Fatalf("unexpected API error visibility: got %v, want %v", apiErr.Public, wantPublic)
	}
	return apiErr
}

func TestNormalizeFiatCurrencies(t *testing.T) {
	got, err := normalizeFiatCurrencies([]string{" usd ", "", "USD", "eur", " Eur "})
	if err != nil {
		t.Fatalf("normalizeFiatCurrencies returned error: %v", err)
	}
	want := []string{"usd", "eur"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected normalized currencies: got %v, want %v", got, want)
	}
}

func TestNormalizeFiatCurrencies_LimitsCurrencyCount(t *testing.T) {
	currencies := make([]string, MaxFiatRatesCurrencies+1)
	for i := range currencies {
		currencies[i] = fmt.Sprintf("c%03d", i)
	}
	_, err := normalizeFiatCurrencies(currencies)
	apiErr := requireAPIError(t, err, true)
	want := fmt.Sprintf("too many currencies, max %d", MaxFiatRatesCurrencies)
	if apiErr.Text != want {
		t.Fatalf("unexpected error text: got %q, want %q", apiErr.Text, want)
	}
}

func TestNormalizeFiatCurrencies_DeduplicatesWithinLimit(t *testing.T) {
	currencies := make([]string, MaxFiatRatesCurrencies)
	for i := range currencies {
		currencies[i] = "USD"
	}
	got, err := normalizeFiatCurrencies(currencies)
	if err != nil {
		t.Fatalf("normalizeFiatCurrencies returned error: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"usd"}) {
		t.Fatalf("unexpected normalized currencies: got %v", got)
	}
}

func TestNormalizeFiatCurrencies_LimitAppliesToRawInputLength(t *testing.T) {
	// The count cap bounds the raw input length, so even a list that would
	// deduplicate to a single entry is rejected when it is too long.
	currencies := make([]string, MaxFiatRatesCurrencies+1)
	for i := range currencies {
		currencies[i] = "USD"
	}
	_, err := normalizeFiatCurrencies(currencies)
	apiErr := requireAPIError(t, err, true)
	want := fmt.Sprintf("too many currencies, max %d", MaxFiatRatesCurrencies)
	if apiErr.Text != want {
		t.Fatalf("unexpected error text: got %q, want %q", apiErr.Text, want)
	}
}

func TestNormalizeFiatCurrencies_RejectsLongCode(t *testing.T) {
	_, err := normalizeFiatCurrencies([]string{strings.Repeat("a", MaxFiatRatesCurrencyCodeLength+1)})
	apiErr := requireAPIError(t, err, true)
	want := fmt.Sprintf("currency code too long, max %d", MaxFiatRatesCurrencyCodeLength)
	if apiErr.Text != want {
		t.Fatalf("unexpected error text: got %q, want %q", apiErr.Text, want)
	}
}

func TestMakeErrorRates(t *testing.T) {
	got := makeErrorRates([]string{"USD", "eur", "Usd"})
	want := map[string]float32{
		"usd": -1,
		"eur": -1,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected error rates: got %v, want %v", got, want)
	}
}

func TestGetFiatRatesResult_NonTokenSelectedCurrencies(t *testing.T) {
	w := &Worker{}
	ticker := &common.CurrencyRatesTicker{
		Timestamp: time.Unix(1700000000, 0),
		Rates: map[string]float32{
			"usd": 1.23,
			"eur": 0.99,
		},
	}

	got, err := w.getFiatRatesResult([]string{"usd", "gbp"}, ticker, "")
	if err != nil {
		t.Fatalf("getFiatRatesResult returned error: %v", err)
	}

	want := &FiatTicker{
		Timestamp: ticker.Timestamp.UTC().Unix(),
		Rates: map[string]float32{
			"usd": 1.23,
			"gbp": -1,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected fiat ticker: got %+v, want %+v", got, want)
	}
}

func TestGetFiatRatesResult_NonTokenAllCurrenciesReturnsCopy(t *testing.T) {
	w := &Worker{}
	ticker := &common.CurrencyRatesTicker{
		Timestamp: time.Unix(1700000001, 0),
		Rates: map[string]float32{
			"usd": 1.5,
			"eur": 1.2,
		},
	}

	got, err := w.getFiatRatesResult(nil, ticker, "")
	if err != nil {
		t.Fatalf("getFiatRatesResult returned error: %v", err)
	}
	if !reflect.DeepEqual(got.Rates, ticker.Rates) {
		t.Fatalf("unexpected all-rates result: got %v, want %v", got.Rates, ticker.Rates)
	}

	got.Rates["usd"] = 999
	if ticker.Rates["usd"] == 999 {
		t.Fatalf("ticker rates were modified through result map")
	}
}

func TestGetFiatRatesResult_TokenRates(t *testing.T) {
	w := &Worker{}
	ticker := &common.CurrencyRatesTicker{
		Timestamp: time.Unix(1700000002, 0),
		Rates: map[string]float32{
			"usd": 2,
			"eur": 3,
		},
		TokenRates: map[string]float32{
			"0xtoken": 4,
		},
	}

	got, err := w.getFiatRatesResult([]string{"usd", "eur", "jpy"}, ticker, "0xToken")
	if err != nil {
		t.Fatalf("getFiatRatesResult returned error: %v", err)
	}
	want := map[string]float32{
		"usd": 8,
		"eur": 12,
		"jpy": -1,
	}
	if !reflect.DeepEqual(got.Rates, want) {
		t.Fatalf("unexpected token rates: got %v, want %v", got.Rates, want)
	}
}

func TestGetCurrentFiatRates_UsesGetterAndCurrencyFilter(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getCurrentTicker
	defer func() {
		getCurrentTicker = originalGetter
	}()

	ticker := &common.CurrencyRatesTicker{
		Timestamp: time.Unix(1700000003, 0),
		Rates:     map[string]float32{"usd": 1.01},
	}
	calls := 0
	gotVsCurrency := ""
	gotToken := ""
	getCurrentTicker = func(_ *fiat.FiatRates, vsCurrency string, token string) *common.CurrencyRatesTicker {
		calls++
		gotVsCurrency = vsCurrency
		gotToken = token
		return ticker
	}

	got, err := w.GetCurrentFiatRates([]string{"", "USD"}, "")
	if err != nil {
		t.Fatalf("GetCurrentFiatRates returned error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected one ticker call, got %d", calls)
	}
	if gotVsCurrency != "usd" {
		t.Fatalf("unexpected vsCurrency: got %q, want %q", gotVsCurrency, "usd")
	}
	if gotToken != "" {
		t.Fatalf("unexpected token: got %q, want empty", gotToken)
	}
	wantRates := map[string]float32{"usd": 1.01}
	if !reflect.DeepEqual(got.Rates, wantRates) {
		t.Fatalf("unexpected rates: got %v, want %v", got.Rates, wantRates)
	}
}

func TestGetCurrentFiatRates_TokenWithoutTickerReturnsPublicError(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getCurrentTicker
	defer func() {
		getCurrentTicker = originalGetter
	}()

	getCurrentTicker = func(_ *fiat.FiatRates, _, _ string) *common.CurrencyRatesTicker {
		return nil
	}

	_, err := w.GetCurrentFiatRates(nil, "0xtoken")
	apiErr := requireAPIError(t, err, true)
	if apiErr.Text != "No tickers found!" {
		t.Fatalf("unexpected error text: got %q", apiErr.Text)
	}
}

// currency missing from the current ticker -> not found, db history is the fallback only without a current ticker
func TestGetCurrentFiatRates_DBFallbackOnlyWithoutCurrentTicker(t *testing.T) {
	d, err := db.NewRocksDB(t.TempDir(), 100000, -1, eth.NewEthereumParser(1, true), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	wb := grocksdb.NewWriteBatch()
	defer wb.Destroy()
	stored := &common.CurrencyRatesTicker{
		Timestamp: time.Unix(1700000000, 0).UTC(),
		Rates:     map[string]float32{"usd": 1.01, "vef": 187.09},
	}
	if err := d.FiatRatesStoreTicker(wb, stored); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteBatch(wb); err != nil {
		t.Fatal(err)
	}

	var current *common.CurrencyRatesTicker
	originalGetter := getCurrentTicker
	defer func() {
		getCurrentTicker = originalGetter
	}()
	getCurrentTicker = func(_ *fiat.FiatRates, vsCurrency string, token string) *common.CurrencyRatesTicker {
		if current != nil && common.IsSuitableTicker(current, vsCurrency, token) {
			return current
		}
		return nil
	}
	w := &Worker{db: d, fiatRates: &fiat.FiatRates{}}

	got, err := w.GetCurrentFiatRates([]string{"vef"}, "")
	if err != nil {
		t.Fatalf("GetCurrentFiatRates without current ticker returned error: %v", err)
	}
	if want := map[string]float32{"vef": 187.09}; !reflect.DeepEqual(got.Rates, want) {
		t.Fatalf("unexpected rates from db: got %v, want %v", got.Rates, want)
	}

	current = &common.CurrencyRatesTicker{
		Timestamp: time.Unix(1700000300, 0),
		Rates:     map[string]float32{"usd": 1.02},
	}
	for _, currency := range []string{"vef", "zzz"} {
		_, err = w.GetCurrentFiatRates([]string{currency}, "")
		apiErr := requireAPIError(t, err, true)
		if apiErr.Text != "No tickers found!" {
			t.Fatalf("%s: unexpected error text: got %q", currency, apiErr.Text)
		}
	}
}

func TestGetFiatRatesForTimestamps_EmptyInput(t *testing.T) {
	w := &Worker{}
	_, err := w.GetFiatRatesForTimestamps(nil, []string{"usd"}, "")
	apiErr := requireAPIError(t, err, true)
	if apiErr.Text != "No timestamps provided" {
		t.Fatalf("unexpected error text: got %q", apiErr.Text)
	}
}

func TestGetFiatRatesForTimestamps_LimitsInput(t *testing.T) {
	w := &Worker{}
	timestamps := make([]int64, MaxFiatRatesTimestamps+1)
	_, err := w.GetFiatRatesForTimestamps(timestamps, []string{"usd"}, "")
	apiErr := requireAPIError(t, err, true)
	want := fmt.Sprintf("too many timestamps, max %d", MaxFiatRatesTimestamps)
	if apiErr.Text != want {
		t.Fatalf("unexpected error text: got %q, want %q", apiErr.Text, want)
	}
}

func TestGetFiatRatesForTimestamps_LimitsCurrenciesBeforeLookup(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getTickersForTimestamps
	defer func() {
		getTickersForTimestamps = originalGetter
	}()

	calls := 0
	getTickersForTimestamps = func(_ *fiat.FiatRates, _ []int64, _, _ string) (*[]*common.CurrencyRatesTicker, error) {
		calls++
		tickers := []*common.CurrencyRatesTicker{}
		return &tickers, nil
	}

	currencies := make([]string, MaxFiatRatesCurrencies+1)
	for i := range currencies {
		currencies[i] = fmt.Sprintf("c%03d", i)
	}
	_, err := w.GetFiatRatesForTimestamps([]int64{1}, currencies, "")
	apiErr := requireAPIError(t, err, true)
	want := fmt.Sprintf("too many currencies, max %d", MaxFiatRatesCurrencies)
	if apiErr.Text != want {
		t.Fatalf("unexpected error text: got %q, want %q", apiErr.Text, want)
	}
	if calls != 0 {
		t.Fatalf("expected ticker lookup not to be called, got %d calls", calls)
	}
}

func TestGetFiatRatesForTimestamps_RejectsLongCurrencyBeforeLookup(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getTickersForTimestamps
	defer func() {
		getTickersForTimestamps = originalGetter
	}()

	calls := 0
	getTickersForTimestamps = func(_ *fiat.FiatRates, _ []int64, _, _ string) (*[]*common.CurrencyRatesTicker, error) {
		calls++
		tickers := []*common.CurrencyRatesTicker{}
		return &tickers, nil
	}

	_, err := w.GetFiatRatesForTimestamps([]int64{1}, []string{strings.Repeat("a", MaxFiatRatesCurrencyCodeLength+1)}, "")
	apiErr := requireAPIError(t, err, true)
	want := fmt.Sprintf("currency code too long, max %d", MaxFiatRatesCurrencyCodeLength)
	if apiErr.Text != want {
		t.Fatalf("unexpected error text: got %q, want %q", apiErr.Text, want)
	}
	if calls != 0 {
		t.Fatalf("expected ticker lookup not to be called, got %d calls", calls)
	}
}

func TestGetFiatRatesForTimestamps_LenMismatchReturnsNonPublicError(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getTickersForTimestamps
	defer func() {
		getTickersForTimestamps = originalGetter
	}()

	getTickersForTimestamps = func(_ *fiat.FiatRates, _ []int64, _, _ string) (*[]*common.CurrencyRatesTicker, error) {
		tickers := []*common.CurrencyRatesTicker{
			{Timestamp: time.Unix(1700000004, 0), Rates: map[string]float32{"usd": 1}},
		}
		return &tickers, nil
	}

	_, err := w.GetFiatRatesForTimestamps([]int64{1, 2}, []string{"usd"}, "")
	apiErr := requireAPIError(t, err, false)
	if apiErr.Text != "No tickers found" {
		t.Fatalf("unexpected error text: got %q", apiErr.Text)
	}
}

func TestGetFiatRatesForTimestamps_NilTickerEntryFallsBackToErrorRates(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getTickersForTimestamps
	defer func() {
		getTickersForTimestamps = originalGetter
	}()

	getTickersForTimestamps = func(_ *fiat.FiatRates, timestamps []int64, vsCurrency, token string) (*[]*common.CurrencyRatesTicker, error) {
		if !reflect.DeepEqual(timestamps, []int64{100, 200}) {
			t.Fatalf("unexpected timestamps: got %v", timestamps)
		}
		if vsCurrency != "" || token != "" {
			t.Fatalf("unexpected lookup args: vsCurrency=%q token=%q", vsCurrency, token)
		}
		tickers := []*common.CurrencyRatesTicker{
			{Timestamp: time.Unix(1700000005, 0), Rates: map[string]float32{"usd": 1.5}},
			nil,
		}
		return &tickers, nil
	}

	got, err := w.GetFiatRatesForTimestamps([]int64{100, 200}, []string{"USD", "EUR"}, "")
	if err != nil {
		t.Fatalf("GetFiatRatesForTimestamps returned error: %v", err)
	}
	if len(got.Tickers) != 2 {
		t.Fatalf("unexpected ticker count: got %d, want 2", len(got.Tickers))
	}
	if !reflect.DeepEqual(got.Tickers[0].Rates, map[string]float32{"usd": 1.5, "eur": -1}) {
		t.Fatalf("unexpected first ticker rates: %v", got.Tickers[0].Rates)
	}
	if got.Tickers[1].Timestamp != 200 {
		t.Fatalf("unexpected fallback timestamp: got %d, want 200", got.Tickers[1].Timestamp)
	}
	if !reflect.DeepEqual(got.Tickers[1].Rates, map[string]float32{"usd": -1, "eur": -1}) {
		t.Fatalf("unexpected fallback rates: %v", got.Tickers[1].Rates)
	}
}

func TestGetAvailableVsCurrencies_SortedAndDeterministic(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getTickersForTimestamps
	defer func() {
		getTickersForTimestamps = originalGetter
	}()

	getTickersForTimestamps = func(_ *fiat.FiatRates, timestamps []int64, vsCurrency, token string) (*[]*common.CurrencyRatesTicker, error) {
		if !reflect.DeepEqual(timestamps, []int64{123}) {
			t.Fatalf("unexpected timestamps: got %v", timestamps)
		}
		if vsCurrency != "" || token != "0xtoken" {
			t.Fatalf("unexpected lookup args: vsCurrency=%q token=%q", vsCurrency, token)
		}
		tickers := []*common.CurrencyRatesTicker{
			{
				Timestamp: time.Unix(1700000006, 0),
				Rates: map[string]float32{
					"usd": 1,
					"cad": 2,
					"eur": 3,
				},
			},
		}
		return &tickers, nil
	}

	got, err := w.GetAvailableVsCurrencies(123, "0xtoken")
	if err != nil {
		t.Fatalf("GetAvailableVsCurrencies returned error: %v", err)
	}
	if !reflect.DeepEqual(got.Tickers, []string{"cad", "eur", "usd"}) {
		t.Fatalf("unexpected sorted tickers: got %v", got.Tickers)
	}
	if got.Timestamp != 1700000006 {
		t.Fatalf("unexpected timestamp: got %d", got.Timestamp)
	}
}

func TestGetAvailableVsCurrencies_PropagatesProviderErrorAsNonPublic(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getTickersForTimestamps
	defer func() {
		getTickersForTimestamps = originalGetter
	}()

	getTickersForTimestamps = func(_ *fiat.FiatRates, _ []int64, _, _ string) (*[]*common.CurrencyRatesTicker, error) {
		return nil, fiatRatesTestError("provider failure")
	}

	_, err := w.GetAvailableVsCurrencies(123, "")
	apiErr := requireAPIError(t, err, false)
	if !strings.Contains(apiErr.Text, "provider failure") {
		t.Fatalf("unexpected error text: got %q", apiErr.Text)
	}
}

func TestGetAvailableVsCurrencies_NilFirstTickerReturnsPublicError(t *testing.T) {
	w := &Worker{fiatRates: &fiat.FiatRates{}}
	originalGetter := getTickersForTimestamps
	defer func() {
		getTickersForTimestamps = originalGetter
	}()

	getTickersForTimestamps = func(_ *fiat.FiatRates, _ []int64, _, _ string) (*[]*common.CurrencyRatesTicker, error) {
		tickers := []*common.CurrencyRatesTicker{nil}
		return &tickers, nil
	}

	_, err := w.GetAvailableVsCurrencies(123, "0xtoken")
	apiErr := requireAPIError(t, err, true)
	if apiErr.Text != "No tickers found" {
		t.Fatalf("unexpected error text: got %q", apiErr.Text)
	}
}

type fiatRatesTestError string

func (e fiatRatesTestError) Error() string {
	return string(e)
}
