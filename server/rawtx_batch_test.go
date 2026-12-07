//go:build unittest

package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/trezor/blockbook/api"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
	"github.com/trezor/blockbook/bchain/coins/eth"
	"github.com/trezor/blockbook/bchain/coins/nuls"
	"github.com/trezor/blockbook/db"
)

func TestRawTxBatch(t *testing.T) {
	ids := make([]string, maxRawTxBatchCount+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064x", i+10)
	}
	request := func(ids []string) *http.Request {
		body, err := json.Marshal(api.RawTxBatchRequest{Txids: ids})
		if err != nil {
			t.Fatal(err)
		}
		return httptest.NewRequest(http.MethodPost, "/api/v2/rawtxs", bytes.NewReader(body))
	}
	t.Run("bounded lookup preserving request order", func(t *testing.T) {
		var reads int
		result, err := readRawTxBatch(request(ids[:25]), func(id string) (*bchain.Tx, int, error) {
			if id != ids[reads] {
				t.Fatalf("lookup %d: %s", reads, id)
			}
			reads++
			return &bchain.Tx{Txid: id, Hex: fmt.Sprintf("%02x", reads)}, 0, nil
		})
		if err != nil || reads != 25 || len(result.Transactions) != reads {
			t.Fatalf("reads=%d result=%v err=%v", reads, result, err)
		}
		for i, tx := range result.Transactions {
			if tx.Txid != ids[i] || tx.Hex != fmt.Sprintf("%02x", i+1) {
				t.Fatalf("row %d: %+v", i, tx)
			}
		}
	})
	t.Run("reject invalid requests before lookup", func(t *testing.T) {
		cases := []*http.Request{
			request(ids), request(nil), request([]string{ids[0], ids[0]}),
			request([]string{ids[0], strings.ToUpper(ids[0])}),
			request([]string{"short"}),
			httptest.NewRequest(http.MethodGet, "/api/v2/rawtxs", nil),
			httptest.NewRequest(http.MethodPost, "/api/v2/rawtxs", strings.NewReader(strings.Repeat(" ", maxRawTxBatchRequest+1))),
		}
		for _, r := range cases {
			result, err := readRawTxBatch(r, func(string) (*bchain.Tx, int, error) {
				t.Fatal("unexpected lookup")
				return nil, 0, nil
			})
			if result != nil || err == nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
		}
	})
	for _, tc := range []struct {
		name   string
		second *bchain.Tx
		err    error
		status int
	}{
		{"missing", nil, bchain.ErrTxNotFound, 404},
		{"oversize", &bchain.Tx{Txid: ids[1], Hex: strings.Repeat("a", maxRawTxBatchHex)}, nil, 413},
		{"wrong backend txid", &bchain.Tx{Txid: ids[2], Hex: "aa"}, nil, 500},
		{"invalid backend hex", &bchain.Tx{Txid: ids[1], Hex: "zz"}, nil, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var templates htmlTemplates[TemplateData]
			handler := templates.jsonHandler(func(r *http.Request, _ int) (interface{}, error) {
				return readRawTxBatch(r, func(id string) (*bchain.Tx, int, error) {
					switch id {
					case ids[0]:
						return &bchain.Tx{Txid: id, Hex: "12"}, 0, nil
					case ids[1]:
						return tc.second, 0, tc.err
					default:
						t.Fatal("read continued after failure")
						return nil, 0, nil
					}
				})
			}, apiV2)
			w := httptest.NewRecorder()
			handler(w, request(ids[:3]))
			if w.Code != tc.status || !strings.Contains(w.Body.String(), `"error":`) || strings.Contains(w.Body.String(), `"transactions":`) {
				t.Fatalf("response = %d %s", w.Code, w.Body.String())
			}
		})
	}
	t.Run("cancel skips remaining reads", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reads := 0
		result, err := readRawTxBatch(request(ids[:3]).WithContext(ctx), func(id string) (*bchain.Tx, int, error) {
			reads++
			cancel()
			return &bchain.Tx{Txid: id, Hex: "ab"}, 0, nil
		})
		if result != nil || !errors.Is(err, context.Canceled) || reads != 1 {
			t.Fatalf("reads=%d result=%v err=%v", reads, result, err)
		}
	})
}

func TestRawTxBatchChainSupport(t *testing.T) {
	if supportsRawTxBatch(nuls.NewNulsParser(nuls.GetChainParams("main"), &btc.Configuration{})) {
		t.Fatal("NULS uses 34-byte transaction IDs")
	}
	if supportsRawTxBatch(eth.NewEthereumParser(1, false)) {
		t.Fatal("Ethereum does not support the UTXO batch endpoint")
	}
}

func TestRawTxBatchHTTP65Parents(t *testing.T) {
	t.Setenv("FAKE_REST_UI_BURST", "3")
	t.Setenv("FAKE_REST_UI_RATE_LIMIT", "1")
	t.Setenv("FAKE_REST_UI_RATE_WINDOW", "1h")
	parser, chain := setupChain(t)
	s, dbpath := setupPublicHTTPServer(parser, chain, t, false)
	defer closeAndDestroyPublicServer(t, s, dbpath)
	var err error
	s.txCache, err = db.NewTxCache(s.db, chain, metrics, s.is, true)
	if err != nil {
		t.Fatal(err)
	}
	startupIndex := httptest.NewRecorder()
	s.https.Handler.ServeHTTP(startupIndex, httptest.NewRequest("GET", "/api/", nil))
	var startupInfo api.SystemInfo
	if err := json.Unmarshal(startupIndex.Body.Bytes(), &startupInfo); err != nil || startupInfo.Blockbook == nil || startupInfo.Blockbook.RawTxBatch {
		t.Fatalf("batch must stay unavailable during initial sync; status=%d", startupIndex.Code)
	}
	s.ConnectFullPublicInterface()
	rejected := httptest.NewRecorder()
	s.https.Handler.ServeHTTP(rejected, httptest.NewRequest("GET", "/api/v2/rawtxs", nil))
	if rejected.Code != http.StatusMethodNotAllowed || rejected.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET status=%d Allow=%s", rejected.Code, rejected.Header().Get("Allow"))
	}
	index := httptest.NewRecorder()
	s.https.Handler.ServeHTTP(index, httptest.NewRequest("GET", "/api/v2/", nil))
	var info api.SystemInfo
	if err := json.Unmarshal(index.Body.Bytes(), &info); err != nil || info.Blockbook == nil || !info.Blockbook.RawTxBatch {
		t.Fatalf("capability missing; status=%d", index.Code)
	}

	// Cache wire-encoded parents under their computed txids so every page uses the normal transaction decoder.
	ids := make([]string, 65)
	parentHex := make(map[string]string)
	for i := range ids {
		rawHex := "0100000001" + strings.Repeat("00", 32) + "ffffffff020101ffffffff0101000000000000000151" + fmt.Sprintf("%08x", i)
		raw, err := hex.DecodeString(rawHex)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := parser.ParseTx(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.db.PutTx(tx, 1, 0); err != nil {
			t.Fatal(err)
		}
		ids[i] = tx.Txid
		parentHex[tx.Txid] = rawHex
	}
	var pages int
	for start := 0; start < len(ids); start += maxRawTxBatchCount {
		page := ids[start:min(len(ids), start+maxRawTxBatchCount)]
		body, err := json.Marshal(api.RawTxBatchRequest{Txids: page})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v2/rawtxs", bytes.NewReader(body))
		req.RemoteAddr = "198.51.100.7:10000"
		s.https.Handler.ServeHTTP(response, req)
		var batch api.RawTxBatchResponse
		if err := json.Unmarshal(response.Body.Bytes(), &batch); err != nil || response.Code != http.StatusOK || len(batch.Transactions) != len(page) {
			t.Fatalf("page %d: %d %s", pages, response.Code, response.Body.String())
		}
		for i, tx := range batch.Transactions {
			if tx.Txid != page[i] || tx.Hex != parentHex[page[i]] {
				t.Fatalf("page %d row %d: %#v", pages, i, tx)
			}
		}
		pages++
	}
	if pages != 3 {
		t.Fatalf("65 parents used %d requests", pages)
	}
	// The fourth batch from this client exhausts the existing REST/UI burst before the body is read.
	body := &trackingBody{}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/rawtxs", body)
	req.RemoteAddr = "198.51.100.7:10001"
	limited := httptest.NewRecorder()
	s.https.Handler.ServeHTTP(limited, req)
	delay, err := strconv.Atoi(limited.Header().Get("Retry-After"))
	if limited.Code != http.StatusTooManyRequests || body.read || err != nil || delay < 1 ||
		strings.TrimSpace(limited.Body.String()) != `{"error":"rate limit exceeded"}` {
		t.Fatalf("rate-limited response: %d %s Retry-After=%q body.read=%v", limited.Code, limited.Body.String(), limited.Header().Get("Retry-After"), body.read)
	}
}
