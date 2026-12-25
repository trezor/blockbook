package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/golang/glog"
	"github.com/trezor/blockbook/api"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/common"
	"github.com/trezor/blockbook/db"
	"github.com/trezor/blockbook/fiat"
)

const txsOnPage = 25
const blocksOnPage = 50

// txIOCollapseThresholdTx is the input/output count above which the tx-detail
// template collapses the list by default on the standalone tx page.
const txIOCollapseThresholdTx = 8

// txIOCollapseThresholdAggregate is the higher threshold used on aggregate pages
// (address/xpub/block), where people scan many txs for their own address and a
// collapsed (display:none) list would hide it from in-page find and tx-own highlighting.
const txIOCollapseThresholdAggregate = 30
const mempoolTxsOnPage = 50
const txsInAPI = 1000
const maxWebsocketBlockPageSize = 10000
const maxBlockFiltersRange = 10000
const maxPageNumber = 1000000
const maxGapValue = 10000
const maxSafePagingOffset = 1000000000
const maxAccountHistoryPagingOffset = 100000
const maxSendTxBodyBytes int64 = 8 * 1024 * 1024

const secondaryCoinCookieName = "secondary_coin"
const templatesDir = "./static/templates"
const apiDocsIndexFile = "./static/api-docs/index.html"
const openAPIFile = "./openapi.yaml"
const (
	txBitcoinTypeTemplate         = templatesDir + "/tx_bitcointype.html"
	txEthereumTypeTemplate        = templatesDir + "/tx_ethereumtype.html"
	txTronTemplate                = templatesDir + "/tx_tron.html"
	txBitcoinTypeDetailTemplate   = templatesDir + "/txdetail.html"
	txEthereumTypeDetailTemplate  = templatesDir + "/txdetail_ethereumtype.html"
	txTronDetailTemplate          = templatesDir + "/txdetail_tron.html"
	addressChainExtraTemplate     = templatesDir + "/address_chainextra.html"
	addressChainExtraTronTemplate = templatesDir + "/address_chainextra_tron.html"
)

const (
	_ = iota
	apiV1
	apiV2
)

// PublicServer provides public http server functionality
type PublicServer struct {
	htmlTemplates[TemplateData]
	binding             string
	certFiles           string
	websocket           *WebsocketServer
	serveMux            *http.ServeMux
	restLimiter         *restUIRateLimiter
	https               *http.Server
	db                  *db.RocksDB
	txCache             *db.TxCache
	chain               bchain.BlockChain
	chainParser         bchain.BlockChainParser
	mempool             bchain.Mempool
	api                 *api.Worker
	explorerURL         string
	internalExplorer    bool
	is                  *common.InternalState
	fiatRates           *fiat.FiatRates
	useSatsAmountFormat bool
	isFullInterface     bool
}

// NewPublicServer creates new public server http interface to blockbook and returns its handle
// only basic functionality is mapped, to map all functions, call
func NewPublicServer(binding string, certFiles string, db *db.RocksDB, chain bchain.BlockChain, mempool bchain.Mempool, txCache *db.TxCache, explorerURL string, metrics *common.Metrics, is *common.InternalState, fiatRates *fiat.FiatRates, debugMode bool) (*PublicServer, error) {

	api, err := api.NewWorker(db, chain, mempool, txCache, metrics, is, fiatRates)
	if err != nil {
		return nil, err
	}

	websocket, err := NewWebsocketServer(db, chain, mempool, txCache, metrics, is, fiatRates)
	if err != nil {
		return nil, err
	}

	addr, path := splitBinding(binding)
	serveMux := http.NewServeMux()
	restLimiter, err := newRestUIRateLimiter(is.GetNetwork(), metrics)
	if err != nil {
		return nil, err
	}
	handler := http.Handler(serveMux)
	if restLimiter != nil {
		// the base path must be derived exactly like the route registrations in
		// ConnectFullPublicInterface (raw concatenation, not publicPath), so the
		// limiter covers the same paths the mux actually serves for every
		// binding shape. The limiter governs all dynamic routes under path (the
		// explorer UI pages and the REST API) under one shared per-client budget
		handler = restLimiter.wrapPublic(handler, path)
	}
	https := &http.Server{
		Addr:    addr,
		Handler: handler,
		// Bound slow request reads and idle keep-alive connections (see timeouts.go)
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpPublicWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    httpMaxHeaderBytes,
	}

	s := &PublicServer{
		htmlTemplates: htmlTemplates[TemplateData]{
			metrics: metrics,
			debug:   debugMode,
		},
		binding:             binding,
		certFiles:           certFiles,
		serveMux:            serveMux,
		restLimiter:         restLimiter,
		https:               https,
		api:                 api,
		websocket:           websocket,
		db:                  db,
		txCache:             txCache,
		chain:               chain,
		chainParser:         chain.GetChainParser(),
		mempool:             mempool,
		explorerURL:         explorerURL,
		internalExplorer:    explorerURL == "",
		is:                  is,
		fiatRates:           fiatRates,
		useSatsAmountFormat: chain.GetChainParser().GetChainType() == bchain.ChainBitcoinType && chain.GetChainParser().AmountDecimals() == 8,
	}
	s.htmlTemplates.newTemplateData = s.newTemplateData
	s.htmlTemplates.newTemplateDataWithError = s.newTemplateDataWithError
	s.htmlTemplates.parseTemplates = s.parseTemplates
	s.htmlTemplates.postHtmlTemplateHandler = s.postHtmlTemplateHandler
	s.templates = s.parseTemplates()

	// map only basic functions, the rest is enabled by method MapFullPublicInterface
	serveMux.Handle(publicPath(path, "favicon.ico"), prefixedStaticFileServer(publicPath(path, "")))
	staticPath := publicPath(path, "static") + "/"
	serveMux.Handle(staticPath, prefixedStaticFileServer(staticPath))
	apiDocsPath := publicPath(path, "api-docs")
	serveMux.HandleFunc(apiDocsPath, s.apiDocsHandler(path))
	serveMux.HandleFunc(apiDocsPath+"/", s.apiDocsHandler(path))
	serveMux.HandleFunc(publicPath(path, "openapi.yaml"), s.openAPISpecHandler)
	// index pages match only their exact paths; the subtree patterns catch every unmatched path
	serveMux.HandleFunc(publicPath(path, "{$}"), s.htmlTemplateHandler(s.explorerIndex))
	serveMux.HandleFunc(publicPath(path, "api/{$}"), s.jsonHandler(s.apiIndex, apiV2))
	serveMux.HandleFunc(publicPath(path, "api/v1/{$}"), s.jsonHandler(s.apiIndex, apiV2))
	serveMux.HandleFunc(publicPath(path, "api/v2/{$}"), s.jsonHandler(s.apiIndex, apiV2))
	serveMux.HandleFunc(path, s.htmlTemplateHandler(s.explorerNotFound))
	serveMux.HandleFunc(path+"api/", s.jsonHandler(s.apiNotFound, apiV2))

	return s, nil
}

// Run starts the server
func (s *PublicServer) Run() error {
	if s.certFiles == "" {
		glog.Info("public server: starting to listen on http://", s.https.Addr)
		return s.https.ListenAndServe()
	}
	glog.Info("public server starting to listen on https://", s.https.Addr)
	return s.https.ListenAndServeTLS(fmt.Sprint(s.certFiles, ".crt"), fmt.Sprint(s.certFiles, ".key"))
}

// ConnectFullPublicInterface enables complete public functionality
func (s *PublicServer) ConnectFullPublicInterface() {
	serveMux := s.serveMux
	_, path := splitBinding(s.binding)
	// support for test pages
	serveMux.Handle(publicPath(path, "test-websocket.html"), prefixedStaticFileServer(publicPath(path, "")))
	if s.internalExplorer {
		// internal explorer handlers
		serveMux.HandleFunc(path+"tx/", s.htmlTemplateHandler(s.explorerTx))
		serveMux.HandleFunc(path+"address/", s.htmlTemplateHandler(s.explorerAddress))
		serveMux.HandleFunc(path+"xpub/", s.htmlTemplateHandler(s.explorerXpub))
		serveMux.HandleFunc(path+"search/", s.htmlTemplateHandler(s.explorerSearch))
		serveMux.HandleFunc(path+"blocks", s.htmlTemplateHandler(s.explorerBlocks))
		serveMux.HandleFunc(path+"block/", s.htmlTemplateHandler(s.explorerBlock))
		serveMux.HandleFunc(path+"spending/", s.htmlTemplateHandler(s.explorerSpendingTx))
		serveMux.HandleFunc(path+"sendtx", s.htmlTemplateHandler(s.explorerSendTx))
		serveMux.HandleFunc(path+"mempool", s.htmlTemplateHandler(s.explorerMempool))
		if s.chainParser.GetChainType() == bchain.ChainEthereumType {
			serveMux.HandleFunc(path+"nft/", s.htmlTemplateHandler(s.explorerNftDetail))
		}
		if s.is.IsBCH() {
			serveMux.HandleFunc(path+"token/", s.htmlTemplateHandler(s.explorerBcashToken))
			serveMux.HandleFunc(path+"nft/", s.htmlTemplateHandler(s.explorerNftDetail))
		}
	} else {
		// redirect to wallet requests for tx and address, possibly to external site
		serveMux.HandleFunc(path+"tx/", s.txRedirect)
		serveMux.HandleFunc(path+"address/", s.addressRedirect)
	}
	// API calls
	// default api without version can be changed to different version at any time
	// use versioned api for stability

	var apiDefault int
	// ethereum supports only api V2
	if s.chainParser.GetChainType() == bchain.ChainEthereumType {
		apiDefault = apiV2
	} else {
		apiDefault = apiV1
		// legacy v1 format
		serveMux.HandleFunc(path+"api/v1/block-index/", s.jsonHandler(s.apiBlockIndex, apiV1))
		serveMux.HandleFunc(path+"api/v1/tx-specific/", s.jsonHandler(s.apiTxSpecific, apiV1))
		serveMux.HandleFunc(path+"api/v1/tx/", s.jsonHandler(s.apiTx, apiV1))
		serveMux.HandleFunc(path+"api/v1/address/", s.jsonHandler(s.apiAddress, apiV1))
		serveMux.HandleFunc(path+"api/v1/utxo/", s.jsonHandler(s.apiUtxo, apiV1))
		serveMux.HandleFunc(path+"api/v1/block/", s.jsonHandler(s.apiBlock, apiV1))
		serveMux.HandleFunc(path+"api/v1/sendtx/", s.sendTxHandler(apiV1))
		serveMux.HandleFunc(path+"api/v1/estimatefee/", s.jsonHandler(s.apiEstimateFee, apiV1))
	}
	serveMux.HandleFunc(path+"api/block-index/", s.jsonHandler(s.apiBlockIndex, apiDefault))
	serveMux.HandleFunc(path+"api/block-filters/", s.jsonHandler(s.apiBlockFilters, apiDefault))
	serveMux.HandleFunc(path+"api/tx-specific/", s.jsonHandler(s.apiTxSpecific, apiDefault))
	serveMux.HandleFunc(path+"api/tx/", s.jsonHandler(s.apiTx, apiDefault))
	serveMux.HandleFunc(path+"api/rawtx/", s.jsonHandler(s.apiRawTx, apiDefault))
	serveMux.HandleFunc(path+"api/address/", s.jsonHandler(s.apiAddress, apiDefault))
	serveMux.HandleFunc(path+"api/contract/", s.jsonHandler(s.apiContract, apiDefault))
	serveMux.HandleFunc(path+"api/xpub/", s.jsonHandler(s.apiXpub, apiDefault))
	serveMux.HandleFunc(path+"api/utxo/", s.jsonHandler(s.apiUtxo, apiDefault))
	serveMux.HandleFunc(path+"api/block/", s.jsonHandler(s.apiBlock, apiDefault))
	serveMux.HandleFunc(path+"api/rawblock/", s.jsonHandler(s.apiBlockRaw, apiDefault))
	serveMux.HandleFunc(path+"api/sendtx/", s.sendTxHandler(apiDefault))
	serveMux.HandleFunc(path+"api/estimatefee/", s.jsonHandler(s.apiEstimateFee, apiDefault))
	serveMux.HandleFunc(path+"api/balancehistory/", s.jsonHandler(s.apiBalanceHistory, apiDefault))
	// v2 format
	serveMux.HandleFunc(path+"api/v2/block-index/", s.jsonHandler(s.apiBlockIndex, apiV2))
	serveMux.HandleFunc(path+"api/v2/block-filters/", s.jsonHandler(s.apiBlockFilters, apiV2))
	serveMux.HandleFunc(path+"api/v2/tx-specific/", s.jsonHandler(s.apiTxSpecific, apiV2))
	serveMux.HandleFunc(path+"api/v2/tx/", s.jsonHandler(s.apiTx, apiV2))
	serveMux.HandleFunc(path+"api/v2/address/", s.jsonHandler(s.apiAddress, apiV2))
	serveMux.HandleFunc(path+"api/v2/contract/", s.jsonHandler(s.apiContract, apiV2))
	serveMux.HandleFunc(path+"api/v2/xpub/", s.jsonHandler(s.apiXpub, apiV2))
	serveMux.HandleFunc(path+"api/v2/utxo/", s.jsonHandler(s.apiUtxo, apiV2))
	serveMux.HandleFunc(path+"api/v2/block/", s.jsonHandler(s.apiBlock, apiV2))
	serveMux.HandleFunc(path+"api/v2/rawblock/", s.jsonHandler(s.apiBlockRaw, apiDefault))
	serveMux.HandleFunc(path+"api/v2/sendtx/", s.sendTxHandler(apiV2))
	serveMux.HandleFunc(path+"api/v2/estimatefee/", s.jsonHandler(s.apiEstimateFee, apiV2))
	serveMux.HandleFunc(path+"api/v2/feestats/", s.jsonHandler(s.apiFeeStats, apiV2))
	serveMux.HandleFunc(path+"api/v2/balancehistory/", s.jsonHandler(s.apiBalanceHistory, apiDefault))
	serveMux.HandleFunc(path+"api/v2/tickers/", s.jsonHandler(s.apiTickers, apiV2))
	serveMux.HandleFunc(path+"api/v2/multi-tickers/", s.jsonHandler(s.apiMultiTickers, apiV2))
	serveMux.HandleFunc(path+"api/v2/tickers-list/", s.jsonHandler(s.apiAvailableVsCurrencies, apiV2))
	// websocket interface
	serveMux.Handle(path+"websocket", s.websocket.GetHandler())
	s.isFullInterface = true
}

// IsFullInterface reports whether full public functionality is already enabled.
func (s *PublicServer) IsFullInterface() bool {
	return s.isFullInterface
}

// Close closes the server
func (s *PublicServer) Close() error {
	glog.Infof("public server: closing")
	return s.https.Close()
}

// Shutdown shuts down the server. http.Server.Shutdown does not drain
// hijacked WebSocket connections, so after the HTTP listener stops we also
// drain the WebSocket server's in-flight DB-touching goroutines; otherwise a
// long getAccountInfo can race rocksdb_close in cgo and SIGSEGV the process.
func (s *PublicServer) Shutdown(ctx context.Context) error {
	glog.Infof("public server: shutdown")
	httpErr := s.https.Shutdown(ctx)
	wsErr := s.websocket.Shutdown(ctx)
	if httpErr != nil {
		return httpErr
	}
	return wsErr
}

// OnNewBlock notifies users subscribed to bitcoind/hashblock about new block
func (s *PublicServer) OnNewBlock(block *bchain.Block) {
	s.websocket.OnNewBlock(block)
}

// OnNewFiatRatesTicker notifies users subscribed to bitcoind/fiatrates about new ticker
func (s *PublicServer) OnNewFiatRatesTicker(ticker *common.CurrencyRatesTicker) {
	s.websocket.OnNewFiatRatesTicker(ticker)
}

// OnNewTx notifies users subscribed to notification about new tx
func (s *PublicServer) OnNewTx(tx *bchain.MempoolTx) {
	s.websocket.OnNewTx(tx)
}

func (s *PublicServer) txRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, joinURL(s.explorerURL, r.URL.Path), http.StatusFound)
	s.metrics.ExplorerViews.With(common.Labels{"action": "tx-redirect"}).Inc()
}

func (s *PublicServer) addressRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, joinURL(s.explorerURL, r.URL.Path), http.StatusFound)
	s.metrics.ExplorerViews.With(common.Labels{"action": "address-redirect"}).Inc()
}

func (s *PublicServer) apiDocsHandler(basePath string) http.HandlerFunc {
	docsPath := publicPath(basePath, "api-docs")
	specPath := docsPath + "/openapi.yaml"
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case docsPath:
			if !allowGetOrHead(w, r) {
				return
			}
			http.Redirect(w, r, docsPath+"/", http.StatusMovedPermanently)
		case docsPath + "/":
			s.serveAPIDocs(w, r)
		case specPath:
			s.openAPISpecHandler(w, r)
		default:
			setOpenAPISecurityHeaders(w, "text/plain; charset=utf-8", false)
			http.NotFound(w, r)
		}
	}
}

func (s *PublicServer) serveAPIDocs(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	if s.metrics != nil {
		s.metrics.ExplorerViews.With(common.Labels{"action": "api-docs"}).Inc()
	}
	serveStaticContent(w, r, apiDocsIndexFile, "text/html; charset=utf-8", true)
}

func (s *PublicServer) openAPISpecHandler(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	if s.metrics != nil {
		s.metrics.ExplorerViews.With(common.Labels{"action": "openapi-spec"}).Inc()
	}
	serveStaticContent(w, r, openAPIFile, "application/yaml; charset=utf-8", false)
}

func serveStaticContent(w http.ResponseWriter, r *http.Request, filename string, contentType string, allowSwaggerAssets bool) {
	body, err := os.ReadFile(filename)
	if err != nil {
		glog.Errorf("serve %s: %v", filename, err)
		setOpenAPISecurityHeaders(w, "text/plain; charset=utf-8", allowSwaggerAssets)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	setOpenAPISecurityHeaders(w, contentType, allowSwaggerAssets)
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(body); err != nil && !clientGone(r, err) {
		glog.Warning("write response ", err)
	}
}

// clientGone reports whether a response write failed because the client disconnected.
func clientGone(r *http.Request, err error) bool {
	return r.Context().Err() != nil || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, net.ErrClosed)
}

func allowGetOrHead(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	setOpenAPISecurityHeaders(w, "text/plain; charset=utf-8", false)
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}

func setOpenAPISecurityHeaders(w http.ResponseWriter, contentType string, allowSwaggerAssets bool) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Permissions-Policy", "camera=(), geolocation=(), microphone=(), payment=(), usb=()")
	if allowSwaggerAssets {
		w.Header().Set("Content-Security-Policy", getSwaggerContentSecurityPolicy())
	} else {
		w.Header().Set("Content-Security-Policy", getOpenAPISpecContentSecurityPolicy())
	}
}

func prefixedStaticFileServer(prefix string) http.Handler {
	return http.StripPrefix(prefix, http.FileServer(http.Dir("./static/")))
}

func splitBinding(binding string) (addr string, path string) {
	i := strings.Index(binding, "/")
	if i >= 0 {
		return binding[0:i], binding[i:]
	}
	return binding, "/"
}

func publicPath(basePath string, item string) string {
	if basePath == "/" {
		return "/" + item
	}
	return strings.TrimRight(basePath, "/") + "/" + item
}

func joinURL(base string, part string) string {
	if len(base) > 0 {
		if len(base) > 0 && base[len(base)-1] == '/' && len(part) > 0 && part[0] == '/' {
			return base + part[1:]
		}
		return base + part
	}
	return part
}

func getFunctionName(i interface{}) string {
	name := runtime.FuncForPC(reflect.ValueOf(i).Pointer()).Name()
	start := strings.LastIndex(name, ".")
	end := strings.LastIndex(name, "-")
	if start > 0 && end > start {
		name = name[start+1 : end]
	}
	return name
}

func (s *PublicServer) newTemplateData(r *http.Request) *TemplateData {
	t := &TemplateData{
		CoinName:              s.is.Coin,
		CoinShortcut:          s.is.CoinShortcut,
		CoinLabel:             s.is.CoinLabel,
		ChainType:             s.chainParser.GetChainType(),
		InternalExplorer:      s.internalExplorer && !s.is.GetInitialSync(),
		TOSLink:               api.Text.TOSLink,
		TxIOCollapseThreshold: txIOCollapseThresholdAggregate,
	}
	t.CashTokenName = bchain.CashTokenStandard
	if t.ChainType == bchain.ChainEthereumType {
		t.FungibleTokenName = bchain.EthereumTokenStandardMap[bchain.FungibleToken]
		t.NonFungibleTokenName = bchain.EthereumTokenStandardMap[bchain.NonFungibleToken]
		t.MultiTokenName = bchain.EthereumTokenStandardMap[bchain.MultiToken]
	}
	if !s.debug {
		t.Minified = ".min.6"
	}
	if s.is.HasFiatRates {
		// get the secondary coin and if it should be shown either from query parameters "secondary" and "use_secondary"
		// or from the cookie "secondary_coin" in the format secondary=use_secondary, for example EUR=true
		// the query parameters take precedence over the cookie
		var cookieSecondary string
		var cookieUseSecondary bool
		cookie, _ := r.Cookie(secondaryCoinCookieName)
		if cookie != nil {
			a := strings.Split(cookie.Value, "=")
			if len(a) == 2 {
				cookieSecondary = a[0]
				cookieUseSecondary, _ = strconv.ParseBool(a[1])
			}
		}
		secondary := strings.ToLower(r.URL.Query().Get("secondary"))
		if secondary == "" {
			if cookieSecondary != "" {
				secondary = strings.ToLower(cookieSecondary)
			} else {
				secondary = "usd"
			}
		}
		ticker := s.fiatRates.GetCurrentTicker(secondary, "")
		if ticker == nil && secondary != "usd" {
			secondary = "usd"
			ticker = s.fiatRates.GetCurrentTicker(secondary, "")
		}
		if ticker != nil {
			t.SecondaryCoin = strings.ToUpper(secondary)
			t.CurrentSecondaryCoinRate = float64(ticker.Rates[secondary])
			t.CurrentTicker = ticker
			t.SecondaryCurrencies = make([]string, 0, len(ticker.Rates))
			for k := range ticker.Rates {
				t.SecondaryCurrencies = append(t.SecondaryCurrencies, strings.ToUpper(k))
			}
			sort.Strings(t.SecondaryCurrencies) // sort to get deterministic results
			t.UseSecondaryCoin, _ = strconv.ParseBool(r.URL.Query().Get("use_secondary"))
			if !t.UseSecondaryCoin {
				t.UseSecondaryCoin = cookieUseSecondary
			}
		}
	}
	return t
}

func (s *PublicServer) newTemplateDataWithError(error *api.APIError, r *http.Request) *TemplateData {
	td := s.newTemplateData(r)
	td.Error = error
	return td
}

const (
	indexTpl = iota + errorInternalTpl + 1
	txTpl
	addressTpl
	xpubTpl
	blocksTpl
	blockTpl
	sendTransactionTpl
	mempoolTpl
	nftDetailTpl
	bcashTokenTpl
	bcashNftDetailTpl

	publicTplCount
)

// TemplateData is used to transfer data to the templates
type TemplateData struct {
	CoinName                 string
	CoinShortcut             string
	CoinLabel                string
	InternalExplorer         bool
	ChainType                bchain.ChainType
	FungibleTokenName        bchain.TokenStandardName
	NonFungibleTokenName     bchain.TokenStandardName
	MultiTokenName           bchain.TokenStandardName
	CashTokenName            bchain.TokenStandardName
	Address                  *api.Address
	AddrStr                  string
	Tx                       *api.Tx
	Error                    *api.APIError
	Blocks                   *api.Blocks
	Block                    *api.Block
	Info                     *api.SystemInfo
	MempoolTxids             *api.MempoolTxids
	Page                     int
	PrevPage                 int
	NextPage                 int
	PagingRange              []int
	PageParams               template.URL
	Minified                 string
	TOSLink                  string
	SendTxHex                string
	Status                   string
	NonZeroBalanceTokens     bool
	TokenId                  string
	URI                      string
	ContractInfo             *bchain.ContractInfo
	SecondaryCoin            string
	UseSecondaryCoin         bool
	CurrentSecondaryCoinRate float64
	CurrentTicker            *common.CurrencyRatesTicker
	SecondaryCurrencies      []string
	TxDate                   string
	TxSecondaryCoinRate      float64
	TxTicker                 *common.CurrencyRatesTicker
	TxIOCollapseThreshold    int
	Category                 string
	Commitment               string
	Name                     string
	Symbol                   string
	Description              string
	Decimals                 int
	Commitments              []string
	CategoryName             string
	ImageURL                 string
	Nfts                     map[string]api.Nft
	contractRates            map[contractRateKey]contractRate
}

type contractRateKey struct {
	contract string
	day      string
}

type contractRate struct {
	rate  float64
	found bool
}

// contractBaseRate memoizes GetContractBaseRate per page, keyed by TxDate (the day of the stored daily ticker),
// so the DB fallback runs once per contract and day instead of once per token transfer row.
// A nil TxTicker is not memoized: amountSpan may still set it, with TxDate, for later rows of the same day.
// The lookup is a parameter so the memo can be tested without a Worker.
func (td *TemplateData) contractBaseRate(contract string, lookup func(ticker *common.CurrencyRatesTicker, token string, timestamp int64) (float64, bool)) (float64, bool) {
	if td.TxTicker == nil {
		return 0, false
	}
	key := contractRateKey{contract: contract, day: td.TxDate}
	if r, ok := td.contractRates[key]; ok {
		return r.rate, r.found
	}
	rate, found := lookup(td.TxTicker, contract, td.Tx.Blocktime)
	if td.contractRates == nil {
		td.contractRates = make(map[contractRateKey]contractRate)
	}
	td.contractRates[key] = contractRate{rate: rate, found: found}
	return rate, found
}

func defaultTxTemplate(chainType bchain.ChainType) string {
	if chainType == bchain.ChainEthereumType {
		return txEthereumTypeTemplate
	}
	return txBitcoinTypeTemplate
}

func resolveTxTemplate(chainType bchain.ChainType, coinShortcut string) string {
	if strings.EqualFold(strings.TrimSpace(coinShortcut), "TRX") {
		return txTronTemplate
	}
	return defaultTxTemplate(chainType)
}

func defaultTxDetailTemplate(chainType bchain.ChainType) string {
	if chainType == bchain.ChainEthereumType {
		return txEthereumTypeDetailTemplate
	}
	return txBitcoinTypeDetailTemplate
}

func resolveTxDetailTemplate(chainType bchain.ChainType, coinShortcut string) string {
	if strings.EqualFold(strings.TrimSpace(coinShortcut), "TRX") {
		return txTronDetailTemplate
	}
	return defaultTxDetailTemplate(chainType)
}

func resolveAddressChainExtraTemplate(coinShortcut string) string {
	if strings.EqualFold(strings.TrimSpace(coinShortcut), "TRX") {
		return addressChainExtraTronTemplate
	}
	return addressChainExtraTemplate
}

func (s *PublicServer) parseTemplates() []*template.Template {
	templateFuncMap := template.FuncMap{
		"timeSpan":                 timeSpan,
		"relativeTime":             relativeTime,
		"unixTimeSpan":             unixTimeSpan,
		"amountSpan":               s.amountSpan,
		"tokenAmountSpan":          s.tokenAmountSpan,
		"amountSatsSpan":           s.amountSatsSpan,
		"formattedAmountSpan":      s.formattedAmountSpan,
		"summaryValuesSpan":        s.summaryValuesSpan,
		"bcashToken":               s.bcashToken,
		"addressAlias":             addressAlias,
		"addressAliasSpan":         addressAliasSpan,
		"formatAmount":             s.formatAmount,
		"formatAmountWithDecimals": formatAmountWithDecimals,
		"formatInt64":              formatInt64,
		"formatInt":                formatInt,
		"formatUint32":             formatUint32,
		"formatBigInt":             formatBigInt,
		"setTxToTemplateData":      setTxToTemplateData,
		"feePerByte":               feePerByte,
		"isOwnAddress":             isOwnAddress,
		"toJSON":                   toJSON,
		"tokenTransfersCount":      tokenTransfersCount,
		"tokenCount":               tokenCount,
		"hasPrefix":                strings.HasPrefix,
		"jsStr":                    jsStr,
	}
	applyTemplateFuncs(templateFuncMap)
	var createTemplate func(filenames ...string) *template.Template
	if s.debug {
		createTemplate = func(filenames ...string) *template.Template {
			if len(filenames) == 0 {
				panic("Missing templates")
			}
			return template.Must(template.New(filepath.Base(filenames[0])).Funcs(templateFuncMap).ParseFiles(filenames...))
		}
	} else {
		createTemplate = func(filenames ...string) *template.Template {
			if len(filenames) == 0 {
				panic("Missing templates")
			}
			t := template.New(filepath.Base(filenames[0])).Funcs(templateFuncMap)
			for _, filename := range filenames {
				b, err := os.ReadFile(filename)
				if err != nil {
					panic(err)
				}
				// perform very simple minification - replace leading spaces used as formatting and new lines
				r := regexp.MustCompile(`\n\s*`)
				b = r.ReplaceAll(b, []byte{})
				s := string(b)
				name := filepath.Base(filename)
				var tt *template.Template
				if name == t.Name() {
					tt = t
				} else {
					tt = t.New(name)
				}
				_, err = tt.Parse(s)
				if err != nil {
					panic(err)
				}
			}
			return t
		}
	}
	t := make([]*template.Template, publicTplCount)
	txTemplate := resolveTxTemplate(s.chainParser.GetChainType(), s.is.CoinShortcut)
	txDetailTemplate := resolveTxDetailTemplate(s.chainParser.GetChainType(), s.is.CoinShortcut)
	resolvedAddressChainExtraTemplate := resolveAddressChainExtraTemplate(s.is.CoinShortcut)
	t[errorTpl] = createTemplate("./static/templates/error.html", "./static/templates/base.html")
	t[errorInternalTpl] = createTemplate("./static/templates/error.html", "./static/templates/base.html")
	t[indexTpl] = createTemplate("./static/templates/index.html", "./static/templates/base.html")
	t[blocksTpl] = createTemplate("./static/templates/blocks.html", "./static/templates/paging.html", "./static/templates/base.html")
	t[sendTransactionTpl] = createTemplate("./static/templates/sendtx.html", "./static/templates/base.html")
	if s.chainParser.GetChainType() == bchain.ChainEthereumType {
		t[txTpl] = createTemplate(txTemplate, txDetailTemplate, "./static/templates/base.html")
		t[addressTpl] = createTemplate("./static/templates/address.html", resolvedAddressChainExtraTemplate, txDetailTemplate, "./static/templates/paging.html", "./static/templates/base.html")
		t[blockTpl] = createTemplate("./static/templates/block.html", txDetailTemplate, "./static/templates/paging.html", "./static/templates/base.html")
		t[nftDetailTpl] = createTemplate("./static/templates/tokenDetail.html", "./static/templates/base.html")
	} else {
		t[txTpl] = createTemplate(txTemplate, txDetailTemplate, "./static/templates/base.html")
		t[addressTpl] = createTemplate("./static/templates/address.html", resolvedAddressChainExtraTemplate, txDetailTemplate, "./static/templates/paging.html", "./static/templates/base.html")
		t[blockTpl] = createTemplate("./static/templates/block.html", txDetailTemplate, "./static/templates/paging.html", "./static/templates/base.html")
		if s.is.IsBCH() {
			t[bcashTokenTpl] = createTemplate("./static/templates/bcashToken.html", txDetailTemplate, "./static/templates/paging.html", "./static/templates/base.html")
			t[bcashNftDetailTpl] = createTemplate("./static/templates/bcashTokenDetail.html", "./static/templates/base.html")
		}
	}
	t[xpubTpl] = createTemplate("./static/templates/xpub.html", "./static/templates/txdetail.html", "./static/templates/paging.html", "./static/templates/base.html")
	t[mempoolTpl] = createTemplate("./static/templates/mempool.html", "./static/templates/paging.html", "./static/templates/base.html")
	return t
}

func (s *PublicServer) postHtmlTemplateHandler(data *TemplateData, w http.ResponseWriter, r *http.Request) {
	// // if SecondaryCoin is specified, set secondary_coin cookie
	if data != nil && data.SecondaryCoin != "" {
		http.SetCookie(w, &http.Cookie{Name: secondaryCoinCookieName, Value: data.SecondaryCoin + "=" + strconv.FormatBool(data.UseSecondaryCoin), Path: "/"})
	}

}

func (s *PublicServer) formatAmount(a *api.Amount) string {
	if a == nil {
		return "0"
	}
	return s.chainParser.AmountToDecimalString((*big.Int)(a))
}

func (s *PublicServer) amountSpan(a *api.Amount, td *TemplateData, classes string) template.HTML {
	primary := s.formatAmount(a)
	var rv strings.Builder
	appendAmountWrapperSpan(&rv, primary, td.CoinShortcut, classes)
	if s.useSatsAmountFormat {
		appendAmountSpanBitcoinType(&rv, "prim-amt", primary, td.CoinShortcut, "")
	} else {
		appendAmountSpan(&rv, "prim-amt", primary, td.CoinShortcut, "")
	}
	if td.SecondaryCoin != "" {
		p, err := strconv.ParseFloat(primary, 64)
		if err == nil {
			currentSecondary := formatSecondaryAmount(p*td.CurrentSecondaryCoinRate, td)
			txSecondary := ""
			// if tx is specified, compute secondary amount is at the time of tx and amount with current rate is returned with class "csec-amt"
			if td.Tx != nil {
				if td.TxTicker == nil {
					date := time.Unix(td.Tx.Blocktime, 0).UTC()
					secondary := strings.ToLower(td.SecondaryCoin)
					var ticker *common.CurrencyRatesTicker
					tickers, err := s.fiatRates.GetTickersForTimestamps([]int64{int64(td.Tx.Blocktime)}, "", "")
					if err == nil && tickers != nil && len(*tickers) > 0 {
						ticker = (*tickers)[0]
					}
					if ticker != nil {
						td.TxSecondaryCoinRate = float64(ticker.Rates[secondary])
						// the ticker is from the midnight, valid for the whole day before
						td.TxDate = date.Add(-1 * time.Second).Format("2006-01-02")
						td.TxTicker = ticker
					}
				}
				if td.TxSecondaryCoinRate != 0 {
					txSecondary = formatSecondaryAmount(p*td.TxSecondaryCoinRate, td)
				}
			}
			if txSecondary != "" {
				appendAmountSpan(&rv, "sec-amt", txSecondary, td.SecondaryCoin, td.TxDate)
				appendAmountSpan(&rv, "csec-amt", currentSecondary, td.SecondaryCoin, "")
			} else {
				appendAmountSpan(&rv, "sec-amt", currentSecondary, td.SecondaryCoin, "")
			}
		}
	}
	rv.WriteString("</span>")
	return template.HTML(rv.String())
}

func (s *PublicServer) amountSatsSpan(a *api.Amount, td *TemplateData, classes string) template.HTML {
	var sats string
	if s.chainParser.GetChainType() == bchain.ChainEthereumType {
		sats = a.DecimalString(9) // Gwei
	} else {
		sats = a.String()
	}
	var rv strings.Builder
	rv.WriteString(`<span`)
	if classes != "" {
		rv.WriteString(` class="`)
		rv.WriteString(classes)
		rv.WriteString(`"`)
	}
	rv.WriteString(` cc="`)
	rv.WriteString(sats)
	rv.WriteString(`">`)
	appendAmountSpan(&rv, "", sats, "", "")
	rv.WriteString("</span>")
	return template.HTML(rv.String())
}

func (s *PublicServer) tokenAmountSpan(t *api.TokenTransfer, td *TemplateData, classes string) template.HTML {
	primary := formatAmountWithDecimals(t.Value, t.Decimals)
	var rv strings.Builder
	appendAmountWrapperSpan(&rv, primary, t.Symbol, classes)
	appendAmountSpan(&rv, "prim-amt", primary, t.Symbol, "")
	if td.SecondaryCoin != "" {
		var currentBase, currentSecondary, txBase, txSecondary string
		p, err := strconv.ParseFloat(primary, 64)
		if err == nil {
			if td.CurrentTicker != nil {
				// get rate from current ticker
				baseRateCurrent, found := td.CurrentTicker.GetTokenRate(t.Contract)
				if found {
					base := p * float64(baseRateCurrent)
					currentBase = strconv.FormatFloat(base, 'f', 6, 64)
					currentSecondary = formatSecondaryAmount(base*td.CurrentSecondaryCoinRate, td)
					// get the historical rate only if current rate exist
					// it is very costly to search in DB in vain for a rate for token for which there are no exchange rates
					baseRate, found := td.contractBaseRate(t.Contract, s.api.GetContractBaseRate)
					if found {
						base := p * baseRate
						txBase = strconv.FormatFloat(base, 'f', 6, 64)
						txSecondary = formatSecondaryAmount(base*td.TxSecondaryCoinRate, td)
					}
				}
			}
		}
		if txBase != "" {
			appendAmountSpan(&rv, "base-amt", txBase, td.CoinShortcut, td.TxDate)
			if currentBase != "" {
				appendAmountSpan(&rv, "cbase-amt", currentBase, td.CoinShortcut, "")
			}
		} else if currentBase != "" {
			appendAmountSpan(&rv, "base-amt", currentBase, td.CoinShortcut, "")
		}
		if txSecondary != "" {
			appendAmountSpan(&rv, "sec-amt", txSecondary, td.SecondaryCoin, td.TxDate)
			if currentSecondary != "" {
				appendAmountSpan(&rv, "csec-amt", currentSecondary, td.SecondaryCoin, "")
			}
		} else if currentSecondary != "" {
			appendAmountSpan(&rv, "sec-amt", currentSecondary, td.SecondaryCoin, "")
		} else {
			appendAmountSpan(&rv, "sec-amt", "-", "", "")
		}
	}
	rv.WriteString("</span>")
	return template.HTML(rv.String())
}

func (s *PublicServer) formattedAmountSpan(a *api.Amount, d int, symbol string, td *TemplateData, classes string) template.HTML {
	if symbol == td.CoinShortcut {
		d = s.chainParser.AmountDecimals()
	}
	value := formatAmountWithDecimals(a, d)
	var rv strings.Builder
	appendAmountSpan(&rv, classes, value, symbol, "")
	return template.HTML(rv.String())
}

func (s *PublicServer) summaryValuesSpan(baseValue float64, secondaryValue float64, td *TemplateData) template.HTML {
	var rv strings.Builder
	if secondaryValue > 0 {
		appendAmountSpan(&rv, "", formatSecondaryAmount(secondaryValue, td), td.SecondaryCoin, "")
		if baseValue > 0 && s.chainParser.GetChainType() == bchain.ChainEthereumType {
			rv.WriteString(`<span class="base-value">(`)
			appendAmountSpan(&rv, "", strconv.FormatFloat(baseValue, 'f', 6, 64), td.CoinShortcut, "")
			rv.WriteString(")</span>")
		}
	} else {
		if baseValue > 0 {
			appendAmountSpan(&rv, "", strconv.FormatFloat(baseValue, 'f', 6, 64), td.CoinShortcut, "")
		} else {
			if td.SecondaryCoin != "" {
				rv.WriteString("-")
			}
		}
	}
	return template.HTML(rv.String())
}

/**
 * Given a 32-byte hex-encoded token category, return a deterministic hue and
 * saturation value to use in HSL colors representing the token category.
 * Usage: `hsl({{ tokenCategory2HueSaturation .Vout.TokenData.Category }}, 50%)`
 */
// see original implementation: https://github.com/sickpig/bch-rpc-explorer/blob/85aed82dcae5b22050f26184bde229fe60a958b9/app/utils.js#L812
func tokenCategory2HueSaturation(category string) string {
	// Decode hex string to bytes
	bin, err := hex.DecodeString(category)
	if err != nil || len(bin) != 32 {
		glog.Warningf("tokenCategory2HueSaturation: invalid category: %s", category)
		// return gray color for invalid category
		return "0,0%"
	}
	raw := big.NewFloat(1)
	tmp := new(big.Float)
	for _, b := range bin {
		tmp.SetUint64(uint64(b))
		raw.Mul(raw, tmp)
	}
	mod := new(big.Float).SetFloat64(36000)
	// big.Float does not have Mod, so use math.Mod on float64
	rawFloat64, _ := raw.Float64()
	modFloat64, _ := mod.Float64()
	raw = big.NewFloat(math.Mod(rawFloat64, modFloat64))

	hue := new(big.Float).Quo(raw, big.NewFloat(100))
	hueInt, _ := hue.Int64()

	satDiv := new(big.Float).Quo(raw, big.NewFloat(360))
	satAdd := new(big.Float).Add(satDiv, big.NewFloat(50))
	satMin := new(big.Float)
	if satAdd.Cmp(big.NewFloat(100)) > 0 {
		satMin.SetFloat64(100)
	} else {
		satMin.Copy(satAdd)
	}
	saturationInt, _ := satMin.Int64()

	return fmt.Sprintf("%d,%d%%", hueInt, saturationInt)
}

func (s *PublicServer) bcashToken(token *api.BcashToken) template.HTML {
	var rv strings.Builder
	if token != nil {
		categoryHex := html.EscapeString(token.Category)
		hueSat := tokenCategory2HueSaturation(token.Category)
		tokenColor := "hsl(" + hueSat + ",40%)"

		// outer div
		rv.WriteString(`<div class="token-info border-right" style="border-color: `)
		rv.WriteString(tokenColor)
		rv.WriteString(`;">`)

		// token category and amount
		rv.WriteString(`<div class="flex">`)

		hasAmount := token.Amount.AsInt64() != 0

		categoryName := categoryHex
		if token.Name != "" {
			categoryName = html.EscapeString(token.Name)
		}

		tokenCategoryImg := ""
		if token.Icon != "" {
			tokenCategoryImg = fmt.Sprintf(`<img onerror="this.style.display='none'" src="%s" alt="Token Icon" width="32px" height="32px"> `, html.EscapeString(token.Icon))
		}

		rv.WriteString(fmt.Sprintf(`<div class="ellipsis copyable flex-1" cc="%s" title="Token Category"><a href="/token/%s">%s%s</a></div>`, categoryHex, categoryHex, tokenCategoryImg, categoryName))

		rv.WriteString(`<div class="flex flex-1 w-half float-align-right justify-end" title="Token Amount">`)
		if hasAmount {
			rv.WriteString(formatAmountWithDecimals(&token.Amount, int(token.Decimals)))
		}
		rv.WriteString(`</div>`)
		rv.WriteString(`</div>`)

		// token nft capability and commitment
		if token.Nft != nil {
			commitmentHex := html.EscapeString(token.Nft.Commitment)
			rv.WriteString(`<div class="flex">`)

			rv.WriteString(`<div class="flex align-center flex-1" title="NFT Capability">`)
			if token.Nft.Capability != "none" {
				rv.WriteString(html.EscapeString(string(token.Nft.Capability)))
			}
			rv.WriteString(" nft")
			rv.WriteString(`</div>`)

			commitmentName := commitmentHex
			if token.Nft.Name != "" {
				commitmentName = html.EscapeString(token.Nft.Name)
			} else if commitmentHex == "" {
				commitmentName = "(empty)"
			}

			tokenIconImg := ""
			if token.Nft.Icon != "" {
				tokenIconImg = fmt.Sprintf(`<img onerror="this.style.display='none'" src="%s" alt="Token Icon" width="32px" height="32px"> `, html.EscapeString(token.Nft.Icon))
			}

			rv.WriteString(`<div class="flex flex-1 w-half float-align-right justify-end copyable" cc="`)
			rv.WriteString(commitmentHex)
			rv.WriteString(`" title="NFT Commitment">`)
			if tokenIconImg != "" {
				rv.WriteString(tokenIconImg)
			}
			rv.WriteString(fmt.Sprintf(`<a href="/nft/%s/%s">%s</a>`, categoryHex, commitmentHex, commitmentName))
			rv.WriteString(`</div>`)

			rv.WriteString(`</div>`)

		}
		// outer div end
		rv.WriteString(`</div>`)
	}
	return template.HTML(rv.String())
}

func formatSecondaryAmount(a float64, td *TemplateData) string {
	if td.SecondaryCoin == "BTC" || td.SecondaryCoin == "ETH" {
		return strconv.FormatFloat(a, 'f', 6, 64)
	}
	return strconv.FormatFloat(a, 'f', 2, 64)
}

func getAddressAlias(a string, td *TemplateData) *api.AddressAlias {
	var alias api.AddressAlias
	var found bool
	if td.Block != nil {
		alias, found = td.Block.AddressAliases[a]
	} else if td.Address != nil {
		alias, found = td.Address.AddressAliases[a]
	} else if td.Tx != nil {
		alias, found = td.Tx.AddressAliases[a]
	}
	if !found {
		return nil
	}
	return &alias
}

func addressAlias(a string, td *TemplateData) string {
	alias := getAddressAlias(a, td)
	if alias == nil {
		return ""
	}
	return alias.Alias
}

func addressAliasSpan(a string, td *TemplateData) template.HTML {
	var rv strings.Builder
	alias := getAddressAlias(a, td)
	if alias == nil {
		rv.WriteString(`<span class="copyable">`)
		rv.WriteString(html.EscapeString(a))
	} else {
		rv.WriteString(`<span class="copyable" cc="`)
		rv.WriteString(html.EscapeString(a))
		rv.WriteString(`" alias-type="`)
		rv.WriteString(html.EscapeString(alias.Type))
		rv.WriteString(`">`)
		rv.WriteString(html.EscapeString(alias.Alias))
	}
	rv.WriteString("</span>")
	return template.HTML(rv.String())
}

// called from template to support txdetail.html functionality
func setTxToTemplateData(td *TemplateData, tx *api.Tx) *TemplateData {
	td.Tx = tx
	// reset the TxTicker if different Blocktime
	if td.TxTicker != nil && td.TxTicker.Timestamp.Unix() != tx.Blocktime {
		td.TxSecondaryCoinRate = 0
		td.TxTicker = nil
	}
	return td
}

// feePerByte returns fee per vByte or Byte if vsize is unknown
func feePerByte(tx *api.Tx) string {
	if tx.FeesSat != nil {
		if tx.VSize > 0 {
			return fmt.Sprintf("%.2f sat/vByte", float64(tx.FeesSat.AsInt64())/float64(tx.VSize))
		}
		if tx.Size > 0 {
			return fmt.Sprintf("%.2f sat/Byte", float64(tx.FeesSat.AsInt64())/float64(tx.Size))
		}
	}
	return ""
}

// isOwnAddress returns true if the address is the one that is being shown in the explorer
func isOwnAddress(td *TemplateData, a string) bool {
	return a == td.AddrStr
}

// called from template, returns count of token transfers of given type in a tx
func tokenTransfersCount(tx *api.Tx, t bchain.TokenStandardName) int {
	count := 0
	for i := range tx.TokenTransfers {
		if tx.TokenTransfers[i].Standard == t {
			count++
		}
	}
	return count
}

// called from template, returns count of tokens in array of given type
func tokenCount(tokens []api.Token, t bchain.TokenStandardName) int {
	count := 0
	for i := range tokens {
		if tokens[i].Standard == t {
			count++
		}
	}
	return count
}

// jsStr renders s as a complete, quoted JS string literal for use in a JS expression context (e.g. inside <script>).
// json.Marshal also escapes <, >, & so the result is safe to embed in <script>; it never errors for a string input.
func jsStr(s string) template.JS {
	b, _ := json.Marshal(s)
	return template.JS(b)
}

func (s *PublicServer) explorerTx(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	var tx *api.Tx
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "tx"}).Inc()
	if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
		txid := r.URL.Path[i+1:]
		tx, err = s.api.GetTransaction(txid, false, true)
		if err != nil {
			return errorTpl, nil, err
		}
	}
	data := s.newTemplateData(r)
	data.Tx = tx
	data.TxIOCollapseThreshold = txIOCollapseThresholdTx
	return txTpl, data, nil
}

func (s *PublicServer) explorerSpendingTx(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	s.metrics.ExplorerViews.With(common.Labels{"action": "spendingtx"}).Inc()
	var err error
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) > 2 {
		tx := parts[len(parts)-2]
		n, ec := strconv.Atoi(parts[len(parts)-1])
		if ec == nil {
			spendingTx, err := s.api.GetSpendingTxid(tx, n)
			if err == nil && spendingTx != "" {
				http.Redirect(w, r, joinURL("/tx/", spendingTx), http.StatusFound)
				return noTpl, nil, nil
			}
		}
	}
	if err == nil {
		err = api.NewAPIError("Transaction not found", true)
	}
	return errorTpl, nil, err
}

func validateIntValue(val, defaultValue int, min int, max int) int {
	if val < min {
		return defaultValue
	}
	if max > 0 && val > max {
		return max
	}
	return val
}

func parseProtocolsQuery(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	protocols := make([]string, 0, len(values))
	for _, value := range values {
		for _, protocol := range strings.Split(value, ",") {
			protocol = strings.TrimSpace(protocol)
			if protocol != "" {
				protocols = append(protocols, protocol)
			}
		}
	}
	return protocols
}

// validateIntParam validates and sanitizes integer parameters from query strings
func validateIntParam(value string, defaultValue int, min int, max int) int {
	if value == "" {
		return defaultValue
	}
	val, err := strconv.Atoi(value)
	if err != nil {
		return defaultValue
	}
	return validateIntValue(val, defaultValue, min, max)
}

func sanitizePagingParams(page, pageSize, defaultPageSize, maxPageSize int) (int, int) {
	return sanitizePagingParamsWithMaxOffset(page, pageSize, defaultPageSize, maxPageSize, maxSafePagingOffset)
}

func sanitizeAccountPagingParams(page, pageSize, defaultPageSize, maxPageSize int) (int, int) {
	return sanitizePagingParamsWithMaxOffset(page, pageSize, defaultPageSize, maxPageSize, maxAccountHistoryPagingOffset)
}

func sanitizePagingParamsWithMaxOffset(page, pageSize, defaultPageSize, maxPageSize, maxPagingOffset int) (int, int) {
	page = validateIntValue(page, 0, 0, maxPageNumber)
	pageSize = validateIntValue(pageSize, defaultPageSize, 0, maxPageSize)
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	if page > 0 && pageSize > 0 && page > maxPagingOffset/pageSize {
		page = maxPagingOffset / pageSize
	}
	return page, pageSize
}

func (s *PublicServer) getAddressQueryParams(r *http.Request, accountDetails api.AccountDetails, maxPageSize int) (int, int, api.AccountDetails, *api.AddressFilter, string, int) {
	var voutFilter = api.AddressFilterVoutOff
	page := validateIntParam(r.URL.Query().Get("page"), 0, 0, maxPageNumber)
	pageSize := validateIntParam(r.URL.Query().Get("pageSize"), maxPageSize, 0, maxPageSize)
	page, pageSize = sanitizeAccountPagingParams(page, pageSize, maxPageSize, maxPageSize)
	from := validateIntParam(r.URL.Query().Get("from"), 0, 0, 10000000000)
	to := validateIntParam(r.URL.Query().Get("to"), 0, 0, 10000000000)

	filterParam := r.URL.Query().Get("filter")
	if len(filterParam) > 0 {
		if filterParam == "inputs" {
			voutFilter = api.AddressFilterVoutInputs
		} else if filterParam == "outputs" {
			voutFilter = api.AddressFilterVoutOutputs
		} else if v, ec := strconv.Atoi(filterParam); ec == nil && v >= 0 {
			voutFilter = v
		}
	}
	switch r.URL.Query().Get("details") {
	case "basic":
		accountDetails = api.AccountDetailsBasic
	case "tokens":
		accountDetails = api.AccountDetailsTokens
	case "tokenBalances":
		accountDetails = api.AccountDetailsTokenBalances
	case "txids":
		accountDetails = api.AccountDetailsTxidHistory
	case "txslight":
		accountDetails = api.AccountDetailsTxHistoryLight
	case "txs":
		accountDetails = api.AccountDetailsTxHistory
	}
	tokensToReturn := api.TokensToReturnNonzeroBalance
	switch r.URL.Query().Get("tokens") {
	case "derived":
		tokensToReturn = api.TokensToReturnDerived
	case "used":
		tokensToReturn = api.TokensToReturnUsed
	case "nonzero":
		tokensToReturn = api.TokensToReturnNonzeroBalance
	}
	// Validate gap: non-negative, reasonable max (gap limit typically small, maxGapValue)
	gap := validateIntParam(r.URL.Query().Get("gap"), 0, 0, maxGapValue)
	contract := r.URL.Query().Get("contract")
	withConfirmedNonce, _ := strconv.ParseBool(r.URL.Query().Get("confirmedNonce"))
	return page, pageSize, accountDetails, &api.AddressFilter{
		Vout:               voutFilter,
		TokensToReturn:     tokensToReturn,
		FromHeight:         uint32(from),
		ToHeight:           uint32(to),
		Contract:           contract,
		Protocols:          parseProtocolsQuery(r.URL.Query()["protocols"]),
		WithConfirmedNonce: withConfirmedNonce,
	}, filterParam, gap
}

func (s *PublicServer) explorerAddress(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	var addressParam string
	i := strings.LastIndexByte(r.URL.Path, '/')
	if i > 0 {
		addressParam = r.URL.Path[i+1:]
	}
	if len(addressParam) == 0 {
		return errorTpl, nil, api.NewAPIError("Missing address", true)
	}
	s.metrics.ExplorerViews.With(common.Labels{"action": "address"}).Inc()
	page, _, _, filter, filterParam, _ := s.getAddressQueryParams(r, api.AccountDetailsTxHistoryLight, txsOnPage)
	// do not allow details to be changed by query params
	data := s.newTemplateData(r)
	address, err := s.api.GetAddress(addressParam, page, txsOnPage, api.AccountDetailsTxHistoryLight, filter, strings.ToLower(data.SecondaryCoin))
	if err != nil {
		return errorTpl, nil, err
	}
	data.AddrStr = address.AddrStr
	data.Address = address
	data.Page = address.Page
	data.PagingRange, data.PrevPage, data.NextPage = getPagingRange(address.Page, address.TotalPages)
	if filterParam == "" && filter.Vout > -1 {
		filterParam = strconv.Itoa(filter.Vout)
	}
	if filterParam != "" {
		data.PageParams = template.URL("&filter=" + filterParam)
		data.Address.Filter = filterParam
	}
	return addressTpl, data, nil
}

func (s *PublicServer) explorerNftDetail(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 3 {
		return errorTpl, nil, api.NewAPIError("Missing parameters", true)
	}
	tokenId := parts[len(parts)-1]
	contract := parts[len(parts)-2]
	if s.chainParser.GetChainType() == bchain.ChainEthereumType {
		uri, ci, err := s.api.GetEthereumTokenURI(contract, tokenId)
		s.metrics.ExplorerViews.With(common.Labels{"action": "nftDetail"}).Inc()
		if err != nil {
			return errorTpl, nil, api.NewAPIError(err.Error(), true)
		}
		if ci == nil {
			return errorTpl, nil, api.NewAPIError(fmt.Sprintf("Unknown contract %s", contract), true)
		}
		data := s.newTemplateData(r)
		data.TokenId = tokenId
		data.ContractInfo = ci
		data.URI = uri
		return nftDetailTpl, data, nil
	} else if s.is.IsBCH() {
		s.metrics.ExplorerViews.With(common.Labels{"action": "nftDetail"}).Inc()
		data := s.newTemplateData(r)
		data.Commitment = tokenId
		data.Category = contract

		categoryBin, err := hex.DecodeString(data.Category)
		if err != nil || len(categoryBin) != 32 {
			return errorTpl, nil, api.NewAPIError("Invalid category", true)
		}
		commitmentBin, err := hex.DecodeString(data.Commitment)
		if err != nil {
			return errorTpl, nil, api.NewAPIError("Invalid commitment", true)
		}

		tokenMeta, err := s.db.GetBcashTokenMeta(categoryBin)
		if err != nil {
			return errorTpl, nil, api.NewAPIError(err.Error(), true)
		}

		if tokenMeta != nil {
			data.CategoryName = tokenMeta.Name

			nftMeta, err := s.db.GetBcashTokenNftMeta(categoryBin, commitmentBin)
			if err != nil {
				return errorTpl, nil, api.NewAPIError(err.Error(), true)
			}

			if nftMeta != nil {
				data.Name = nftMeta.Name
				data.Description = nftMeta.Description
				data.ImageURL = nftMeta.Icon
			}
		}
		return bcashNftDetailTpl, data, nil
	}

	return errorTpl, nil, api.NewAPIError("Wrong template", true)
}

func (s *PublicServer) explorerBcashToken(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	var categoryParam string
	i := strings.LastIndexByte(r.URL.Path, '/')
	if i > 0 {
		categoryParam = r.URL.Path[i+1:]
	}
	if len(categoryParam) == 0 {
		return errorTpl, nil, api.NewAPIError("Missing address", true)
	}
	s.metrics.ExplorerViews.With(common.Labels{"action": "address"}).Inc()
	page, _, _, filter, _, _ := s.getAddressQueryParams(r, api.AccountDetailsTxHistoryLight, txsOnPage)
	// do not allow details to be changed by query params
	data := s.newTemplateData(r)

	address, err := s.api.GetAddress(categoryParam, page, txsOnPage, api.AccountDetailsTxHistoryLight, filter, strings.ToLower(data.SecondaryCoin))
	if err != nil {
		return errorTpl, nil, err
	}
	address.Txs = len(address.Transactions)

	data.Address = address
	data.Category = categoryParam

	binCategory, err := hex.DecodeString(categoryParam)
	if err != nil || len(binCategory) != 32 {
		return errorTpl, nil, api.NewAPIError("Invalid category", true)
	}
	tokenInfo, err := s.db.GetBcashToken(binCategory)
	if err == nil && tokenInfo != nil {
		commitments := make([]string, len(tokenInfo.Commitments))
		for i, c := range tokenInfo.Commitments {
			commitments[i] = hex.EncodeToString(c)
		}
		data.Commitments = commitments

		tokenMeta, err := s.db.GetBcashTokenMeta(binCategory)
		if err != nil {
			return errorTpl, nil, api.NewAPIError(err.Error(), true)
		}
		if tokenMeta != nil {
			data.Name = tokenMeta.Name
			data.Description = tokenMeta.Description
			data.Symbol = tokenMeta.Symbol
			data.Decimals = int(tokenMeta.Decimals)
			data.URI = tokenMeta.Website
			data.ImageURL = tokenMeta.Icon
		}

		for _, c := range tokenInfo.Commitments {
			nft, err := s.db.GetBcashTokenNftMeta(binCategory, c)
			if err != nil {
				return errorTpl, nil, api.NewAPIError(err.Error(), true)
			}

			if nft != nil {
				if data.Nfts == nil {
					data.Nfts = make(map[string]api.Nft, 0)
				}
				data.Nfts[hex.EncodeToString(c)] = *nft
			}
		}
	}

	return bcashTokenTpl, data, nil
}

func (s *PublicServer) explorerXpub(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	var xpub string
	i := strings.LastIndex(r.URL.Path, "xpub/")
	if i > 0 {
		xpub = r.URL.Path[i+5:]
	}
	if len(xpub) == 0 {
		return errorTpl, nil, api.NewAPIError("Missing xpub", true)
	}
	s.metrics.ExplorerViews.With(common.Labels{"action": "xpub"}).Inc()
	// do not allow txsOnPage and details to be changed by query params
	page, _, _, filter, filterParam, gap := s.getAddressQueryParams(r, api.AccountDetailsTxHistoryLight, txsOnPage)
	data := s.newTemplateData(r)
	address, err := s.api.GetXpubAddress(xpub, page, txsOnPage, api.AccountDetailsTxHistoryLight, filter, gap, strings.ToLower(data.SecondaryCoin))
	if err != nil {
		if err == api.ErrUnsupportedXpub {
			err = api.NewAPIError("XPUB functionality is not supported", true)
		}
		return errorTpl, nil, err
	}
	data.AddrStr = address.AddrStr
	data.Address = address
	data.Page = address.Page
	data.PagingRange, data.PrevPage, data.NextPage = getPagingRange(address.Page, address.TotalPages)
	if filterParam != "" {
		data.PageParams = template.URL("&filter=" + filterParam)
		data.Address.Filter = filterParam
	}
	data.NonZeroBalanceTokens = filter.TokensToReturn == api.TokensToReturnNonzeroBalance
	return xpubTpl, data, nil
}

func (s *PublicServer) explorerBlocks(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	var blocks *api.Blocks
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "blocks"}).Inc()
	page := validateIntParam(r.URL.Query().Get("page"), 0, 0, maxPageNumber)
	blocks, err = s.api.GetBlocks(page, blocksOnPage)
	if err != nil {
		return errorTpl, nil, err
	}
	data := s.newTemplateData(r)
	data.Blocks = blocks
	data.Page = blocks.Page
	data.PagingRange, data.PrevPage, data.NextPage = getPagingRange(blocks.Page, blocks.TotalPages)
	return blocksTpl, data, nil
}

func (s *PublicServer) explorerBlock(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	var block *api.Block
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "block"}).Inc()
	if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
		page := validateIntParam(r.URL.Query().Get("page"), 0, 0, maxPageNumber)
		block, err = s.api.GetBlock(r.URL.Path[i+1:], page, txsOnPage)
		if err != nil {
			return errorTpl, nil, err
		}
	}
	data := s.newTemplateData(r)
	data.Block = block
	data.Page = block.Page
	data.PagingRange, data.PrevPage, data.NextPage = getPagingRange(block.Page, block.TotalPages)
	return blockTpl, data, nil
}

func (s *PublicServer) explorerIndex(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	if !s.isFullInterface && r.URL.Path != "/" {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("Service unavailable"))
		return noTpl, nil, nil
	}
	var si *api.SystemInfo
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "index"}).Inc()
	si, err = s.api.GetSystemInfo(false)
	if err != nil {
		return errorTpl, nil, err
	}
	data := s.newTemplateData(r)
	data.Info = si
	return indexTpl, data, nil
}

// explorerNotFound serves explorer paths without a handler; until the full interface is
// connected those paths may still get one, so they are reported as unavailable instead.
func (s *PublicServer) explorerNotFound(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	if !s.isFullInterface {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("Service unavailable"))
		return noTpl, nil, nil
	}
	return errorTpl, nil, &notFoundError{"Page not found"}
}

func (s *PublicServer) explorerSearch(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var tx *api.Tx
	var address *api.Address
	var block *api.Block
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "search"}).Inc()
	if len(q) > 0 {
		address, err = s.api.GetXpubAddress(q, 0, 1, api.AccountDetailsBasic, &api.AddressFilter{Vout: api.AddressFilterVoutOff}, 0, "")
		if err == nil {
			http.Redirect(w, r, joinURL("/xpub/", url.QueryEscape(address.AddrStr)), http.StatusFound)
			return noTpl, nil, nil
		}
		block, err = s.api.GetBlock(q, 0, 1)
		if err == nil {
			http.Redirect(w, r, joinURL("/block/", block.Hash), http.StatusFound)
			return noTpl, nil, nil
		}
		tx, err = s.api.GetTransaction(q, false, false)
		if err == nil {
			http.Redirect(w, r, joinURL("/tx/", tx.Txid), http.StatusFound)
			return noTpl, nil, nil
		}
		address, err = s.api.GetAddress(q, 0, 1, api.AccountDetailsBasic, &api.AddressFilter{Vout: api.AddressFilterVoutOff}, "")
		if err == nil {
			http.Redirect(w, r, joinURL("/address/", address.AddrStr), http.StatusFound)
			return noTpl, nil, nil
		}
	}
	return errorTpl, nil, api.NewAPIError(fmt.Sprintf("No matching records found for '%v'", q), true)
}

func (s *PublicServer) explorerSendTx(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	s.metrics.ExplorerViews.With(common.Labels{"action": "sendtx"}).Inc()
	data := s.newTemplateData(r)
	if r.Method == http.MethodPost {
		err := r.ParseForm()
		if err != nil {
			return sendTransactionTpl, data, err
		}
		hex := r.FormValue("hex")
		if len(hex) > 0 {
			res, err := s.chain.SendRawTransaction(hex, false)
			if err != nil {
				data.SendTxHex = hex
				// rendered straight into the page, so it bypasses the handler-level redaction
				data.Error = &api.APIError{Text: common.RedactURLs(err.Error()), Public: true}
				return sendTransactionTpl, data, nil
			}
			data.Status = "Transaction sent, result " + res
		}
	}
	return sendTransactionTpl, data, nil
}

func (s *PublicServer) explorerMempool(w http.ResponseWriter, r *http.Request) (tpl, *TemplateData, error) {
	var mempoolTxids *api.MempoolTxids
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "mempool"}).Inc()
	page := validateIntParam(r.URL.Query().Get("page"), 0, 0, maxPageNumber)
	mempoolTxids, err = s.api.GetMempool(page, mempoolTxsOnPage)
	if err != nil {
		return errorTpl, nil, err
	}
	data := s.newTemplateData(r)
	data.MempoolTxids = mempoolTxids
	data.Page = mempoolTxids.Page
	data.PagingRange, data.PrevPage, data.NextPage = getPagingRange(mempoolTxids.Page, mempoolTxids.TotalPages)
	return mempoolTpl, data, nil
}

func getPagingRange(page int, total int) ([]int, int, int) {
	// total==-1 means total is unknown, show only prev/next buttons
	if total >= 0 && total < 2 {
		return nil, 0, 0
	}
	var r []int
	pp, np := page-1, page+1
	if pp < 1 {
		pp = 1
	}
	if total > 0 {
		if np > total {
			np = total
		}
		r = make([]int, 0, 8)
		if total < 6 {
			for i := 1; i <= total; i++ {
				r = append(r, i)
			}
		} else {
			r = append(r, 1)
			if page > 3 {
				r = append(r, 0)
			}
			if pp == 1 {
				if page == 1 {
					r = append(r, np)
					r = append(r, np+1)
					r = append(r, np+2)
				} else {
					r = append(r, page)
					r = append(r, np)
					r = append(r, np+1)
				}
			} else if np == total {
				if page == total {
					r = append(r, pp-2)
					r = append(r, pp-1)
					r = append(r, pp)
				} else {
					r = append(r, pp-1)
					r = append(r, pp)
					r = append(r, page)
				}
			} else {
				r = append(r, pp)
				r = append(r, page)
				r = append(r, np)
			}
			if page <= total-3 {
				r = append(r, 0)
			}
			r = append(r, total)
		}
	}
	return r, pp, np
}

func (s *PublicServer) apiIndex(r *http.Request, apiVersion int) (interface{}, error) {
	if !s.isFullInterface && r.URL.Path != "/api/" {
		return nil, api.NewAPIError("Service unavailable", false)
	}
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-index"}).Inc()
	return s.api.GetSystemInfo(false)
}

// apiNotFound serves API paths without a handler, see explorerNotFound.
func (s *PublicServer) apiNotFound(r *http.Request, apiVersion int) (interface{}, error) {
	if !s.isFullInterface {
		return nil, api.NewAPIError("Service unavailable", false)
	}
	return nil, &notFoundError{"Not found"}
}

func (s *PublicServer) apiBlockIndex(r *http.Request, apiVersion int) (interface{}, error) {
	type resBlockIndex struct {
		BlockHash string `json:"blockHash"`
	}
	var err error
	var hash string
	height := -1
	if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
		if h, err := strconv.Atoi(r.URL.Path[i+1:]); err == nil {
			height = h
		}
	}
	if height >= 0 {
		hash, err = s.db.GetBlockHash(uint32(height))
	} else {
		_, hash, err = s.db.GetBestBlock()
	}
	if err != nil {
		glog.Error(err)
		return nil, err
	}
	return resBlockIndex{
		BlockHash: hash,
	}, nil
}

func (s *PublicServer) apiBlockFilters(r *http.Request, apiVersion int) (interface{}, error) {
	// Define return type
	type blockFilterResult struct {
		BlockHash string `json:"blockHash"`
		Filter    string `json:"filter"`
	}
	type resBlockFilters struct {
		ParamP       uint8                     `json:"P"`
		ParamM       uint64                    `json:"M"`
		ZeroedKey    bool                      `json:"zeroedKey"`
		BlockFilters map[int]blockFilterResult `json:"blockFilters"`
	}

	lastN := validateIntParam(r.URL.Query().Get("lastN"), 0, 0, maxBlockFiltersRange)
	from := validateIntParam(r.URL.Query().Get("from"), 0, 0, 10000000000)
	to := validateIntParam(r.URL.Query().Get("to"), 0, 0, 10000000000)
	scriptType := r.URL.Query().Get("scriptType")
	if scriptType != s.is.BlockFilterScripts {
		return nil, api.NewAPIError(fmt.Sprintf("Invalid scriptType %s. Use %s", scriptType, s.is.BlockFilterScripts), true)
	}
	// NOTE: technically, we are also accepting "m: uint64" param, but we do not use it currently

	// Sanity checks
	if lastN == 0 && from == 0 && to == 0 {
		return nil, api.NewAPIError("Missing parameters", true)
	}
	if from > to {
		return nil, api.NewAPIError("Invalid parameters - from > to", true)
	}

	// Best height is needed more than once
	bestHeight, _, err := s.db.GetBestBlock()
	if err != nil {
		glog.Error(err)
		return nil, err
	}

	// Modify to/from if needed
	if lastN > 0 {
		// Get data for last N blocks
		to = int(bestHeight)
		from = to - lastN + 1
	} else {
		// Get data for specified from-to range
		// From will always stay the same (even if 0)
		// To will be the best block if not specified
		if to == 0 {
			to = int(bestHeight)
		}
	}

	if to-from+1 > maxBlockFiltersRange {
		return nil, api.NewAPIError(fmt.Sprintf("Requested block filter range too large, max %d", maxBlockFiltersRange), true)
	}

	handleBlockFiltersResultFromTo := func(fromHeight int, toHeight int) (interface{}, error) {
		blockFiltersMap := make(map[int]blockFilterResult)
		for i := fromHeight; i <= toHeight; i++ {
			blockHash, err := s.db.GetBlockHash(uint32(i))
			if err != nil {
				glog.Error(err)
				return nil, err
			}
			blockFilter, err := s.db.GetBlockFilter(blockHash)
			if err != nil {
				glog.Error(err)
				return nil, err
			}
			blockFiltersMap[i] = blockFilterResult{
				BlockHash: blockHash,
				Filter:    blockFilter,
			}
		}
		return resBlockFilters{
			ParamP:       s.is.BlockGolombFilterP,
			ParamM:       bchain.GetGolombParamM(s.is.BlockGolombFilterP),
			ZeroedKey:    s.is.BlockFilterUseZeroedKey,
			BlockFilters: blockFiltersMap,
		}, nil
	}

	return handleBlockFiltersResultFromTo(from, to)
}

func (s *PublicServer) apiTx(r *http.Request, apiVersion int) (interface{}, error) {
	var txid string
	i := strings.LastIndexByte(r.URL.Path, '/')
	if i > 0 {
		txid = r.URL.Path[i+1:]
	}
	if len(txid) == 0 {
		return nil, api.NewAPIError("Missing txid", true)
	}
	var tx *api.Tx
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-tx"}).Inc()
	spendingTxs := false
	p := r.URL.Query().Get("spending")
	if len(p) > 0 {
		spendingTxs, err = strconv.ParseBool(p)
		if err != nil {
			return nil, api.NewAPIError("Parameter 'spending' cannot be converted to boolean", true)
		}
	}
	tx, err = s.api.GetTransaction(txid, spendingTxs, false)
	if err == nil && apiVersion == apiV1 {
		return s.api.TxToV1(tx), nil
	}
	return tx, err
}

func (s *PublicServer) apiRawTx(r *http.Request, apiVersion int) (interface{}, error) {
	var txid string
	i := strings.LastIndexByte(r.URL.Path, '/')
	if i > 0 {
		txid = r.URL.Path[i+1:]
	}
	if len(txid) == 0 {
		return "", api.NewAPIError("Missing txid", true)
	}
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-raw-tx"}).Inc()
	return s.api.GetRawTransaction(txid)
}

func (s *PublicServer) apiTxSpecific(r *http.Request, apiVersion int) (interface{}, error) {
	var txid string
	i := strings.LastIndexByte(r.URL.Path, '/')
	if i > 0 {
		txid = r.URL.Path[i+1:]
	}
	if len(txid) == 0 {
		return nil, api.NewAPIError("Missing txid", true)
	}
	var tx json.RawMessage
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-tx-specific"}).Inc()
	tx, err = s.chain.GetTransactionSpecific(&bchain.Tx{Txid: txid})
	if err == bchain.ErrTxNotFound {
		return nil, api.NewAPIError(fmt.Sprintf("Transaction '%v' not found", txid), true)
	}
	return tx, err
}

func (s *PublicServer) apiAddress(r *http.Request, apiVersion int) (interface{}, error) {
	var addressParam string
	i := strings.LastIndexByte(r.URL.Path, '/')
	if i > 0 {
		addressParam = r.URL.Path[i+1:]
	}
	if len(addressParam) == 0 {
		return nil, api.NewAPIError("Missing address", true)
	}
	var address *api.Address
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-address"}).Inc()
	page, pageSize, details, filter, _, _ := s.getAddressQueryParams(r, api.AccountDetailsTxidHistory, txsInAPI)
	if err := s.api.ValidateProtocolsForChain(filter.Protocols); err != nil {
		return nil, err
	}
	secondaryCoin := strings.ToLower(r.URL.Query().Get("secondary"))
	address, err = s.api.GetAddress(addressParam, page, pageSize, details, filter, secondaryCoin)
	if err == nil && apiVersion == apiV1 {
		return s.api.AddressToV1(address), nil
	}
	return address, err
}

func (s *PublicServer) apiContract(r *http.Request, apiVersion int) (interface{}, error) {
	var contract string
	i := strings.LastIndex(r.URL.Path, "contract/")
	if i > 0 {
		contract = r.URL.Path[i+9:]
	}
	if len(contract) == 0 {
		return nil, api.NewAPIError("Missing contract", true)
	}
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-contract"}).Inc()
	return s.api.GetContractInfoData(contract, strings.ToLower(r.URL.Query().Get("currency")), parseProtocolsQuery(r.URL.Query()["protocols"]))
}

func (s *PublicServer) apiXpub(r *http.Request, apiVersion int) (interface{}, error) {
	var xpub string
	i := strings.LastIndex(r.URL.Path, "xpub/")
	if i > 0 {
		xpub = r.URL.Path[i+5:]
	}
	if len(xpub) == 0 {
		return nil, api.NewAPIError("Missing xpub", true)
	}
	var address *api.Address
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-xpub"}).Inc()
	page, pageSize, details, filter, _, gap := s.getAddressQueryParams(r, api.AccountDetailsTxidHistory, txsInAPI)
	secondaryCoin := strings.ToLower(r.URL.Query().Get("secondary"))
	address, err = s.api.GetXpubAddress(xpub, page, pageSize, details, filter, gap, secondaryCoin)
	if err == nil && apiVersion == apiV1 {
		return s.api.AddressToV1(address), nil
	}
	if err == api.ErrUnsupportedXpub {
		err = api.NewAPIError("XPUB functionality is not supported", true)
	}
	return address, err
}

func (s *PublicServer) apiUtxo(r *http.Request, apiVersion int) (interface{}, error) {
	var utxo []api.Utxo
	var err error
	if i := strings.LastIndex(r.URL.Path, "utxo/"); i > 0 {
		desc := r.URL.Path[i+5:]
		onlyConfirmed := false
		c := r.URL.Query().Get("confirmed")
		if len(c) > 0 {
			onlyConfirmed, err = strconv.ParseBool(c)
			if err != nil {
				return nil, api.NewAPIError("Parameter 'confirmed' cannot be converted to boolean", true)
			}
		}
		gap := validateIntParam(r.URL.Query().Get("gap"), 0, 0, maxGapValue)
		utxo, err = s.api.GetXpubUtxo(desc, onlyConfirmed, gap)
		if err == nil {
			s.metrics.ExplorerViews.With(common.Labels{"action": "api-xpub-utxo"}).Inc()
		} else {
			utxo, err = s.api.GetAddressUtxo(desc, onlyConfirmed)
			s.metrics.ExplorerViews.With(common.Labels{"action": "api-address-utxo"}).Inc()
		}
		if err == nil && apiVersion == apiV1 {
			return s.api.AddressUtxoToV1(utxo), nil
		}
	}
	return utxo, err
}

func (s *PublicServer) apiBalanceHistory(r *http.Request, apiVersion int) (interface{}, error) {
	var history []api.BalanceHistory
	var fromTimestamp, toTimestamp int64
	var err error
	if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
		gap := validateIntParam(r.URL.Query().Get("gap"), 0, 0, maxGapValue)
		from := r.URL.Query().Get("from")
		if from != "" {
			fromTimestamp, err = strconv.ParseInt(from, 10, 64)
			if err != nil {
				return history, err
			}
		}
		to := r.URL.Query().Get("to")
		if to != "" {
			toTimestamp, err = strconv.ParseInt(to, 10, 64)
			if err != nil {
				return history, err
			}
		}
		var groupBy uint64
		groupBy, err = strconv.ParseUint(r.URL.Query().Get("groupBy"), 10, 32)
		if err != nil || groupBy == 0 {
			groupBy = 3600
		}
		fiat := r.URL.Query().Get("fiatcurrency")
		var fiatArray []string
		if fiat != "" {
			fiatArray = []string{fiat}
		}
		history, err = s.api.GetXpubBalanceHistory(r.URL.Path[i+1:], fromTimestamp, toTimestamp, fiatArray, gap, uint32(groupBy), s.is.BalanceHistoryMaxTxsREST, api.BalanceHistoryTransportREST)
		if err == nil {
			s.metrics.ExplorerViews.With(common.Labels{"action": "api-xpub-balancehistory"}).Inc()
		} else if apiErr, ok := err.(*api.APIError); ok && apiErr.Public {
			// A public error from the xpub path (e.g. the range spans too many
			// transactions) is definitive for a valid xpub; do not retry as an
			// address, which would mask it with an address-parse error.
			return history, err
		} else {
			history, err = s.api.GetBalanceHistory(r.URL.Path[i+1:], fromTimestamp, toTimestamp, fiatArray, uint32(groupBy), s.is.BalanceHistoryMaxTxsREST, api.BalanceHistoryTransportREST)
			s.metrics.ExplorerViews.With(common.Labels{"action": "api-address-balancehistory"}).Inc()
		}
	}
	return history, err
}

func (s *PublicServer) apiBlock(r *http.Request, apiVersion int) (interface{}, error) {
	var block *api.Block
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-block"}).Inc()
	if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
		page := validateIntParam(r.URL.Query().Get("page"), 0, 0, maxPageNumber)
		// Every tx on a page is materialized from the tx cache/backend, so a caller that only
		// needs a few txs of a busy block (e.g. a sampler) must be able to shrink the page.
		pageSize := validateIntParam(r.URL.Query().Get("pageSize"), txsInAPI, 1, txsInAPI)
		block, err = s.api.GetBlock(r.URL.Path[i+1:], page, pageSize)
		if err == nil && apiVersion == apiV1 {
			return s.api.BlockToV1(block), nil
		}
	}
	return block, err
}

func (s *PublicServer) apiBlockRaw(r *http.Request, apiVersion int) (interface{}, error) {
	var block *api.BlockRaw
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-block-raw"}).Inc()
	if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
		block, err = s.api.GetBlockRaw(r.URL.Path[i+1:])
	}
	return block, err
}

func (s *PublicServer) apiFeeStats(r *http.Request, apiVersion int) (interface{}, error) {
	var feeStats *api.FeeStats
	var err error
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-feestats"}).Inc()
	if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
		feeStats, err = s.api.GetFeeStats(r.URL.Path[i+1:])
	}
	return feeStats, err
}

// sendTxGetDeprecatedAt is the RFC 9745 Deprecation header value (2026-12-17T00:00:00Z) sent on
// sendtx requests that carry the transaction in the URL instead of the POST body.
const sendTxGetDeprecatedAt = "@1797465600"

// sendTxHandler serves the REST sendtx routes. Passing the signed transaction in the URL path is
// deprecated: it can leak the hex transaction (logs, proxies etc) and so such requests are flagged
// with a Deprecation header ahead of removal.
func (s *PublicServer) sendTxHandler(apiVersion int) func(w http.ResponseWriter, r *http.Request) {
	handler := s.jsonHandler(s.apiSendTx, apiVersion)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Deprecation", sendTxGetDeprecatedAt)
		}
		handler(w, r)
	}
}

type resultSendTransaction struct {
	Result string `json:"result"`
}

func readSendTxHexFromBody(body io.Reader, maxBodyBytes int64) (string, error) {
	var hex strings.Builder
	n, err := io.Copy(&hex, io.LimitReader(body, maxBodyBytes+1))
	if err != nil {
		return "", api.NewAPIError("Missing tx blob", true)
	}
	if n > maxBodyBytes {
		return "", api.NewAPIError("Tx blob too large", true)
	}
	return hex.String(), nil
}

func (s *PublicServer) apiSendTx(r *http.Request, apiVersion int) (interface{}, error) {
	var err error
	var res resultSendTransaction
	var hex string
	if r.Method == http.MethodPost {
		s.metrics.ExplorerViews.With(common.Labels{"action": "api-sendtx"}).Inc()
		if r.ContentLength > maxSendTxBodyBytes {
			return nil, api.NewAPIError("Tx blob too large", true)
		}
		hex, err = readSendTxHexFromBody(r.Body, maxSendTxBodyBytes)
		if err != nil {
			return nil, err
		}
	} else {
		s.metrics.ExplorerViews.With(common.Labels{"action": "api-sendtx-get"}).Inc()
		if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
			hex = r.URL.Path[i+1:]
		}
	}
	if len(hex) > 0 {
		res.Result, err = s.chain.SendRawTransaction(hex, false)
		if err != nil {
			return nil, api.NewAPIError(err.Error(), true)
		}
		return res, nil
	}
	return nil, api.NewAPIError("Missing tx blob", true)
}

// apiAvailableVsCurrencies returns a list of available versus currencies
func (s *PublicServer) apiAvailableVsCurrencies(r *http.Request, apiVersion int) (interface{}, error) {
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-tickers-list"}).Inc()
	timestampString := strings.ToLower(r.URL.Query().Get("timestamp"))
	timestamp, err := strconv.ParseInt(timestampString, 10, 64)
	if err != nil {
		return nil, api.NewAPIError("Parameter \"timestamp\" is not a valid Unix timestamp.", true)
	}
	token := r.URL.Query().Get("token")
	result, err := s.api.GetAvailableVsCurrencies(timestamp, token)
	return result, err
}

// apiTickers returns FiatRates ticker prices for the specified block or timestamp.
func (s *PublicServer) apiTickers(r *http.Request, apiVersion int) (interface{}, error) {
	var result *api.FiatTicker
	var err error

	currency := strings.ToLower(r.URL.Query().Get("currency"))
	var currencies []string
	if currency != "" {
		currencies = []string{currency}
	}
	token := r.URL.Query().Get("token")

	if block := r.URL.Query().Get("block"); block != "" {
		// Get tickers for specified block height or block hash
		s.metrics.ExplorerViews.With(common.Labels{"action": "api-tickers-block"}).Inc()
		result, err = s.api.GetFiatRatesForBlockID(block, currencies, token)
	} else if timestampString := r.URL.Query().Get("timestamp"); timestampString != "" {
		// Get tickers for specified timestamp
		s.metrics.ExplorerViews.With(common.Labels{"action": "api-tickers-date"}).Inc()

		timestamp, err := strconv.ParseInt(timestampString, 10, 64)
		if err != nil {
			return nil, api.NewAPIError("Parameter 'timestamp' is not a valid Unix timestamp.", true)
		}

		resultTickers, err := s.api.GetFiatRatesForTimestamps([]int64{timestamp}, currencies, token)
		if err != nil {
			return nil, err
		}
		result = &resultTickers.Tickers[0]
	} else {
		// No parameters - get the latest available ticker
		s.metrics.ExplorerViews.With(common.Labels{"action": "api-tickers-last"}).Inc()
		result, err = s.api.GetCurrentFiatRates(currencies, token)
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func countCommaSeparatedValues(s string, limit int) int {
	if s == "" {
		return 0
	}
	count := 1
	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			count++
			if count > limit {
				return count
			}
		}
	}
	return count
}

// apiMultiTickers returns FiatRates ticker prices for the specified comma separated list of timestamps.
func (s *PublicServer) apiMultiTickers(r *http.Request, apiVersion int) (interface{}, error) {
	var result []api.FiatTicker
	var err error

	currency := strings.ToLower(r.URL.Query().Get("currency"))
	var currencies []string
	if currency != "" {
		currencies = []string{currency}
	}
	token := r.URL.Query().Get("token")
	if timestampString := r.URL.Query().Get("timestamp"); timestampString != "" {
		// Get tickers for specified timestamp
		s.metrics.ExplorerViews.With(common.Labels{"action": "api-multi-tickers-date"}).Inc()
		if countCommaSeparatedValues(timestampString, api.MaxFiatRatesTimestamps) > api.MaxFiatRatesTimestamps {
			return nil, api.NewAPIError(fmt.Sprintf("too many timestamps, max %d", api.MaxFiatRatesTimestamps), true)
		}
		timestamps := strings.Split(timestampString, ",")
		t := make([]int64, len(timestamps))
		for i := range timestamps {
			t[i], err = strconv.ParseInt(timestamps[i], 10, 64)
			if err != nil {
				return nil, api.NewAPIError("Parameter 'timestamp' does not contain a valid Unix timestamp.", true)
			}
		}
		resultTickers, err := s.api.GetFiatRatesForTimestamps(t, currencies, token)
		if err != nil {
			return nil, err
		}
		result = resultTickers.Tickers
	} else {
		return nil, api.NewAPIError("Parameter 'timestamp' is missing.", true)
	}
	return result, nil
}

type resultEstimateFeeAsString struct {
	Result string `json:"result"`
}

func (s *PublicServer) apiEstimateFee(r *http.Request, apiVersion int) (interface{}, error) {
	var res resultEstimateFeeAsString
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-estimatefee"}).Inc()
	if i := strings.LastIndexByte(r.URL.Path, '/'); i > 0 {
		b := r.URL.Path[i+1:]
		if len(b) > 0 {
			blocks, err := strconv.Atoi(b)
			if err != nil {
				return nil, api.NewAPIError("Parameter 'number of blocks' is not a number", true)
			}
			conservative := true
			c := r.URL.Query().Get("conservative")
			if len(c) > 0 {
				conservative, err = strconv.ParseBool(c)
				if err != nil {
					return nil, api.NewAPIError("Parameter 'conservative' cannot be converted to boolean", true)
				}
			}
			var fee big.Int
			fee, err = s.chain.EstimateSmartFee(blocks, conservative)
			if err != nil {
				fee, err = s.chain.EstimateFee(blocks)
				if err != nil {
					return nil, err
				}
			}
			res.Result = s.chainParser.AmountToDecimalString(&fee)
			return res, nil
		}
	}
	return nil, api.NewAPIError("Missing parameter 'number of blocks'", true)
}
