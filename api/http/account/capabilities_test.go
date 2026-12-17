package account_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"

	btcwire "github.com/btcsuite/btcd/wire/v2"
	"github.com/ethereum/go-ethereum/common"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	accountquery "github.com/lengzhao/GoChainKit/cap/query/account"
	bitcoinquery "github.com/lengzhao/GoChainKit/cap/query/bitcoin"
	evmquery "github.com/lengzhao/GoChainKit/cap/query/evm"
	utxoquery "github.com/lengzhao/GoChainKit/cap/query/utxo"
	"github.com/lengzhao/GoChainKit/core"

	"testing"

	accountapi "github.com/lengzhao/GoChainKit/api/http/account"
	bitcoinapi "github.com/lengzhao/GoChainKit/api/http/bitcoin"
	evmapi "github.com/lengzhao/GoChainKit/api/http/evm"
	utxoapi "github.com/lengzhao/GoChainKit/api/http/utxo"
	modelcap "github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/bitcoin"
	"github.com/lengzhao/GoChainKit/model/evm"
	"github.com/lengzhao/GoChainKit/model/utxo"
)

type queryProvider struct {
	modelcap.Provider
	active modelcap.Engine
}

func (p queryProvider) ExecutionModel() modelcap.Engine { return p.active }

func TestRoutesRejectTypedNilActiveModels(t *testing.T) {
	protocol, query := setup(t, "account")
	var accountEngine *account.Engine
	var bitcoinEngine *bitcoin.Engine
	var evmEngine *evm.Engine
	var utxoEngine *utxo.Engine
	p := queryProvider{Provider: protocol}
	p.active = accountEngine
	if _, err := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: p, Query: query}); err == nil {
		t.Fatal("typed nil account engine accepted")
	}
	p.active = bitcoinEngine
	if _, err := bitcoinapi.New(bitcoinapi.Config{}, bitcoinapi.Deps{Protocol: p, Query: query}); err == nil {
		t.Fatal("typed nil bitcoin engine accepted")
	}
	p.active = evmEngine
	if _, err := evmapi.New(evmapi.Config{}, evmapi.Deps{Protocol: p, Query: query}); err == nil {
		t.Fatal("typed nil evm engine accepted")
	}
	p.active = utxoEngine
	if _, err := utxoapi.New(utxoapi.Config{}, utxoapi.Deps{Protocol: p, Query: query}); err == nil {
		t.Fatal("typed nil utxo engine accepted")
	}
}

// Each wrapper implements the query capability while retaining a different
// concrete type from the built-in engine. Responses must come from that active
// capability, rather than a built-in reader selected elsewhere by the adapter.
type accountQueryEngine struct{ modelcap.Engine }

func (accountQueryEngine) ReadAccount(context.Context, core.StateReader, assetcap.Address) (accountquery.AccountState, error) {
	return accountquery.AccountState{Balance: assetcap.Units(23), Nonce: 7}, nil
}

type bitcoinQueryEngine struct {
	modelcap.Engine
	bitcoinquery.BitcoinReader
}

func (bitcoinQueryEngine) GenesisOutpoints() []btcwire.OutPoint {
	return []btcwire.OutPoint{{Index: 23}}
}

type evmQueryEngine struct {
	modelcap.Engine
	evmquery.EVMReader
}

func (evmQueryEngine) Account(context.Context, core.StateReader, common.Address) (evmquery.EVMAccount, error) {
	return evmquery.EVMAccount{Balance: "23", Nonce: 7, Code: []byte{1}}, nil
}

type utxoQueryEngine struct {
	modelcap.Engine
	utxoquery.UTXOReader
}

func (utxoQueryEngine) Lookup(context.Context, core.StateReader, utxoquery.UTXOOutpoint) (utxoquery.UTXOOutput, error) {
	return utxoquery.UTXOOutput{Amount: 23}, nil
}

type anchoredQueryProvider struct {
	queryProvider
	modelcap.QueryContextProvider
	core.BlockCodec
}

func TestRoutesUseActiveQueryCapabilities(t *testing.T) {
	protocol, query := setup(t, "account")
	p := anchoredQueryProvider{queryProvider: queryProvider{Provider: protocol}, QueryContextProvider: protocol.(modelcap.QueryContextProvider), BlockCodec: protocol.(core.BlockCodec)}
	type routeFactory func() (httpcap.RouteProvider, error)
	for _, tc := range []struct {
		name     string
		active   modelcap.Engine
		routes   routeFactory
		path     string
		expected string
	}{
		{"account", accountQueryEngine{protocol.ExecutionModel()}, func() (httpcap.RouteProvider, error) {
			return accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: p, Query: query})
		}, "/v1/accounts/" + strings.Repeat("00", 32), `"balance":"23","nonce":"7"`},
		{"bitcoin", bitcoinQueryEngine{Engine: protocol.ExecutionModel()}, func() (httpcap.RouteProvider, error) {
			return bitcoinapi.New(bitcoinapi.Config{}, bitcoinapi.Deps{Protocol: p, Query: query})
		}, "/v1/bitcoin/genesis", `"index":"23"`},
		{"evm", evmQueryEngine{Engine: protocol.ExecutionModel()}, func() (httpcap.RouteProvider, error) {
			return evmapi.New(evmapi.Config{}, evmapi.Deps{Protocol: p, Query: query})
		}, "/v1/evm/accounts/0x" + strings.Repeat("00", 20), `"balance":"23","nonce":"7","code":"AQ=="`},
		{"utxo", utxoQueryEngine{Engine: protocol.ExecutionModel()}, func() (httpcap.RouteProvider, error) {
			return utxoapi.New(utxoapi.Config{}, utxoapi.Deps{Protocol: p, Query: query})
		}, "/v1/utxos/" + strings.Repeat("00", 32) + "/0", `"amount":"23"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.active = tc.active
			module, err := tc.routes()
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			for _, route := range module.Routes() {
				mux.Handle(route.Pattern, route.Handler)
			}
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, httptest.NewRequest("GET", tc.path, nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), tc.expected) {
				t.Fatalf("active capability response: %d %s", response.Code, response.Body)
			}
		})
	}
}
