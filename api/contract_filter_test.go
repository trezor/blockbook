//go:build unittest

package api

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/eth"
	"github.com/trezor/blockbook/tests/dbtestdata"
)

// noBalanceChain answers every balanceOf like a contract whose result cannot be parsed.
type noBalanceChain struct {
	bchain.BlockChain
}

func (c *noBalanceChain) EthereumTypeGetErc20ContractBalance(addrDesc, contractDesc bchain.AddressDescriptor) (*big.Int, error) {
	return nil, eth.ErrInvalidErc20Balance
}

func newBalanceRecordingChain(t *testing.T) *balanceRecordingChain {
	t.Helper()
	fake, err := dbtestdata.NewFakeBlockChainEthereumType(eth.NewEthereumParser(1, true))
	require.NoError(t, err)
	return &balanceRecordingChain{BlockChain: fake}
}

func getFilteredAddress(t *testing.T, w *Worker, address, contract string, details AccountDetails) *Address {
	t.Helper()
	filter := &AddressFilter{Vout: AddressFilterVoutOff, OnlyConfirmed: true}
	if contract != "" {
		filter.Contract = "0x" + contract
	}
	addr, err := w.GetAddress("0x"+address, 1, 25, details, filter, "")
	require.NoError(t, err)
	return addr
}

// An address that sent away its whole NFT collection keeps the history of that collection.
func TestGetAddress_ContractFilterKeepsEmptiedCollection(t *testing.T) {
	tests := []struct {
		name     string
		address  string
		contract string
		standard bchain.TokenStandardName
		txid     string
	}{
		{"ERC721", dbtestdata.EthAddr83, dbtestdata.EthAddrContractCd, bchain.ERC771TokenStandard, dbtestdata.EthTxidB2T3},
		{"ERC1155", dbtestdata.EthAddrA3, dbtestdata.EthAddrContract6f, bchain.ERC1155TokenStandard, dbtestdata.EthTxidB2T4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chain := newBalanceRecordingChain(t)
			w, _, parser := setupContractProbeWorker(t, chain)

			for _, details := range []AccountDetails{AccountDetailsTokens, AccountDetailsTokenBalances, AccountDetailsTxidHistory} {
				addr := getFilteredAddress(t, w, tt.address, tt.contract, details)
				require.Len(t, addr.Tokens, 1)
				token := addr.Tokens[0]
				require.Equal(t, eth.EIP55Address(addrDesc(t, parser, tt.contract)), token.Contract)
				require.Equal(t, tt.standard, token.Standard)
				require.Equal(t, 1, token.Transfers)
				require.Nil(t, token.BalanceSat)
				if details >= AccountDetailsTxidHistory {
					require.Equal(t, []string{"0x" + tt.txid}, addr.Txids)
				}
			}
			require.Empty(t, chain.balances, "balanceOf(address) is not called for an NFT contract")

			// without the filter the emptied collection stays out of the list
			for _, token := range getFilteredAddress(t, w, tt.address, "", AccountDetailsTokenBalances).Tokens {
				require.NotEqual(t, eth.EIP55Address(addrDesc(t, parser, tt.contract)), token.Contract)
			}
		})
	}
}

// The same history must not disappear when balanceOf of an ERC20 contract gives no usable result.
func TestGetAddress_ContractFilterKeepsTokenWithoutBalance(t *testing.T) {
	w, _, _ := setupContractProbeWorker(t, &noBalanceChain{BlockChain: newBalanceRecordingChain(t)})

	want := getFilteredAddress(t, w, dbtestdata.EthAddr4b, dbtestdata.EthAddrContract4a, AccountDetailsTokens).Tokens[0].Transfers
	addr := getFilteredAddress(t, w, dbtestdata.EthAddr4b, dbtestdata.EthAddrContract4a, AccountDetailsTxidHistory)

	require.Len(t, addr.Tokens, 1)
	require.Nil(t, addr.Tokens[0].BalanceSat)
	require.Equal(t, want, addr.Tokens[0].Transfers)
	require.NotEmpty(t, addr.Txids)
}

// The backend fallback for an address without the contract does not ask a known NFT contract for an
// ERC20 balance. A contract whose standard is not stored yet is still asked.
func TestGetAddress_ContractFilterWithoutIndexedRow(t *testing.T) {
	tests := []struct {
		name     string
		contract string
		standard bchain.TokenStandardName
		calls    int
	}{
		{"ERC20", dbtestdata.EthAddrContract4a, bchain.ERC20TokenStandard, 1},
		{"unknown", dbtestdata.EthAddrContract4a, bchain.UnknownTokenStandard, 1},
		{"ERC721", dbtestdata.EthAddrContractCd, bchain.ERC771TokenStandard, 0},
		{"ERC1155", dbtestdata.EthAddrContract6f, bchain.ERC1155TokenStandard, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chain := newBalanceRecordingChain(t)
			w, database, parser := setupContractProbeWorker(t, chain)
			// the standard is stored when a transfer or a holder of the contract is read
			require.NoError(t, database.StoreContractInfo(&bchain.ContractInfo{
				Type:     tt.standard,
				Standard: tt.standard,
				Contract: eth.EIP55Address(addrDesc(t, parser, tt.contract)),
				Name:     "Test",
				Symbol:   "TST",
			}))

			addr := getFilteredAddress(t, w, dbtestdata.EthAddr9f, tt.contract, AccountDetailsTxidHistory)

			require.Len(t, addr.Tokens, 1)
			require.Equal(t, tt.standard, addr.Tokens[0].Standard)
			require.Equal(t, 0, addr.Tokens[0].Transfers)
			require.Len(t, chain.balances, tt.calls)
			require.Equal(t, tt.calls > 0, addr.Tokens[0].BalanceSat != nil)
			require.Empty(t, addr.Txids)
		})
	}
}
