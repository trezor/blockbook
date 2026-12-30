package fiat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/linxGnu/grocksdb"
	"github.com/trezor/blockbook/common"
	"github.com/trezor/blockbook/db"
)

const (
	DefaultHTTPTimeout                = 15 * time.Second
	DefaultThrottleDelayMs            = 100
	coingeckoHistoryDaysLimit         = 365
	coingeckoKeylessRequestsPerMinute = 10
	coingeckoRangeHistorical          = "historical"
	coingeckoRangeTip                 = "tip"
	coingeckoRangeCapped              = "capped"
	coingeckoRangeBackfill            = "backfill"
	// coingeckoTipWindowDays is the daily-series gap (in days) treated as the "tip" range --
	// yesterday's just-closed daily candle. Like every other daily/historical range it is fetched
	// from the CDN when one is configured (see sourceURLForRange); only the live current price and
	// the high-granularity charts stay on the rate-limited Free/Pro tip endpoint.
	coingeckoTipWindowDays   = 1
	coingeckoBootstrapURL    = "https://cdn.trezor.io/dynamic/coingecko/api/v3"
	coingeckoProURL          = "https://pro-api.coingecko.com/api/v3"
	coingeckoFreeURL         = "https://api.coingecko.com/api/v3"
	coingeckoPlanFree        = "free"
	coingeckoPlanPro         = "pro"
	coingeckoAPIKeyEnv       = "COINGECKO_API_KEY"
	coingeckoAPIKeyEnvSuffix = "_" + coingeckoAPIKeyEnv
)

// Phase labels for the fiat-rate fetch metrics (fiat_rates_fetched_units_total,
// fiat_rates_fetched_tokens_total, fiat_rates_unable_total).
const (
	fiatPhaseTip       = "tip"       // daily-series tip, gap == 1 day (yesterday's close); CDN when configured
	fiatPhaseBackfill  = "backfill"  // gap > 1 day or first-seen series, via CDN
	fiatPhaseBootstrap = "bootstrap" // full-history population, via CDN
	fiatPhaseReconcile = "reconcile" // startup self-healing pass, via CDN
)

// Reason labels for fiat_rates_unable_total.
const (
	fiatUnableGapTooLarge     = "gap_too_large"    // series stale >= reconcile guard, probable bug
	fiatUnableFetchFailed     = "fetch_failed"     // HTTP/parse error fetching the range
	fiatUnableProviderBan     = "provider_banned"  // Cloudflare 1015 IP ban
	fiatUnableNoBaseTicker    = "no_base_ticker"   // token day without an existing base-currency ticker
	fiatUnableBudgetExhausted = "budget_exhausted" // reconcile wall-clock budget elapsed before completion
)

// used when retry-after header is missing
var coingeckoThrottleBackoff = time.Minute

var coingeckoLowPriorityPollInterval = time.Second

// reqPriority determines which requests reclaim request slots first while a
// shared throttle window (429) is open.
type reqPriority int

const (
	priorityHigh reqPriority = iota // current tickers + high-granularity fetches
	priorityLow                     // historical (daily) ticker updates
)

var errCoingeckoHistoricalTokenUpdateInProgress = errors.New("coingecko historical token update already in progress")

// errCoingeckoIncompleteTokenRates marks a current ticker whose native rates are complete but
// some token rates are missing, so the caller can still publish it.
var errCoingeckoIncompleteTokenRates = errors.New("coingecko current token rates incomplete")

// coingeckoMaxQueryLen is the longest query string api.coingecko.com accepts: since 2026-09-29 its
// CloudFront edge answers 403 "Request blocked" to longer ones. coingeckoQueryLenMargin keeps
// token batches clear of it in case the limit tightens.
const (
	coingeckoMaxQueryLen    = 2048
	coingeckoQueryLenMargin = 100
)

// Coingecko is a structure that implements RatesDownloaderInterface
type Coingecko struct {
	tipURL                   string
	bootstrapURL             string
	apiKey                   string
	coin                     string
	platformIdentifier       string
	platformVsCurrency       string
	allowedVsCurrencies      map[string]struct{}
	httpTimeout              time.Duration
	timeFormat               string
	httpClient               *http.Client
	db                       *db.RocksDB
	updatingTokens           bool
	metrics                  *common.Metrics
	plan                     string
	minHttpRequestInterval   time.Duration
	bootstrapRequestInterval time.Duration
	reqMu                    sync.Mutex
	lastRequestAt            time.Time
	throttledUntil           time.Time
	highPriorityInFlight     int
	cacheMu                  sync.Mutex
	vsCurrencies             []string
	platformIds              []string
	platformIdsToTokens      map[string]string
}

// simpleSupportedVSCurrencies https://api.coingecko.com/api/v3/simple/supported_vs_currencies
type simpleSupportedVSCurrencies []string

type coinsListItem struct {
	ID        string            `json:"id"`
	Symbol    string            `json:"symbol"`
	Name      string            `json:"name"`
	Platforms map[string]string `json:"platforms"`
}

// coinList https://api.coingecko.com/api/v3/coins/list
type coinList []coinsListItem

type marketPoint [2]float64
type marketChartPrices struct {
	Prices []marketPoint `json:"prices"`
}

func coinGeckoScopedAPIKeyEnvNames(network string, coinShortcut string) []string {
	prefixes := []string{network, coinShortcut}
	seen := make(map[string]struct{}, len(prefixes))
	envNames := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		normalized := strings.ToUpper(strings.TrimSpace(prefix))
		if normalized == "" {
			continue
		}
		envName := normalized + coingeckoAPIKeyEnvSuffix
		if _, exists := seen[envName]; exists {
			continue
		}
		seen[envName] = struct{}{}
		envNames = append(envNames, envName)
	}
	return envNames
}

func resolveCoinGeckoAPIKey(network string, coinShortcut string) string {
	// Preserve network-prefixed variables for backward compatibility, but also
	// support documented <coin shortcut>_COINGECKO_API_KEY as a fallback.
	for _, envName := range coinGeckoScopedAPIKeyEnvNames(network, coinShortcut) {
		if apiKey := strings.TrimSpace(os.Getenv(envName)); apiKey != "" {
			return apiKey
		}
	}
	return strings.TrimSpace(os.Getenv(coingeckoAPIKeyEnv))
}

func validateCoinGeckoAPIKeyEnv(network string, coinShortcut string) error {
	for _, envName := range coinGeckoScopedAPIKeyEnvNames(network, coinShortcut) {
		if value, exists := os.LookupEnv(envName); exists && strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s is set but empty", envName)
		}
	}

	if value, exists := os.LookupEnv(coingeckoAPIKeyEnv); exists && strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is set but empty", coingeckoAPIKeyEnv)
	}

	return nil
}

func normalizeCoinGeckoPlan(plan string) string {
	normalizedPlan := strings.ToLower(strings.TrimSpace(plan))
	if normalizedPlan == coingeckoPlanPro {
		return coingeckoPlanPro
	}
	return coingeckoPlanFree
}

func coingeckoPlanRequiresAPIKey(plan string) bool {
	return normalizeCoinGeckoPlan(plan) == coingeckoPlanPro
}

func resolveCoinGeckoBootstrapURL(bootstrapURL string) string {
	trimmedURL := strings.TrimSpace(bootstrapURL)
	if trimmedURL != "" {
		return trimmedURL
	}
	return coingeckoBootstrapURL
}

var coingeckoAPIKeyHosts = map[string]struct{}{"api.coingecko.com": {}, "pro-api.coingecko.com": {}}

// coingeckoAPIKeyAllowed keeps the API key off the CDN, mirrors and redirect targets.
func coingeckoAPIKeyAllowed(u *url.URL) bool {
	_, ok := coingeckoAPIKeyHosts[strings.ToLower(u.Hostname())]
	return ok && u.Scheme == "https"
}

// coingeckoCheckRedirect strips the key headers Go would otherwise copy to any redirect target.
func coingeckoCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if !coingeckoAPIKeyAllowed(req.URL) {
		req.Header.Del("x-cg-pro-api-key")
		req.Header.Del("x-cg-demo-api-key")
	}
	return nil
}

// NewCoinGeckoDownloader creates a coingecko structure that implements the RatesDownloaderInterface
func NewCoinGeckoDownloader(db *db.RocksDB, network string, coinShortcut string, bootstrapURL string, coin string, platformIdentifier string, platformVsCurrency string, allowedVsCurrencies string, timeFormat string, plan string, metrics *common.Metrics, throttleDown bool) RatesDownloaderInterface {
	allowedVsCurrenciesMap := getAllowedVsCurrenciesMap(allowedVsCurrencies)

	apiKey := resolveCoinGeckoAPIKey(network, coinShortcut)
	normalizedPlan := normalizeCoinGeckoPlan(plan)

	minRequestInterval := time.Duration(0)
	bootstrapRequestInterval := time.Duration(0)
	if throttleDown {
		if normalizedPlan == coingeckoPlanFree {
			minRequestInterval = time.Minute / coingeckoKeylessRequestsPerMinute
		} else {
			minRequestInterval = DefaultThrottleDelayMs * time.Millisecond
		}
		bootstrapRequestInterval = DefaultThrottleDelayMs * time.Millisecond
	}
	resolvedBootstrapURL := resolveCoinGeckoBootstrapURL(bootstrapURL)
	tipURL := coingeckoFreeURL
	if normalizedPlan == coingeckoPlanPro {
		tipURL = coingeckoProURL
	}
	glog.Infof("Coingecko downloader bootstrap url %s, tip url %s", resolvedBootstrapURL, tipURL)

	return &Coingecko{
		tipURL:              tipURL,
		bootstrapURL:        resolvedBootstrapURL,
		apiKey:              apiKey,
		coin:                coin,
		platformIdentifier:  platformIdentifier,
		platformVsCurrency:  platformVsCurrency,
		allowedVsCurrencies: allowedVsCurrenciesMap,
		httpTimeout:         DefaultHTTPTimeout,
		timeFormat:          timeFormat,
		httpClient: &http.Client{
			Timeout:       DefaultHTTPTimeout,
			CheckRedirect: coingeckoCheckRedirect,
		},
		db:                       db,
		minHttpRequestInterval:   minRequestInterval,
		bootstrapRequestInterval: bootstrapRequestInterval,
		metrics:                  metrics,
		plan:                     normalizedPlan,
	}
}

// getAllowedVsCurrenciesMap returns a map of allowed vs currencies
func getAllowedVsCurrenciesMap(currenciesString string) map[string]struct{} {
	allowedVsCurrenciesMap := make(map[string]struct{})
	if len(currenciesString) > 0 {
		for _, c := range strings.Split(strings.ToLower(currenciesString), ",") {
			allowedVsCurrenciesMap[c] = struct{}{}
		}
	}
	return allowedVsCurrenciesMap
}

type coingeckoHTTPError struct {
	status     int
	body       string
	retryAfter time.Duration
}

func (e *coingeckoHTTPError) Error() string {
	return e.body
}

func parseRetryAfter(value string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// retryAfterFromError extracts the server's Retry-After hint from a coingeckoHTTPError,
// if any; zero means no hint and the caller falls back to the fixed backoff.
func retryAfterFromError(err error) time.Duration {
	var httpErr *coingeckoHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.retryAfter
	}
	return 0
}

func throttleBackoffDelay(err error) time.Duration {
	delay := retryAfterFromError(err)
	if delay <= 0 {
		delay = coingeckoThrottleBackoff
	}
	if delay <= 0 {
		return 0
	}
	return delay + time.Duration(rand.Int63n(int64(delay/5)+1))
}

// coingeckoUserAgent identifies Blockbook to the fiat-rate providers. Go's HTTP client
// otherwise sends the default "Go-http-client/1.1" user-agent, which cdn.trezor.io's
// Cloudflare bot protection rejects with a 403 challenge page: it blocks well-known
// automation user-agents (Go-http-client, curl, python-requests, ...) independently of any
// source-IP allow-list. An explicit Blockbook user-agent clears that filter and identifies
// our traffic to the CDN operators.
func coingeckoUserAgent() string {
	version := common.GetVersionInfo().Version
	if version == "" {
		version = "unknown"
	}
	return "blockbook/" + version
}

// doReq HTTP client
func doReq(req *http.Request, client *http.Client) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, &coingeckoHTTPError{
			status:     resp.StatusCode,
			body:       string(body),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	return body, nil
}

func isCoingeckoThrottleError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *coingeckoHTTPError
	if errors.As(err, &httpErr) && httpErr.status == http.StatusTooManyRequests {
		return true
	}
	lowerError := strings.ToLower(err.Error())
	// Cloudflare serves rate-limit blocks as a full HTML page that merely contains
	// "error code: 1015", so match it as a substring rather than the whole body.
	return strings.Contains(lowerError, "error code: 1015") ||
		strings.Contains(lowerError, "exceeded the rate limit") ||
		strings.Contains(lowerError, "throttled")
}

func isCoingeckoCloudflareBanError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "error code: 1015")
}

func isCoingeckoHistoricalTokenUpdateInProgressError(err error) bool {
	return errors.Is(err, errCoingeckoHistoricalTokenUpdateInProgress)
}

func (cg *Coingecko) targetsBootstrapCDN(url string) bool {
	return cg.bootstrapURL != "" && strings.HasPrefix(url, cg.bootstrapURL)
}

func (cg *Coingecko) requestIntervalFor(url string) time.Duration {
	if cg.targetsBootstrapCDN(url) {
		return cg.bootstrapRequestInterval
	}
	return cg.minHttpRequestInterval
}

// waitForRequestSlot blocks until this request may fire, honoring the shared throttle window
// and the per-request minimum interval. ctx lets the wait be cut short on shutdown or when the
// reconcile budget expires; on cancellation it returns early and makeReq observes ctx.Err().
func (cg *Coingecko) waitForRequestSlot(ctx context.Context, priority reqPriority, minInterval time.Duration) {
	for {
		if ctx.Err() != nil {
			return
		}
		cg.reqMu.Lock()
		now := time.Now()
		if priority == priorityLow && cg.throttledUntil.After(now) && cg.highPriorityInFlight > 0 {
			cg.reqMu.Unlock()
			if !sleepCtx(ctx, coingeckoLowPriorityPollInterval) {
				return
			}
			continue
		}
		slot := now
		if !cg.lastRequestAt.IsZero() {
			if next := cg.lastRequestAt.Add(minInterval); next.After(slot) {
				slot = next
			}
		}
		if cg.throttledUntil.After(slot) {
			slot = cg.throttledUntil
		}
		cg.lastRequestAt = slot
		cg.reqMu.Unlock()
		if d := time.Until(slot); d > 0 {
			if !sleepCtx(ctx, d) {
				return
			}
		}
		// Another goroutine's 429 may have extended throttledUntil while we slept on an
		// already-reserved slot; firing now would be a guaranteed 429, so re-enter the gate.
		cg.reqMu.Lock()
		stillThrottled := cg.throttledUntil.After(time.Now())
		cg.reqMu.Unlock()
		if !stillThrottled {
			return
		}
	}
}

// sleepCtx sleeps for d unless ctx is cancelled first. It returns true if the full duration
// elapsed, false if ctx was cancelled (so the caller can bail).
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// markThrottled opens (or extends) the shared throttle window for all requests.
func (cg *Coingecko) markThrottled(delay time.Duration) {
	cg.reqMu.Lock()
	if until := time.Now().Add(delay); until.After(cg.throttledUntil) {
		cg.throttledUntil = until // extend only, never shorten
	}
	cg.reqMu.Unlock()
}

// makeReq HTTP request helper with unbounded retries for throttling errors. ctx bounds the
// otherwise-unbounded retry loop: callers on the steady-state loops pass context.Background()
// (retry forever, as before), while the startup reconcile pass passes a context carrying both
// the shutdown signal and a wall-clock budget, so a persistently throttling endpoint can never
// stall startup and a SIGTERM aborts mid-retry.
func (cg *Coingecko) makeReq(ctx context.Context, url string, endpoint string, plan string, priority reqPriority) ([]byte, error) {
	if priority == priorityHigh {
		cg.reqMu.Lock()
		cg.highPriorityInFlight++
		cg.reqMu.Unlock()
		defer func() {
			cg.reqMu.Lock()
			cg.highPriorityInFlight--
			cg.reqMu.Unlock()
		}()
	}
	minInterval := cg.requestIntervalFor(url)
	for attempt := 0; ; attempt++ {
		// glog.Infof("Coingecko makeReq %v", url)
		// waitForRequestSlot returns immediately if ctx is already done, so a single check after
		// it covers both an already-cancelled context and one cancelled while waiting.
		cg.waitForRequestSlot(ctx, priority, minInterval)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", coingeckoUserAgent())
		if cg.apiKey != "" && coingeckoAPIKeyAllowed(req.URL) {
			// Use the paid-tier header by default when an API key is provided.
			if plan == "free" {
				req.Header.Set("x-cg-demo-api-key", cg.apiKey)
			} else {
				req.Header.Set("x-cg-pro-api-key", cg.apiKey)
			}
		}
		resp, err := doReq(req, cg.httpClient)
		if err == nil {
			if cg.metrics != nil {
				cg.metrics.CoingeckoRequests.With(common.Labels{"endpoint": endpoint, "status": "success"}).Inc()
			}
			return resp, err
		}

		// A request cut short by our context (shutdown or the reconcile budget) is expected, not
		// a provider failure: return quietly without an error log or the "error" status metric.
		// A client-side HTTP timeout is a real failure and deliberately falls through below.
		if ctx.Err() != nil {
			glog.V(1).Infof("Coingecko makeReq %v aborted: %v", url, err)
			return nil, err
		}

		if isCoingeckoCloudflareBanError(err) {
			if cg.metrics != nil {
				cg.metrics.CoingeckoRequests.With(common.Labels{"endpoint": endpoint, "status": "banned"}).Inc()
			}
			glog.Warningf("Coingecko makeReq %v Cloudflare rate-limit ban (1015), fast-failing: %v", url, err)
			return nil, err
		}
		if !isCoingeckoThrottleError(err) {
			if cg.metrics != nil {
				cg.metrics.CoingeckoRequests.With(common.Labels{"endpoint": endpoint, "status": "error"}).Inc()
			}
			glog.Errorf("Coingecko makeReq %v error %v", url, err)
			return nil, err
		}
		if cg.metrics != nil {
			cg.metrics.CoingeckoRequests.With(common.Labels{"endpoint": endpoint, "status": "throttle"}).Inc()
		}

		delay := throttleBackoffDelay(err)
		cg.markThrottled(delay)
		glog.Warningf("Coingecko makeReq %v throttled on attempt %d, retrying in %v: %v", url, attempt+1, delay, err)
	}
}

// SimpleSupportedVSCurrencies /simple/supported_vs_currencies
func (cg *Coingecko) simpleSupportedVSCurrenciesAt(ctx context.Context, baseURL string, priority reqPriority) (simpleSupportedVSCurrencies, error) {
	url := baseURL + "/simple/supported_vs_currencies"
	resp, err := cg.makeReq(ctx, url, "supported_vs_currencies", cg.plan, priority)
	if err != nil {
		return nil, err
	}
	var data simpleSupportedVSCurrencies
	err = json.Unmarshal(resp, &data)
	if err != nil {
		return nil, err
	}
	if len(cg.allowedVsCurrencies) == 0 {
		return data, nil
	}
	filtered := make([]string, 0, len(cg.allowedVsCurrencies))
	for _, c := range data {
		if _, found := cg.allowedVsCurrencies[c]; found {
			filtered = append(filtered, c)
		}
	}
	return filtered, nil
}

// SimplePrice /simple/price Multiple ID and Currency (ids, vs_currencies)
func (cg *Coingecko) simplePrice(ctx context.Context, ids []string, vsCurrencies []string) (*map[string]map[string]float32, error) {
	params := url.Values{}
	idsParam := strings.Join(ids, ",")
	vsCurrenciesParam := strings.Join(vsCurrencies, ",")

	params.Add("ids", idsParam)
	params.Add("vs_currencies", vsCurrenciesParam)

	url := fmt.Sprintf("%s/simple/price?%s", cg.tipURL, params.Encode())
	// only called from CurrentTickers, therefore always high priority
	resp, err := cg.makeReq(ctx, url, "simple/price", cg.plan, priorityHigh)
	if err != nil {
		return nil, err
	}

	t := make(map[string]map[string]float32)
	err = json.Unmarshal(resp, &t)
	if err != nil {
		return nil, err
	}

	return &t, nil
}

// CoinsList /coins/list
func (cg *Coingecko) coinsListAt(ctx context.Context, baseURL string, priority reqPriority) (coinList, error) {
	params := url.Values{}
	platform := "false"
	if cg.platformIdentifier != "" {
		platform = "true"
	}
	params.Add("include_platform", platform)
	url := fmt.Sprintf("%s/coins/list?%s", baseURL, params.Encode())
	resp, err := cg.makeReq(ctx, url, "coins/list", cg.plan, priority)
	if err != nil {
		return nil, err
	}

	var data coinList
	err = json.Unmarshal(resp, &data)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// coinMarketChart /coins/{id}/market_chart?vs_currency={usd, eur, jpy, etc.}&days={1,14,30,max}
func (cg *Coingecko) coinMarketChartAt(ctx context.Context, baseURL string, id string, vs_currency string, days string, daily bool, priority reqPriority) (*marketChartPrices, error) {
	if len(id) == 0 || len(vs_currency) == 0 || len(days) == 0 {
		return nil, fmt.Errorf("id, vs_currency, and days is required")
	}

	params := url.Values{}
	if daily {
		params.Add("interval", "daily")
	}
	params.Add("vs_currency", vs_currency)
	params.Add("days", days)

	url := fmt.Sprintf("%s/coins/%s/market_chart?%s", baseURL, id, params.Encode())
	resp, err := cg.makeReq(ctx, url, "market_chart", cg.plan, priority)
	if err != nil {
		return nil, err
	}

	m := marketChartPrices{}
	err = json.Unmarshal(resp, &m)
	if err != nil {
		return &m, err
	}

	return &m, nil
}

func (cg *Coingecko) platformIdsAt(ctx context.Context, baseURL string, priority reqPriority) error {
	if cg.platformIdentifier == "" {
		return nil
	}
	cl, err := cg.coinsListAt(ctx, baseURL, priority)
	if err != nil {
		return err
	}
	idsMap := make(map[string]string, 64)
	ids := make([]string, 0, 64)
	for i := range cl {
		id, found := cl[i].Platforms[cg.platformIdentifier]
		if found && id != "" {
			idsMap[cl[i].ID] = id
			ids = append(ids, cl[i].ID)
		}
	}
	cg.cacheMu.Lock()
	cg.platformIds = ids
	cg.platformIdsToTokens = idsMap
	cg.cacheMu.Unlock()
	return nil
}

// CurrentTickers returns the latest exchange rates
func (cg *Coingecko) CurrentTickers() (*common.CurrencyRatesTicker, error) {
	var newTickers = common.CurrencyRatesTicker{}

	cg.cacheMu.Lock()
	vsCurrencies := cg.vsCurrencies
	cg.cacheMu.Unlock()
	if vsCurrencies == nil {
		vs, err := cg.simpleSupportedVSCurrenciesAt(context.Background(), cg.tipURL, priorityHigh)
		if err != nil {
			return nil, err
		}
		vsCurrencies = vs
		cg.cacheMu.Lock()
		cg.vsCurrencies = vs
		cg.cacheMu.Unlock()
	}
	prices, err := cg.simplePrice(context.Background(), []string{cg.coin}, vsCurrencies)
	if err != nil || prices == nil {
		return nil, err
	}
	// token batches are priced after this, so the native fetch time bounds the age of every rate
	newTickers.Timestamp = time.Now().UTC()
	newTickers.Rates = make(map[string]float32, len((*prices)[cg.coin]))
	for t, v := range (*prices)[cg.coin] {
		newTickers.Rates[t] = v
	}

	if cg.platformIdentifier != "" && cg.platformVsCurrency != "" {
		cg.cacheMu.Lock()
		platformIds, platformIdsToTokens := cg.platformIds, cg.platformIdsToTokens
		cg.cacheMu.Unlock()
		if platformIdsToTokens == nil {
			err = cg.platformIdsAt(context.Background(), cg.tipURL, priorityHigh)
			if err != nil {
				return &newTickers, fmt.Errorf("%w: coins/list failed: %v", errCoingeckoIncompleteTokenRates, err)
			}
			cg.cacheMu.Lock()
			platformIds, platformIdsToTokens = cg.platformIds, cg.platformIdsToTokens
			cg.cacheMu.Unlock()
		}
		var tokenErr error
		newTickers.TokenRates, tokenErr = cg.currentTokenRates(platformIds, platformIdsToTokens)
		if tokenErr != nil {
			return &newTickers, tokenErr
		}
	}
	return &newTickers, nil
}

// currentTokenRates prices platformIds in platformVsCurrency, keyed by contract address. A failed
// batch is retried once after the others, so one rejected request cannot discard the rates of
// all other tokens and a transient error does not drop its tokens for a whole period.
func (cg *Coingecko) currentTokenRates(platformIds []string, platformIdsToTokens map[string]string) (map[string]float32, error) {
	rates := make(map[string]float32, len(platformIds))
	batches := batchIdsByParamLen(platformIds, tokenPriceIdsBudget(cg.platformVsCurrency))
	failed, banned := cg.fetchTokenPriceBatches(batches, platformIdsToTokens, rates)
	if len(failed) > 0 && !banned {
		failed, _ = cg.fetchTokenPriceBatches(failed, platformIdsToTokens, rates)
	}
	if len(failed) > 0 {
		return rates, fmt.Errorf("%w: %d of %d batches failed", errCoingeckoIncompleteTokenRates, len(failed), len(batches))
	}
	return rates, nil
}

// fetchTokenPriceBatches stores the prices of batches into rates and returns the batches that
// failed. On a Cloudflare ban it stops and returns the rest as failed, as further requests would
// only extend the ban.
func (cg *Coingecko) fetchTokenPriceBatches(batches [][]string, platformIdsToTokens map[string]string, rates map[string]float32) (failed [][]string, banned bool) {
	for i, batch := range batches {
		prices, err := cg.simplePrice(context.Background(), batch, []string{cg.platformVsCurrency})
		if err != nil {
			if isCoingeckoCloudflareBanError(err) {
				return append(failed, batches[i:]...), true
			}
			failed = append(failed, batch)
			continue
		}
		for id, v := range *prices {
			if t, found := platformIdsToTokens[id]; found {
				rates[t] = v[cg.platformVsCurrency]
			}
		}
	}
	return failed, false
}

// tokenPriceIdsBudget is the ids parameter length that keeps a simple/price query for
// vsCurrency within coingeckoMaxQueryLen, minus coingeckoQueryLenMargin.
func tokenPriceIdsBudget(vsCurrency string) int {
	overhead := len("ids=&vs_currencies=") + len(url.QueryEscape(vsCurrency))
	return coingeckoMaxQueryLen - coingeckoQueryLenMargin - overhead
}

// batchIdsByParamLen splits ids into batches whose comma-joined, URL-encoded length fits maxLen.
// An id longer than maxLen on its own still gets a batch of its own.
func batchIdsByParamLen(ids []string, maxLen int) [][]string {
	var batches [][]string
	from, paramLen := 0, 0
	for i, id := range ids {
		idLen := len(url.QueryEscape(id))
		if i > from {
			idLen += len("%2C")
		}
		if i > from && paramLen+idLen > maxLen {
			batches = append(batches, ids[from:i])
			from, paramLen = i, 0
			idLen -= len("%2C")
		}
		paramLen += idLen
	}
	if from < len(ids) {
		batches = append(batches, ids[from:])
	}
	return batches
}

func (cg *Coingecko) getHighGranularityTickers(days string) (*[]common.CurrencyRatesTicker, error) {
	mc, err := cg.coinMarketChartAt(context.Background(), cg.tipURL, cg.coin, highGranularityVsCurrency, days, false, priorityHigh)
	if err != nil {
		return nil, err
	}
	if len(mc.Prices) < 2 {
		return nil, fmt.Errorf("not enough price points: %d", len(mc.Prices))
	}
	// ignore the last point, it is not in granularity
	tickers := make([]common.CurrencyRatesTicker, len(mc.Prices)-1)
	for i, p := range mc.Prices[:len(mc.Prices)-1] {
		var timestamp uint
		timestamp = uint(p[0])
		if timestamp > 100000000000 {
			// convert timestamp from milliseconds to seconds
			timestamp /= 1000
		}
		rate := float32(p[1])
		u := time.Unix(int64(timestamp), 0).UTC()
		ticker := common.CurrencyRatesTicker{
			Timestamp: u,
			Rates:     make(map[string]float32),
		}
		ticker.Rates[highGranularityVsCurrency] = rate
		tickers[i] = ticker
	}
	return &tickers, nil
}

// HourlyTickers returns the array of the exchange rates in hourly granularity
func (cg *Coingecko) HourlyTickers() (*[]common.CurrencyRatesTicker, error) {
	return cg.getHighGranularityTickers("90")
}

// FiveMinutesTickers returns the array of the exchange rates in five minutes granularity
func (cg *Coingecko) FiveMinutesTickers() (*[]common.CurrencyRatesTicker, error) {
	return cg.getHighGranularityTickers("1")
}

func coingeckoBootstrapURLAllowed(bootstrapURL string) bool {
	return strings.TrimSpace(bootstrapURL) != ""
}

func coingeckoBootstrapPreconditionError() error {
	return fmt.Errorf("coingecko bootstrap is not possible: missing bootstrap URL")
}

func (cg *Coingecko) canUseBootstrapMax() bool {
	return coingeckoBootstrapURLAllowed(cg.bootstrapURL)
}

// metadataURL returns the base URL for low-volume metadata calls
// (supported_vs_currencies, coins/list). These are cheap and stable, so prefer the CDN
// (no rate limit) whenever it is configured, keeping the Free tier reserved for the tip.
func (cg *Coingecko) metadataURL() string {
	if cg.bootstrapURL != "" {
		return cg.bootstrapURL
	}
	return cg.tipURL
}

// sourceURLForRange routes daily/historical fetches to the right backend. Every daily range --
// including the 1-day "tip" range (yesterday's just-closed daily candle) -- goes to the CDN when
// a CDN/bootstrap URL is configured. This matters most for the per-token daily tip, which is
// thousands of requests for platforms like Ethereum and must not run against the rate-limited
// Free tier. Only genuinely live, low-volume calls stay on cg.tipURL -- the current price via
// /simple/price and the high-granularity hourly/5-minute charts -- and those do not go through
// here. When no CDN URL is configured we fall back to the tip endpoint to preserve pre-CDN
// behavior. The rangeKind is retained for call-site clarity (and to keep per-range routing easy
// to reintroduce); routing is currently uniform across all daily ranges.
func (cg *Coingecko) sourceURLForRange(rangeKind string) string {
	if cg.bootstrapURL != "" {
		return cg.bootstrapURL
	}
	return cg.tipURL
}

// phaseForRange maps a resolved range kind to the metric phase label.
func phaseForRange(rangeKind string) string {
	switch rangeKind {
	case coingeckoRangeTip:
		return fiatPhaseTip
	case coingeckoRangeHistorical:
		return fiatPhaseBootstrap
	default: // backfill + capped are both high-volume CDN ranges
		return fiatPhaseBackfill
	}
}

func (cg *Coingecko) resolveHistoricalDays(lastTicker *common.CurrencyRatesTicker, allowMax bool) (string, bool, string) {
	if lastTicker == nil {
		if allowMax {
			// Bootstrap mode only: for the very first full historical population use full range.
			return "max", true, coingeckoRangeHistorical
		}
		// Non-bootstrap mode: first-seen token/vsCurrency must stay within free-plan-compatible window.
		return strconv.Itoa(coingeckoHistoryDaysLimit), true, coingeckoRangeCapped
	}
	diff := time.Since(lastTicker.Timestamp)
	d := int(diff / (24 * 3600 * 1000000000))
	if d == 0 { // nothing to do, the last ticker exist
		return "", false, ""
	}
	if d <= coingeckoTipWindowDays {
		// The daily-series tip: a single missing day (yesterday's close). Routed to the CDN like
		// every other daily range when one is configured (see sourceURLForRange).
		return strconv.Itoa(d), true, coingeckoRangeTip
	}
	if d > coingeckoHistoryDaysLimit {
		// This happens when the latest stored ticker for a given series is older than 365 days
		// (for example after downtime, stale/partial historical data, or a newly tracked series
		// after bootstrap). We intentionally cap backfill to 365 days.
		return strconv.Itoa(coingeckoHistoryDaysLimit), true, coingeckoRangeCapped
	}
	// A multi-day gap (downtime catch-up): high-volume, routed to the CDN.
	return strconv.Itoa(d), true, coingeckoRangeBackfill
}

// fillFromMarketChart writes the whole-day points from a market_chart response into
// tickersToUpdate. With fillMissingOnly set, an already-present rate for the series is left
// intact (used by the startup reconciliation so it repairs holes without rewriting existing
// data). When targetDays is non-nil, only points whose day-bucket is in the set are
// considered, so the reconciliation touches (and therefore persists) only the missing days.
// Returns the number of daily points written and the number of token points skipped because
// their day had no base-currency ticker yet.
func (cg *Coingecko) fillFromMarketChart(tickersToUpdate map[uint]*common.CurrencyRatesTicker, mc *marketChartPrices, vsCurrency string, token string, fillMissingOnly bool, targetDays map[uint]struct{}) (written int, noBaseTicker int, err error) {
	warningLogged := false
	for _, p := range mc.Prices {
		timestamp := uint(p[0])
		if timestamp > 100000000000 {
			// convert timestamp from milliseconds to seconds
			timestamp /= 1000
		}
		rate := float32(p[1])
		if timestamp%(24*3600) != 0 || timestamp == 0 || rate == 0 {
			// process only tickers for the whole day with non 0 value
			continue
		}
		if targetDays != nil {
			if _, wanted := targetDays[timestamp]; !wanted {
				continue
			}
		}
		ticker, found := tickersToUpdate[timestamp]
		if !found {
			u := time.Unix(int64(timestamp), 0).UTC()
			ticker, err = cg.db.FiatRatesGetTicker(&u)
			if err != nil {
				return written, noBaseTicker, err
			}
			if ticker == nil {
				if token != "" { // if the base currency is not found in DB, do not create ticker for the token
					noBaseTicker++
					if !warningLogged {
						glog.Warningf("No base currency ticker for date %v for token %s", u, token)
						warningLogged = true
					}
					continue
				}
				ticker = &common.CurrencyRatesTicker{
					Timestamp: u,
					Rates:     make(map[string]float32),
				}
			}
			tickersToUpdate[timestamp] = ticker
		}
		if token == "" {
			if fillMissingOnly {
				if _, ok := ticker.Rates[vsCurrency]; ok {
					continue
				}
			}
			ticker.Rates[vsCurrency] = rate
		} else {
			if ticker.TokenRates == nil {
				ticker.TokenRates = make(map[string]float32)
			}
			if fillMissingOnly {
				if _, ok := ticker.TokenRates[token]; ok {
					continue
				}
			}
			ticker.TokenRates[token] = rate
		}
		written++
	}
	return written, noBaseTicker, nil
}

func (cg *Coingecko) getHistoricalTicker(ctx context.Context, tickersToUpdate map[uint]*common.CurrencyRatesTicker, coinId string, vsCurrency string, token string, allowMax bool) (bool, error) {
	lastTicker, err := cg.db.FiatRatesFindLastTicker(vsCurrency, token)
	if err != nil {
		return false, err
	}
	days, shouldRequest, rangeKind := cg.resolveHistoricalDays(lastTicker, allowMax)
	if !shouldRequest {
		return false, nil
	}
	if cg.metrics != nil {
		cg.metrics.CoingeckoRangeRequests.With(common.Labels{"range": rangeKind}).Inc()
	}
	// all daily/historical ranges (including the 1-day tip) use the CDN when configured; only the
	// live current price and high-granularity charts stay on the rate-limited tip endpoint
	baseURL := cg.sourceURLForRange(rangeKind)
	phase := phaseForRange(rangeKind)
	// both callers update historical (daily) tickers, therefore always low priority
	mc, err := cg.coinMarketChartAt(ctx, baseURL, coinId, vsCurrency, days, true, priorityLow)
	if err != nil {
		return false, err
	}
	written, noBaseTicker, err := cg.fillFromMarketChart(tickersToUpdate, mc, vsCurrency, token, false, nil)
	if err != nil {
		return false, err
	}
	cg.observeFetchedUnits(phase, written)
	if token != "" && written > 0 {
		cg.observeFetchedToken(phase, 1)
	}
	cg.observeUnable(phase, fiatUnableNoBaseTicker, noBaseTicker)
	return true, nil
}

func (cg *Coingecko) observeFetchedUnits(phase string, n int) {
	if cg.metrics != nil && n > 0 {
		cg.metrics.FiatRatesFetchedUnits.With(common.Labels{"phase": phase}).Add(float64(n))
	}
}

func (cg *Coingecko) observeFetchedToken(phase string, n int) {
	if cg.metrics != nil && n > 0 {
		cg.metrics.FiatRatesFetchedTokens.With(common.Labels{"phase": phase}).Add(float64(n))
	}
}

func (cg *Coingecko) observeUnable(phase string, reason string, n int) {
	if cg.metrics != nil && n > 0 {
		cg.metrics.FiatRatesUnable.With(common.Labels{"phase": phase, "reason": reason}).Add(float64(n))
	}
}

func (cg *Coingecko) storeTickers(tickersToUpdate map[uint]*common.CurrencyRatesTicker) error {
	if len(tickersToUpdate) > 0 {
		wb := grocksdb.NewWriteBatch()
		defer wb.Destroy()
		for _, v := range tickersToUpdate {
			if err := cg.db.FiatRatesStoreTicker(wb, v); err != nil {
				return err
			}
		}
		if err := cg.db.WriteBatch(wb); err != nil {
			return err
		}
	}
	return nil
}

// UpdateHistoricalTickers gets historical tickers for the main crypto currency
func (cg *Coingecko) UpdateHistoricalTickers() error {
	tickersToUpdate := make(map[uint]*common.CurrencyRatesTicker)
	allowMax := false
	bootstrapInProgress, _, err := historicalBootstrapInProgress(cg.db)
	if err != nil {
		return err
	}
	metadataURL := cg.metadataURL()
	if bootstrapInProgress {
		if !cg.canUseBootstrapMax() {
			return coingeckoBootstrapPreconditionError()
		}
		allowMax = true
	}

	// reload vs_currencies
	vs, err := cg.simpleSupportedVSCurrenciesAt(context.Background(), metadataURL, priorityLow)
	if err != nil {
		return err
	}
	cg.cacheMu.Lock()
	cg.vsCurrencies = vs
	cg.cacheMu.Unlock()

	hadFailures := false
	var banErr error
	for _, currency := range vs {
		// get historical rates for each currency
		var err error
		if _, err = cg.getHistoricalTicker(context.Background(), tickersToUpdate, cg.coin, currency, "", allowMax); err != nil {
			hadFailures = true
			// report error and continue, Coingecko may return error like "Could not find coin with the given id"
			// the rates will be updated next run
			glog.Errorf("getHistoricalTicker %s-%s %v", cg.coin, currency, err)
			if isCoingeckoCloudflareBanError(err) {
				banErr = err
				break
			}
		}
	}
	if err := cg.storeTickers(tickersToUpdate); err != nil {
		return err
	}
	if banErr != nil {
		return banErr
	}
	if bootstrapInProgress && hadFailures {
		return fmt.Errorf("coingecko historical bootstrap incomplete: one or more currency updates failed")
	}
	return nil
}

// UpdateHistoricalTokenTickers gets historical tickers for the tokens
func (cg *Coingecko) UpdateHistoricalTokenTickers() error {
	cg.reqMu.Lock()
	if cg.updatingTokens {
		cg.reqMu.Unlock()
		return errCoingeckoHistoricalTokenUpdateInProgress
	}
	cg.updatingTokens = true
	cg.reqMu.Unlock()
	defer func() {
		cg.reqMu.Lock()
		cg.updatingTokens = false
		cg.reqMu.Unlock()
	}()
	tickersToUpdate := make(map[uint]*common.CurrencyRatesTicker)

	if cg.platformIdentifier != "" && cg.platformVsCurrency != "" {
		allowMax := false
		bootstrapInProgress, _, err := historicalBootstrapInProgress(cg.db)
		if err != nil {
			return err
		}
		metadataURL := cg.metadataURL()
		if bootstrapInProgress {
			if !cg.canUseBootstrapMax() {
				return coingeckoBootstrapPreconditionError()
			}
			allowMax = true
		}

		//  reload platform ids
		if err := cg.platformIdsAt(context.Background(), metadataURL, priorityLow); err != nil {
			return err
		}
		cg.cacheMu.Lock()
		platformIds, platformIdsToTokens := cg.platformIds, cg.platformIdsToTokens
		cg.cacheMu.Unlock()
		glog.Infof("Coingecko returned %d %s tokens ", len(platformIds), cg.coin)
		count := 0
		failed := 0
		var banErr error
		// get token historical rates
		for tokenId, token := range platformIdsToTokens {
			var err error
			if _, err = cg.getHistoricalTicker(context.Background(), tickersToUpdate, tokenId, cg.platformVsCurrency, token, allowMax); err != nil {
				failed++
				// report error and continue, Coingecko may return error like "Could not find coin with the given id"
				// the rates will be updated next run
				glog.Errorf("getHistoricalTicker %s-%s %v", tokenId, cg.platformVsCurrency, err)
				if isCoingeckoCloudflareBanError(err) {
					banErr = err
					break
				}
			}
			count++
			if count%100 == 0 {
				if err := cg.storeTickers(tickersToUpdate); err != nil {
					return err
				}
				tickersToUpdate = make(map[uint]*common.CurrencyRatesTicker)
				glog.Infof("Coingecko updated %d of %d token tickers", count, len(platformIds))
			}
		}
		// Persist the final (sub-100) batch, then log a clear completion line so the progress
		// sequence ends on the full count instead of stopping at the last multiple of 100.
		if err := cg.storeTickers(tickersToUpdate); err != nil {
			return err
		}
		if banErr != nil {
			glog.Warningf("Coingecko stopped updating token tickers after %d of %d (provider ban), %d failed", count, len(platformIds), failed)
			return banErr
		}
		glog.Infof("Coingecko finished updating %d of %d token tickers (%d failed)", count, len(platformIds), failed)
		return nil
	}

	return nil
}

// reconcileTarget identifies one fiat-rate series to reconcile: a base-coin vsCurrency
// (token == "") or a token priced in platformVsCurrency.
type reconcileTarget struct {
	coinId     string
	vsCurrency string
	token      string
}

// missingDayWindow scans the stored daily tickers and determines which whole days are missing
// within the reconcile window. It returns the missing day-bucket timestamps (unix seconds),
// the earliest missing day, and whether any history exists at all. "Missing" means no record
// for that day between the oldest in-window record and the last reconcilable day (the tip and
// the still-forming current day are excluded — they belong to the runtime downloader). When
// the window holds no records but history exists, the whole window counts as missing (a
// trailing gap larger than the window), which the caller treats as a probable bug.
func (cg *Coingecko) missingDayWindow(windowDays int) (missing map[uint]struct{}, earliest int64, haveHistory bool, err error) {
	now := time.Now().UTC().Unix()
	today := now - now%secondsInDay
	windowStart := today - int64(windowDays)*secondsInDay
	// reconciliation owns days strictly older than the tip; the tip (gap <= 1 day) and the
	// still-forming current day are the runtime downloader's responsibility.
	lastReconcilable := today - int64(coingeckoTipWindowDays+1)*secondsInDay

	timestamps, err := cg.db.FiatRatesGetTickerTimestamps(time.Unix(windowStart, 0).UTC())
	if err != nil {
		return nil, 0, false, err
	}
	present := make(map[int64]struct{}, len(timestamps))
	firstPresent := int64(0)
	for _, ts := range timestamps {
		day := ts - ts%secondsInDay
		if day > lastReconcilable {
			continue
		}
		if _, ok := present[day]; !ok {
			present[day] = struct{}{}
			if firstPresent == 0 || day < firstPresent {
				firstPresent = day
			}
		}
	}

	startDay := windowStart
	if len(present) > 0 {
		// don't expect data older than the oldest record we have (the series/coin may simply
		// not go back that far); only fill gaps from there forward.
		startDay = firstPresent
	} else {
		lastAny, err := cg.db.FiatRatesFindLastTicker("", "")
		if err != nil {
			return nil, 0, false, err
		}
		if lastAny == nil {
			return nil, 0, false, nil // no history at all, nothing to reconcile
		}
		lastDay := lastAny.Timestamp.UTC().Unix()
		lastDay -= lastDay % secondsInDay
		if lastDay >= windowStart {
			// recent data exists but nothing old enough to reconcile (young DB, or only
			// tip/current-day records) -> not a gap, nothing to do.
			return make(map[uint]struct{}), 0, true, nil
		}
		// history predates the window entirely -> a trailing gap larger than the window;
		// startDay stays at windowStart so the whole window is counted missing (-> flagged).
	}

	missing = make(map[uint]struct{})
	earliest = 0
	for day := startDay; day <= lastReconcilable; day += secondsInDay {
		if _, ok := present[day]; ok {
			continue
		}
		if earliest == 0 {
			earliest = day
		}
		missing[uint(day)] = struct{}{}
	}
	return missing, earliest, true, nil
}

// ReconcileHistoricalRates is the blocking startup self-healing pass. It repairs daily fiat
// rates missing from the DB — both interior holes and trailing gaps — within the last
// windowDays days, for the base coin (every vsCurrency) and every token, filling only the
// missing days so existing data is never rewritten. All fetching goes to the CDN. It returns
// the number of daily points filled (0 when the DB is already healthy).
//
// Two stages, with the gap guard acting as a safety valve against runaway repair:
//   - Stage 1 reads the DB (keys only) and computes which whole days are missing. If 90+ days
//     (maxGapDays) are missing it is reported as gap_too_large and nothing is fetched, since
//     such a gap signals a bug/misconfiguration rather than routine catch-up. If zero days are
//     missing it returns immediately — the common, healthy case makes no network requests.
//   - Stage 2 fetches just the missing-day range from the CDN for each series and fills only
//     those days.
//
// It is a no-op while bootstrap is still in progress (the bootstrap pass owns full-history
// population) or when no CDN URL is configured.
//
// ctx bounds the whole pass: it carries both the shutdown signal and a wall-clock budget, so a
// SIGTERM or a persistently throttling CDN aborts the pass promptly instead of stalling startup.
// Persistence is all-or-nothing per pass: results are written only after the loop has run to
// completion over every target. On any early exit (abort, budget timeout, Cloudflare ban, or DB
// error) the partially fetched days are discarded, not persisted, so a day is never marked
// "present" while still missing the series the un-run targets would have filled (which the
// whole-day key-only stage-1 scan could not later detect); the next startup re-reconciles the
// gap. A budget timeout is recorded as fiat_rates_unable_total{reason="budget_exhausted"} so it
// is visible in monitoring. (An isolated per-series fetch failure is skipped, not an early exit:
// the pass still completes and persists, leaving that series' day a partial-day hole.)
//
// Scope: this repairs days that are wholly absent from the DB. A day that has a record but is
// missing a particular vsCurrency or token (a partial-day hole) is treated as present and is not
// repaired here; that is handled separately.
func (cg *Coingecko) ReconcileHistoricalRates(ctx context.Context, windowDays int, maxGapDays int) (int, error) {
	bootstrapInProgress, _, err := historicalBootstrapInProgress(cg.db)
	if err != nil {
		return 0, err
	}
	if bootstrapInProgress {
		glog.Info("FiatRates reconcile: bootstrap still in progress, skipping startup reconciliation")
		return 0, nil
	}
	if cg.bootstrapURL == "" {
		glog.Info("FiatRates reconcile: no CDN bootstrap URL configured, skipping startup reconciliation")
		return 0, nil
	}

	// ---- Stage 1: read DB (cheap key scan), find which whole days are missing ----
	missingDays, earliestMissing, haveHistory, err := cg.missingDayWindow(windowDays)
	if err != nil {
		return 0, fmt.Errorf("reconcile: scan missing days: %w", err)
	}
	if !haveHistory {
		glog.Info("FiatRates reconcile: no historical rates present, nothing to reconcile")
		return 0, nil
	}
	if len(missingDays) == 0 {
		glog.Infof("FiatRates reconcile: no missing days within the last %d days, historical rates are healthy", windowDays)
		return 0, nil
	}
	if len(missingDays) >= maxGapDays {
		// a months-long gap is almost certainly a bug/misconfiguration; surface it instead of
		// firing a multi-thousand-request backfill on every restart.
		cg.observeUnable(fiatPhaseReconcile, fiatUnableGapTooLarge, len(missingDays))
		glog.Warningf("FiatRates reconcile: %d missing days within the %d-day window (>= %d guard), probable bug/misconfiguration; not auto-backfilling", len(missingDays), windowDays, maxGapDays)
		return 0, nil
	}

	// fetch a range that spans back to the earliest missing day (capped to the window)
	nowDay := time.Now().UTC().Unix()
	nowDay -= nowDay % secondsInDay
	fetchDays := int((nowDay-earliestMissing)/secondsInDay) + 1
	if fetchDays > windowDays {
		fetchDays = windowDays
	}
	days := strconv.Itoa(fetchDays)
	cdnURL := cg.sourceURLForRange(coingeckoRangeBackfill)
	metaURL := cg.metadataURL()

	// Shutdown/budget may already be signaled during the cheap stage-1 scan; bail before any
	// network call.
	if err := ctx.Err(); err != nil {
		glog.Warningf("FiatRates reconcile: aborted before backfill (%v), skipping; gap will be reconciled on next startup", err)
		return 0, nil
	}

	// enumerate the series to repair: base coin x each vsCurrency, plus each token
	vs, err := cg.simpleSupportedVSCurrenciesAt(ctx, metaURL, priorityLow)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			glog.Warningf("FiatRates reconcile: aborted fetching supported_vs_currencies (%v); gap will be reconciled on next startup", ctxErr)
			return 0, nil
		}
		return 0, fmt.Errorf("reconcile: supported_vs_currencies: %w", err)
	}
	cg.cacheMu.Lock()
	cg.vsCurrencies = vs
	cg.cacheMu.Unlock()

	targets := make([]reconcileTarget, 0, len(vs))
	for _, currency := range vs {
		targets = append(targets, reconcileTarget{coinId: cg.coin, vsCurrency: currency})
	}
	if cg.platformIdentifier != "" && cg.platformVsCurrency != "" {
		if err := cg.platformIdsAt(ctx, metaURL, priorityLow); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				glog.Warningf("FiatRates reconcile: aborted fetching coins/list (%v); gap will be reconciled on next startup", ctxErr)
				return 0, nil
			}
			return 0, fmt.Errorf("reconcile: coins/list: %w", err)
		}
		cg.cacheMu.Lock()
		platformIdsToTokens := cg.platformIdsToTokens
		cg.cacheMu.Unlock()
		for tokenId, token := range platformIdsToTokens {
			targets = append(targets, reconcileTarget{coinId: tokenId, vsCurrency: cg.platformVsCurrency, token: token})
		}
	}

	glog.Infof("FiatRates reconcile stage 1: %d missing day(s) within %dd (earliest %s); fetching days=%d for %d series",
		len(missingDays), windowDays, time.Unix(earliestMissing, 0).UTC().Format("2006-01-02"), fetchDays, len(targets))

	// ---- Stage 2: fetch the missing-day range from the CDN and fill only those days ----
	// targetDays ensures only the (few) missing-day records are touched, so the shared map holds at
	// most len(missingDays) records regardless of how many series we scan.
	//
	// All-or-nothing persistence: every target writes into the SAME per-day records (base coin x
	// each vsCurrency first, then every token), so a day record is only as complete as it will ever
	// be once ALL targets have run. We therefore persist the map only after a clean, complete pass.
	// On any early exit -- a shutdown/budget abort, a Cloudflare ban, or a DB fill error -- the
	// accumulated records are missing the series from the un-run targets (e.g. after a base-phase
	// abort they hold base rates but no token rates). Because stage-1 detection is whole-day
	// key-only, persisting such a record would mark the day "present" and it would never be
	// reconciled again, silently dropping the un-run series for good. So on an early exit we discard
	// the partial map and let the next startup re-reconcile the whole gap from scratch. (A future
	// per-day completion checkpoint could let an aborted run resume without refetching.)
	tickersToUpdate := make(map[uint]*common.CurrencyRatesTicker)
	filled, failed, repairedTokens, noBaseTotal := 0, 0, 0, 0
	var banErr, abortErr error
	abortAt := 0
	for i, c := range targets {
		// Abort promptly on shutdown or budget timeout. The check before the fetch catches
		// cancellation between iterations; the one after catches cancellation during the in-flight
		// fetch. The accumulated map is discarded after the loop (see above).
		if err := ctx.Err(); err != nil {
			abortErr, abortAt = err, i
			break
		}
		mc, err := cg.coinMarketChartAt(ctx, cdnURL, c.coinId, c.vsCurrency, days, true, priorityLow)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				abortErr, abortAt = ctxErr, i
				break
			}
			failed++
			if isCoingeckoCloudflareBanError(err) {
				cg.observeUnable(fiatPhaseReconcile, fiatUnableProviderBan, 1)
				banErr, abortAt = err, i
				glog.Errorf("FiatRates reconcile: Cloudflare ban fetching %s/%s, stopping: %v", c.coinId, c.vsCurrency, err)
				break
			}
			cg.observeUnable(fiatPhaseReconcile, fiatUnableFetchFailed, 1)
			glog.Errorf("FiatRates reconcile: fetch %s/%s failed: %v", c.coinId, c.vsCurrency, err)
			continue
		}
		written, noBaseTicker, err := cg.fillFromMarketChart(tickersToUpdate, mc, c.vsCurrency, c.token, true, missingDays)
		if err != nil {
			// A DB fill error is an abnormal mid-pass exit: discard the partial map (do not persist)
			// and surface the error so the next startup retries the whole gap.
			return 0, fmt.Errorf("reconcile: fill %s/%s: %w", c.coinId, c.vsCurrency, err)
		}
		filled += written
		noBaseTotal += noBaseTicker
		if c.token != "" && written > 0 {
			repairedTokens++
		}
	}

	// Early exit: discard the incomplete map (see the block comment above) so no day is wrongly
	// marked present; nothing is persisted, so report 0 filled.
	if abortErr != nil {
		remaining := len(targets) - abortAt
		// A budget timeout (vs. a clean shutdown) is worth surfacing in monitoring: the window was
		// too small or the CDN too slow to finish within the budget.
		if errors.Is(abortErr, context.DeadlineExceeded) {
			cg.observeUnable(fiatPhaseReconcile, fiatUnableBudgetExhausted, remaining)
		}
		glog.Warningf("FiatRates reconcile stage 2: aborted (%v) after %d/%d series, %d fetch failures; discarding partial results, gap will be reconciled on next startup", abortErr, abortAt, len(targets), failed)
		return 0, nil
	}
	if banErr != nil {
		glog.Warningf("FiatRates reconcile stage 2: Cloudflare ban after %d/%d series, %d fetch failures; discarding partial results, gap will be reconciled on next startup", abortAt, len(targets), failed)
		return 0, banErr
	}

	// Clean, complete pass: persist, then record what was actually fetched and persisted.
	if err := cg.storeTickers(tickersToUpdate); err != nil {
		return 0, err
	}
	cg.observeFetchedUnits(fiatPhaseReconcile, filled)
	cg.observeFetchedToken(fiatPhaseReconcile, repairedTokens)
	cg.observeUnable(fiatPhaseReconcile, fiatUnableNoBaseTicker, noBaseTotal)
	glog.Infof("FiatRates reconcile stage 2: filled %d point(s) across %d series (%d token series), %d fetch failures", filled, len(targets), repairedTokens, failed)
	return filled, nil
}
