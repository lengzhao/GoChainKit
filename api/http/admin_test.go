package http

import (
	"context"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type adminTestNetwork struct {
	privacyNetwork
	banned []string
}

func (n *adminTestNetwork) Ban(_ context.Context, id string) error {
	n.banned = append(n.banned, id)
	return nil
}
func (n *adminTestNetwork) Unban(_ context.Context, id string) error { return nil }
func TestAdminAuthorizationAndAudit(t *testing.T) {
	t.Setenv("GCK_TEST_ADMIN_TOKEN", "a-strong-test-token")
	q := service(t)
	n := &adminTestNetwork{privacyNetwork: privacyNetwork{q.Protocol()}}
	path := filepath.Join(t.TempDir(), "audit.log")
	s, err := NewAdmin(AdminConfig{Enabled: true, Listen: "127.0.0.1:0", TokenEnv: "GCK_TEST_ADMIN_TOKEN", AuditFile: path}, AdminDeps{Query: q, Network: n})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())
	req := httptest.NewRequest("POST", "/v1/admin/peers/peer-1/ban", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != 401 || len(n.banned) != 0 {
		t.Fatal(w.Code, n.banned)
	}
	req = httptest.NewRequest("POST", "/v1/admin/peers/peer-1/ban", nil)
	req.Header.Set("Authorization", "Bearer a-strong-test-token")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != 204 || len(n.banned) != 1 {
		t.Fatal(w.Code, w.Body, n.banned)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "peer-1") || strings.Contains(string(data), "a-strong-test-token") {
		t.Fatal(string(data), err)
	}
}
func TestAdminRejectsUnsafeConfiguration(t *testing.T) {
	t.Setenv("GCK_TEST_ADMIN_TOKEN", "token")
	q := service(t)
	for _, c := range []AdminConfig{{Enabled: true, Listen: "0.0.0.0:8080", TokenEnv: "GCK_TEST_ADMIN_TOKEN", AuditFile: "audit"}, {Enabled: true, Listen: "127.0.0.1:0", TokenEnv: "MISSING_ADMIN_TOKEN", AuditFile: "audit"}, {Enabled: true, Listen: "127.0.0.1:0", TokenEnv: "GCK_TEST_ADMIN_TOKEN"}} {
		if _, err := NewAdmin(c, AdminDeps{Query: q}); err == nil {
			t.Fatalf("accepted %+v", c)
		}
	}
}

func TestAdminDisabledAndOpsAuthorization(t *testing.T) {
	q := service(t)
	disabled, e := NewAdmin(AdminConfig{}, AdminDeps{Query: q})
	if e != nil {
		t.Fatal(e)
	}
	if e = disabled.Start(context.Background()); e != nil || len(disabled.Addresses()) != 0 {
		t.Fatal(e, disabled.Addresses())
	}
	t.Setenv("GCK_TEST_ADMIN_TOKEN", "another-token")
	routes := module{q, []httpcap.Route{{Pattern: "GET /metrics", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("metric")) })}}}
	s, e := NewAdmin(AdminConfig{Enabled: true, Listen: "127.0.0.1:0", TokenEnv: "GCK_TEST_ADMIN_TOKEN", AuditFile: filepath.Join(t.TempDir(), "audit")}, AdminDeps{Query: q, Modules: []httpcap.RouteProvider{routes}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Start(context.Background()); e != nil {
		t.Fatal(e)
	}
	defer s.Stop(context.Background())
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer another-token")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != 200 || w.Body.String() != "metric" {
		t.Fatal(w.Code, w.Body)
	}
}

func TestAdminRefusesMutationWhenAuditFails(t *testing.T) {
	t.Setenv("GCK_TEST_ADMIN_TOKEN", "audit-test-token")
	q := service(t)
	n := &adminTestNetwork{privacyNetwork: privacyNetwork{q.Protocol()}}
	s, e := NewAdmin(AdminConfig{Enabled: true, Listen: "127.0.0.1:0", TokenEnv: "GCK_TEST_ADMIN_TOKEN", AuditFile: filepath.Join(t.TempDir(), "audit")}, AdminDeps{Query: q, Network: n})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Start(context.Background()); e != nil {
		t.Fatal(e)
	}
	defer s.Stop(context.Background())
	if e = s.auditFile.Close(); e != nil {
		t.Fatal(e)
	}
	req := httptest.NewRequest("POST", "/v1/admin/peers/peer-1/ban", nil)
	req.Header.Set("Authorization", "Bearer audit-test-token")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != 503 || len(n.banned) != 0 {
		t.Fatal(w.Code, n.banned)
	}
}

func TestUnauthorizedAuditIsRateLimitedAndOmitsTarget(t *testing.T) {
	t.Setenv("GCK_TEST_ADMIN_TOKEN", "audit-test-token")
	q := service(t)
	path := filepath.Join(t.TempDir(), "audit")
	s, e := NewAdmin(AdminConfig{Enabled: true, Listen: "127.0.0.1:0", TokenEnv: "GCK_TEST_ADMIN_TOKEN", AuditFile: path}, AdminDeps{Query: q})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Start(context.Background()); e != nil {
		t.Fatal(e)
	}
	defer s.Stop(context.Background())
	for i := 0; i < 20; i++ {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/attacker-controlled", nil))
		if w.Code != 401 {
			t.Fatal(w.Code)
		}
	}
	data, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	if lines := strings.Count(string(data), "\n"); lines < 1 || lines >= 20 || strings.Contains(string(data), "attacker-controlled") {
		t.Fatal(string(data))
	}
}
