package http

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/core"
)

type privacyNetwork struct{ p core.ProtocolDescriptor }

func (n *privacyNetwork) Protocol() core.ProtocolDescriptor                     { return n.p }
func (*privacyNetwork) Start(context.Context) error                             { return nil }
func (*privacyNetwork) Stop(context.Context) error                              { return nil }
func (*privacyNetwork) Addresses() []string                                     { return []string{"secret-address"} }
func (*privacyNetwork) Peers() []string                                         { return []string{"secret-peer"} }
func (*privacyNetwork) Connect(context.Context, string) error                   { return nil }
func (*privacyNetwork) Disconnect(context.Context, string) error                { return nil }
func (*privacyNetwork) Request(context.Context, string, []byte) ([]byte, error) { return nil, nil }
func (*privacyNetwork) Handle(networkcap.Handler) error                         { return nil }
func TestPublicNodeDoesNotExposePeers(t *testing.T) {
	q := service(t)
	s, err := New(Config{}, Deps{Query: q, Network: &privacyNetwork{q.Protocol()}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/v1/node", nil))
	if strings.Contains(w.Body.String(), "secret-") {
		t.Fatal(w.Body.String())
	}
}

type privateModule struct{ module }

func (privateModule) AdminOnly() {}
func TestPublicServerRejectsAdminOnlyRoutes(t *testing.T) {
	q := service(t)
	_, err := New(Config{}, Deps{Query: q, Modules: []httpcap.RouteProvider{privateModule{module: module{s: q}}}})
	if err == nil {
		t.Fatal("public server accepted admin-only provider")
	}
}
