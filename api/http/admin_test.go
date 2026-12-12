package http

import (
	"context"
	metrics "github.com/lengzhao/GoChainKit/api/metrics"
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

// adminFixture starts an admin listener with ops-like read routes, a module
// mutation route and the metrics registry as observer.
type adminFixture struct {
	s       *AdminServer
	n       *adminTestNetwork
	reg     *metrics.Registry
	path    string
	touched int
}

func newAdminFixture(t *testing.T, c AdminConfig, prefill int) *adminFixture {
	t.Helper()
	t.Setenv("GCK_TEST_ADMIN_TOKEN", "fixture-token")
	q := service(t)
	f := &adminFixture{n: &adminTestNetwork{privacyNetwork: privacyNetwork{q.Protocol()}}, reg: metrics.New(), path: filepath.Join(t.TempDir(), "audit.log")}
	if prefill > 0 {
		if e := os.WriteFile(f.path, []byte(strings.Repeat("x", prefill-1)+"\n"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	routes := module{q, []httpcap.Route{
		{Pattern: "GET /healthz", Handler: ok},
		{Pattern: "GET /readyz", Handler: ok},
		{Pattern: "GET /metrics", Handler: ok},
		{Pattern: "POST /v1/admin/module-action", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { f.touched++; w.WriteHeader(204) })},
	}}
	c.Enabled, c.Listen, c.TokenEnv, c.AuditFile = true, "127.0.0.1:0", "GCK_TEST_ADMIN_TOKEN", f.path
	s, e := NewAdmin(c, AdminDeps{Query: q, Network: f.n, Modules: []httpcap.RouteProvider{routes}, Observer: f.reg})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Start(context.Background()); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	f.s = s
	return f
}

func (f *adminFixture) do(method, path string, token bool) int {
	req := httptest.NewRequest(method, path, nil)
	if token {
		req.Header.Set("Authorization", "Bearer fixture-token")
	}
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	return w.Code
}

func (f *adminFixture) size(t *testing.T) int64 {
	t.Helper()
	info, e := os.Stat(f.path)
	if e != nil {
		t.Fatal(e)
	}
	return info.Size()
}

func (f *adminFixture) metric(t *testing.T, sample string) bool {
	t.Helper()
	var b strings.Builder
	if e := f.reg.WriteMetrics(&b); e != nil {
		t.Fatal(e)
	}
	return strings.Contains(b.String(), sample+"\n")
}

var readPaths = []string{"/healthz", "/readyz", "/metrics", "/v1/admin/node"}

func TestAdminReadsDoNotGrowAudit(t *testing.T) {
	f := newAdminFixture(t, AdminConfig{}, 0)
	for i := 0; i < 250; i++ {
		for _, p := range readPaths {
			if code := f.do("GET", p, true); code != 200 {
				t.Fatal(p, code)
			}
		}
	}
	if n := f.size(t); n != 0 {
		t.Fatalf("read-only access grew the audit file to %d bytes", n)
	}
	if !f.metric(t, `gochainkit_admin_requests_total{class="read",status="ok"} 1000`) {
		t.Fatal("read requests not counted")
	}
}

func TestAdminFullAuditKeepsReadsAndRefusesMutations(t *testing.T) {
	f := newAdminFixture(t, AdminConfig{AuditMaxBytes: minAuditMaxBytes}, minAuditMaxBytes)
	for _, p := range readPaths {
		if code := f.do("GET", p, true); code != 200 {
			t.Fatal(p, code)
		}
	}
	if code := f.do("HEAD", "/healthz", true); code != 200 {
		t.Fatal("HEAD", code)
	}
	for _, m := range [][2]string{{"POST", "/v1/admin/peers/peer-1/ban"}, {"DELETE", "/v1/admin/peers/peer-1/ban"}, {"POST", "/v1/admin/peers/peer-1/disconnect"}, {"POST", "/v1/admin/module-action"}} {
		if code := f.do(m[0], m[1], true); code != 503 {
			t.Fatal(m, code)
		}
	}
	if len(f.n.banned) != 0 || f.touched != 0 || f.size(t) != minAuditMaxBytes {
		t.Fatal(f.n.banned, f.touched, f.size(t))
	}
	if !f.metric(t, `gochainkit_admin_requests_total{class="mutation",status="audit_unavailable"} 4`) || !f.metric(t, `gochainkit_admin_requests_total{class="read",status="ok"} 5`) {
		t.Fatal("outcomes not counted")
	}
	if !f.metric(t, `gochainkit_admin_audit_file_bytes 4096`) {
		t.Fatal("audit size not reported")
	}
}

func TestAdminUnwritableAuditKeepsReadsAndRefusesMutations(t *testing.T) {
	f := newAdminFixture(t, AdminConfig{}, 0)
	if e := f.s.auditFile.Close(); e != nil {
		t.Fatal(e)
	}
	for _, p := range readPaths {
		if code := f.do("GET", p, true); code != 200 {
			t.Fatal(p, code)
		}
	}
	if code := f.do("POST", "/v1/admin/peers/peer-1/ban", true); code != 503 || len(f.n.banned) != 0 {
		t.Fatal(code, f.n.banned)
	}
	if code := f.do("POST", "/v1/admin/module-action", true); code != 503 || f.touched != 0 {
		t.Fatal(code, f.touched)
	}
}

func TestAdminMutationsAreAudited(t *testing.T) {
	f := newAdminFixture(t, AdminConfig{}, 0)
	if code := f.do("POST", "/v1/admin/peers/peer-9/ban", true); code != 204 {
		t.Fatal(code)
	}
	if code := f.do("POST", "/v1/admin/module-action", true); code != 204 || f.touched != 1 {
		t.Fatal(code, f.touched)
	}
	data, e := os.ReadFile(f.path)
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{`"action":"ban","method":"POST","result":"requested","target":"peer-9"`, `"action":"ban","method":"POST","result":"success","target":"peer-9"`, `"target":"/v1/admin/module-action"`} {
		if !strings.Contains(string(data), want) {
			t.Fatal(want, string(data))
		}
	}
	if !f.metric(t, `gochainkit_admin_requests_total{class="mutation",status="ok"} 2`) {
		t.Fatal("mutations not counted")
	}
}

func TestAdminUnauthorizedRecordsCannotFillAudit(t *testing.T) {
	limit := int64(minAuditMaxBytes)
	f := newAdminFixture(t, AdminConfig{AuditMaxBytes: limit}, int(limit-limit/4))
	if code := f.do("GET", "/metrics", false); code != 401 {
		t.Fatal(code)
	}
	if n := f.size(t); n != limit-limit/4 {
		t.Fatalf("unauthenticated record written into the mutation reserve: %d", n)
	}
	if code := f.do("POST", "/v1/admin/peers/peer-1/ban", true); code != 204 || len(f.n.banned) != 1 {
		t.Fatal(code, f.n.banned)
	}
	if !f.metric(t, `gochainkit_admin_requests_total{class="unauthenticated",status="denied"} 1`) {
		t.Fatal("denied request not counted")
	}
}

func TestAdminAuditRotation(t *testing.T) {
	f := newAdminFixture(t, AdminConfig{AuditMaxBytes: minAuditMaxBytes, AuditKeep: 2}, 0)
	for i := 0; i < 100; i++ {
		if code := f.do("POST", "/v1/admin/peers/peer-1/ban", true); code != 204 {
			t.Fatal(i, code)
		}
	}
	if len(f.n.banned) != 100 {
		t.Fatal(len(f.n.banned))
	}
	for _, p := range []string{f.path, f.path + ".1", f.path + ".2"} {
		info, e := os.Stat(p)
		if e != nil || info.Size() > minAuditMaxBytes || info.Size() == 0 {
			t.Fatal(p, info, e)
		}
	}
	if _, e := os.Stat(f.path + ".3"); !os.IsNotExist(e) {
		t.Fatal("kept more than auditKeep rotated files", e)
	}
}

func TestAdminRejectsInvalidAuditLimits(t *testing.T) {
	t.Setenv("GCK_TEST_ADMIN_TOKEN", "token")
	q := service(t)
	for _, c := range []AdminConfig{{AuditMaxBytes: -1}, {AuditMaxBytes: 100}, {AuditKeep: -1}, {AuditKeep: maxAuditKeep + 1}} {
		c.Enabled, c.Listen, c.TokenEnv, c.AuditFile = true, "127.0.0.1:0", "GCK_TEST_ADMIN_TOKEN", "audit"
		if _, err := NewAdmin(c, AdminDeps{Query: q}); err == nil {
			t.Fatalf("accepted %+v", c)
		}
	}
}

func TestAdminRequestClass(t *testing.T) {
	for m, want := range map[string]string{"GET": "read", "HEAD": "read", "OPTIONS": "read", "POST": "mutation", "PUT": "mutation", "PATCH": "mutation", "DELETE": "mutation", "PROPFIND": "mutation"} {
		if got := AdminRequestClass(m); got != want {
			t.Fatal(m, got)
		}
	}
}
