package ops

import (
	"encoding/json"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/core"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type reportSource struct{}

func (reportSource) Capabilities() []capability.Entry {
	return []capability.Entry{{Component: "ledger", Capability: "TrustedDecoder", Status: capability.Degraded, Reason: "full validation"}}
}
func TestCapabilityRouteReadOnly(t *testing.T) {
	r, err := routes(t, false, Config{})
	if err != nil {
		t.Fatal(err)
	}
	r.d.Capabilities = reportSource{}
	w := get(r, "/capabilities")
	var got []capability.Entry
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != 2 || got[0].Component != "ledger" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Body.String())
	}
	mux := http.NewServeMux()
	for _, rt := range r.Routes() {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/capabilities", nil))
	if w.Code != 405 {
		t.Fatal(w.Code)
	}
	r.d.Capabilities = nil
	w = get(r, "/capabilities")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"MempoolInspector"`) {
		t.Fatal(w.Body.String())
	}
}

type plainOpsPool struct{ core.CandidateReader }

func TestInspectorFallbackReport(t *testing.T) {
	r, err := routes(t, false, Config{})
	if err != nil {
		t.Fatal(err)
	}
	got := r.Capabilities()
	if got[0].Status != capability.Enabled {
		t.Fatal(got)
	}
	r.d.Pool = plainOpsPool{r.d.Pool}
	got = r.Capabilities()
	if got[0].Status != capability.Degraded {
		t.Fatal(got)
	}
}
