package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/trezor/blockbook/api"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/common"
)

const (
	maxRawTxBatchCount   = 25
	maxRawTxBatchRequest = 4 * 1024
	// Allow 4 KiB for the JSON fields and transaction IDs within the 2 MiB response budget.
	maxRawTxBatchHex = (2 * 1024 * 1024) - 4096
)

var batchTxidPattern = regexp.MustCompile("^[a-f0-9]{64}$")
var batchHexPattern = regexp.MustCompile("^[0-9A-Fa-f]+$")

func supportsRawTxBatch(parser bchain.BlockChainParser) bool {
	return parser.GetChainType() == bchain.ChainBitcoinType && parser.PackedTxidLen() == 32
}

// Only fixed, client-safe messages belong in publicHTTPError.
type publicHTTPError struct {
	status  int
	message string
	allow   string
}

func (e *publicHTTPError) Error() string { return e.message }

func (s *PublicServer) apiRawTxBatch(r *http.Request, _ int) (interface{}, error) {
	s.metrics.ExplorerViews.With(common.Labels{"action": "api-rawtxs"}).Inc()
	return readRawTxBatch(r, s.txCache.GetTransaction)
}

func readRawTxBatch(r *http.Request, lookup func(string) (*bchain.Tx, int, error)) (*api.RawTxBatchResponse, error) {
	if r.Method != http.MethodPost {
		return nil, &publicHTTPError{status: http.StatusMethodNotAllowed, message: "POST required", allow: http.MethodPost}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRawTxBatchRequest+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxRawTxBatchRequest {
		return nil, &publicHTTPError{status: http.StatusRequestEntityTooLarge, message: "Batch request too large"}
	}
	var request api.RawTxBatchRequest
	if json.Unmarshal(body, &request) != nil || len(request.Txids) < 1 || len(request.Txids) > maxRawTxBatchCount {
		return nil, api.NewAPIError("Expected 1 to 25 transaction IDs", true)
	}
	seen := make(map[string]bool, len(request.Txids))
	for _, txid := range request.Txids {
		if !batchTxidPattern.MatchString(txid) || seen[txid] {
			return nil, api.NewAPIError("Expected distinct lowercase transaction IDs", true)
		}
		seen[txid] = true
	}
	result := &api.RawTxBatchResponse{Transactions: make([]api.RawTx, 0, len(request.Txids))}
	remaining := maxRawTxBatchHex
	for _, txid := range request.Txids {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		tx, _, err := lookup(txid)
		if errors.Is(err, bchain.ErrTxNotFound) {
			return nil, &publicHTTPError{status: http.StatusNotFound, message: "Transaction not found"}
		}
		if err != nil {
			return nil, err
		}
		if tx == nil || tx.Txid != txid || len(tx.Hex)%2 != 0 {
			return nil, errors.New("Incomplete raw transaction")
		}
		if len(tx.Hex) > remaining {
			return nil, &publicHTTPError{status: http.StatusRequestEntityTooLarge, message: "Batch response too large"}
		}
		if !batchHexPattern.MatchString(tx.Hex) {
			return nil, errors.New("Invalid raw transaction hex")
		}
		remaining -= len(tx.Hex)
		result.Transactions = append(result.Transactions, api.RawTx{Txid: txid, Hex: tx.Hex})
	}
	return result, nil
}
