package account_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	accountapi "github.com/lengzhao/GoChainKit/api/http/account"
	utxoapi "github.com/lengzhao/GoChainKit/api/http/utxo"
	"github.com/lengzhao/GoChainKit/cap/asset"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	modelcap "github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/model/utxo"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	pow "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	storage "github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/tests/testledger"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
)

func setup(t *testing.T, name string) (modelcap.Provider, *api.Service) {
	t.Helper()
	var model modelcap.Engine
	var e error
	if name == "account" {
		model, e = account.New(account.Config{Signatures: gcked.Verifier{}, Network: "api"})
	} else {
		model, e = utxo.New(utxo.Config{Network: "api"})
	}
	if e != nil {
		t.Fatal(e)
	}
	rule, e := pow.New(pow.Config{})
	if e != nil {
		t.Fatal(e)
	}
	p, e := composed.NewPoW(composed.Config{Network: "api", GenesisTime: 1700000000, Producer: make([]byte, 32)}, model, rule, rule)
	if e != nil {
		t.Fatal(e)
	}
	ledger, e := testledger.Open(storage.KVDeps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	pool, e := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, mempool.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	query, e := api.New(api.Config{}, api.Deps{Protocol: p, Ledger: ledger, Pool: pool})
	if e != nil {
		t.Fatal(e)
	}
	return p, query
}
func TestModelRouteConstructionAndValidation(t *testing.T) {
	accountProtocol, accountQuery := setup(t, "account")
	utxoProtocol, utxoQuery := setup(t, "utxo")
	if _, e := accountapi.New(accountapi.Config{}, accountapi.Deps{}); e == nil {
		t.Fatal("missing deps accepted")
	}
	var typednil *composed.WorkProtocol
	if _, e := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: typednil, Query: accountQuery}); e == nil {
		t.Fatal("nil provider accepted")
	}
	if _, e := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: utxoProtocol, Query: utxoQuery}); e == nil {
		t.Fatal("wrong active model accepted")
	}
	if _, e := utxoapi.New(utxoapi.Config{}, utxoapi.Deps{Protocol: accountProtocol, Query: accountQuery}); e == nil {
		t.Fatal("wrong active model accepted")
	}
	if _, e := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: accountProtocol, Query: utxoQuery}); e == nil {
		t.Fatal("wrong descriptor accepted")
	}
	accountRoutes, e := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: accountProtocol, Query: accountQuery})
	if e != nil {
		t.Fatal(e)
	}
	utxoRoutes, e := utxoapi.New(utxoapi.Config{}, utxoapi.Deps{Protocol: utxoProtocol, Query: utxoQuery})
	if e != nil {
		t.Fatal(e)
	}
	_, otherQuery := setup(t, "account")
	if _, err := wire.New(wire.Config{}, wire.Deps{Query: otherQuery, Modules: []httpcap.RouteProvider{accountRoutes}}); !errors.Is(err, core.ErrLedgerMismatch) {
		t.Fatal("foreign route owner accepted", err)
	}
	if _, err := wire.New(wire.Config{}, wire.Deps{Query: accountQuery, Modules: []httpcap.RouteProvider{accountRoutes, accountRoutes}}); err == nil {
		t.Fatal("duplicate routes accepted")
	}
	if accountRoutes.LedgerID() != accountQuery.LedgerID() || utxoRoutes.LedgerID() != utxoQuery.LedgerID() {
		t.Fatal("owner lost")
	}
	for _, tt := range []struct {
		routes httpcap.RouteProvider
		path   string
		status int
	}{
		{accountRoutes, "/v1/accounts/" + strings.Repeat("00", 32), 200},
		{accountRoutes, "/v1/accounts/00", 400},
		{accountRoutes, "/v1/accounts/" + strings.Repeat("00", 32) + "?at=zz", 400},
		{accountRoutes, "/v1/accounts/" + strings.Repeat("00", 32) + "?at=00&at=01", 400},
		{accountRoutes, "/v1/messages/" + strings.Repeat("ab", 32), 200},
		{accountRoutes, "/v1/messages/ab", 400},
		{accountRoutes, "/v1/system/00/GetCreateFee", 400},
		{accountRoutes, "/v1/system/" + strings.Repeat("00", 32) + "/GetShard?id=0", 400},
		{accountRoutes, "/v1/system/" + strings.Repeat("00", 32) + "/ListShards", 404},
		{utxoRoutes, "/v1/utxos/00/0", 400},
		{utxoRoutes, "/v1/utxos/" + strings.Repeat("00", 32) + "/-1", 400},
		{utxoRoutes, "/v1/utxos/" + strings.Repeat("00", 32) + "/4294967296", 400},
		{utxoRoutes, "/v1/utxos/" + strings.Repeat("00", 32) + "/0", 404},
	} {
		mux := http.NewServeMux()
		for _, route := range tt.routes.Routes() {
			mux.Handle(route.Pattern, route.Handler)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", tt.path, nil))
		if w.Code != tt.status {
			t.Fatal(tt.path, w.Code, w.Body)
		}
		if strings.HasPrefix(tt.path, "/v1/messages/") && w.Code == 200 && !strings.Contains(w.Body.String(), `"found":false`) {
			t.Fatal("unconsumed message reported", w.Body)
		}
	}
}

type closingLedger struct{ api.Ledger }
type closingReader struct{ core.StateReader }

func (r closingReader) Close() error {
	return errors.Join(r.StateReader.Close(), errors.New("secret close failure"))
}
func (l closingLedger) Snapshot(ctx context.Context, id core.ID) (core.StateReader, error) {
	s, e := l.Ledger.Snapshot(ctx, id)
	if e != nil {
		return nil, e
	}
	return closingReader{s}, nil
}
func TestCloseFaultCannotBeReportedAsMissing(t *testing.T) {
	p := testprotocol.New("http")
	l, e := testledger.Open(storage.KVDeps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	pool, e := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, mempool.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	q, e := api.New(api.Config{}, api.Deps{Protocol: p, Ledger: closingLedger{l}, Pool: pool})
	if e != nil {
		t.Fatal(e)
	}
	engine, _ := utxo.New(utxo.Config{Network: "http"})
	module, e := utxoapi.New(utxoapi.Config{}, utxoapi.Deps{Protocol: provider{p, engine}, Query: q})
	if e != nil {
		t.Fatal(e)
	}
	mux := http.NewServeMux()
	for _, r := range module.Routes() {
		mux.Handle(r.Pattern, r.Handler)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/v1/utxos/"+strings.Repeat("00", 32)+"/0", nil))
	if w.Code != 500 || strings.Contains(w.Body.String(), "secret") {
		t.Fatal(w.Code, w.Body)
	}
}

type chainProtocol interface{ core.Protocol }
type provider struct {
	chainProtocol
	engine modelcap.Engine
}

func (p provider) ExecutionModel() modelcap.Engine { return p.engine }

func TestContractQuery(t *testing.T) {
	protocol, q := setup(t, "account")
	routes, err := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: protocol, Query: q})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, route := range routes.Routes() {
		mux.Handle(route.Pattern, route.Handler)
	}
	call := system.Asset.MustCall("BalanceOf", asset.Address{})
	body, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/v1/contracts/query", bytes.NewReader(body)))
	var result struct {
		At     string
		Result account.Receipt
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.At == "" || result.Result.Status != account.StatusSuccess || !bytes.Equal(result.Result.Output, make([]byte, 16)) {
		t.Fatal(w.Code, w.Body)
	}
}

// A query may supply receipt history separately from its state snapshots.
type splitQuery struct {
	api.Snapshots
	history api.BoundReceiptHistory
}

func (q splitQuery) ReceiptHistory() api.BoundReceiptHistory { return q.history }

func TestOptionalReceiptHistoryBinding(t *testing.T) {
	protocol, service := setup(t, "account")
	_, other := setup(t, "account")
	for _, tc := range []struct {
		name       string
		history    api.BoundReceiptHistory
		wantSource bool
	}{{"absent", nil, false}, {"same ledger", service.ReceiptHistory(), true}} {
		t.Run(tc.name, func(t *testing.T) {
			routes, err := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: protocol, Query: splitQuery{service, tc.history}})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, r := range routes.Routes() {
				got[r.Pattern] = true
			}
			if !got["GET /v1/accounts/{address}"] || got["GET /v1/messages/{id}/source"] != tc.wantSource {
				t.Fatal(got)
			}
		})
	}
	_, err := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: protocol, Query: splitQuery{service, other.ReceiptHistory()}})
	if !errors.Is(err, core.ErrLedgerMismatch) {
		t.Fatalf("foreign history: %v", err)
	}
}

type movingQuery struct{ api.Snapshots }

func (q movingQuery) Snapshot(ctx context.Context, _ core.ID) (core.ID, core.StateReader, error) {
	id, s, err := q.Snapshots.Snapshot(ctx, "")
	if err != nil {
		return "", nil, err
	}
	return id, closingReader{s}, nil
}

func TestSnapshotRejectsHeadSubstitution(t *testing.T) {
	_, service := setup(t, "account")
	id, s, err := api.OpenSnapshot(context.Background(), movingQuery{service}, "historical")
	if id != "" || s != nil || err == nil || !strings.Contains(err.Error(), "secret close failure") {
		t.Fatalf("wrong anchor was not rejected and closed: %q %v %v", id, s, err)
	}
}
