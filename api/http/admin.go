package http

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	std "net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/api"
	host "github.com/lengzhao/GoChainKit/api/transport"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
)

// AdminConfig configures the loopback management listener.
//
// Requests are classified by method. Reads (GET, HEAD, OPTIONS: node status,
// /healthz, /readyz, /metrics) are counted in memory and never touch the audit
// file, so monitoring keeps working when the file is full or unwritable.
// Every other method is a mutation: it is written and fsynced to AuditFile
// before it runs and is refused with 503 when that write fails.
type AdminConfig struct {
	Enabled   bool   `json:"enabled"`
	Listen    string `json:"listen"`
	TokenEnv  string `json:"tokenEnv"`
	AuditFile string `json:"auditFile"`
	// AuditMaxBytes caps the active audit file; 0 selects 64 MiB. Unauthenticated
	// records are written only below three quarters of the cap, so failed token
	// attempts cannot consume the space reserved for mutations.
	AuditMaxBytes int64 `json:"auditMaxBytes"`
	// AuditKeep enables built-in size rotation: when a mutation record does not
	// fit, AuditFile is renamed to AuditFile.1 (older files shift up to
	// AuditFile.N, the oldest is deleted) and a new file is started. 0 (the
	// default) disables rotation: a full file refuses mutations until an
	// operator rotates it.
	AuditKeep int `json:"auditKeep"`
}

const (
	defaultAuditMaxBytes = 64 << 20
	minAuditMaxBytes     = 4 << 10
	maxAuditKeep         = 1000
)

type AdminDeps struct {
	Query    *api.Service            `json:"query"`
	Network  networkcap.Network      `json:"network,omitempty"`
	Modules  []httpcap.RouteProvider `json:"modules,omitempty"`
	Observer observe.HTTPObserver    `json:"observer,omitempty"`
}
type peerAdmin interface {
	Ban(context.Context, string) error
	Unban(context.Context, string) error
}
type AdminServer struct {
	cfg        AdminConfig
	deps       AdminDeps
	obs        observe.AdminObserver
	token      [32]byte
	host       *host.Server
	auditMu    sync.Mutex
	auditFile  *os.File
	rejectMu   sync.Mutex
	lastReject time.Time
}

func NewAdmin(c AdminConfig, d AdminDeps) (out *AdminServer, err error) {
	if d.Query == nil {
		return nil, fmt.Errorf("admin: query required")
	}
	s := &AdminServer{cfg: c, deps: d}
	if !c.Enabled {
		return s, nil
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:0"
	}
	addr, _, e := net.SplitHostPort(c.Listen)
	if e != nil || net.ParseIP(addr) == nil || !net.ParseIP(addr).IsLoopback() {
		return nil, fmt.Errorf("admin: listen must be a loopback IP and port")
	}
	token := os.Getenv(c.TokenEnv)
	if c.TokenEnv == "" || token == "" || c.AuditFile == "" {
		return nil, fmt.Errorf("admin: tokenEnv with a nonempty secret and auditFile required")
	}
	if c.AuditMaxBytes == 0 {
		c.AuditMaxBytes = defaultAuditMaxBytes
	}
	if c.AuditMaxBytes < minAuditMaxBytes {
		return nil, fmt.Errorf("admin: auditMaxBytes must be at least %d", minAuditMaxBytes)
	}
	if c.AuditKeep < 0 || c.AuditKeep > maxAuditKeep {
		return nil, fmt.Errorf("admin: auditKeep must be between 0 and %d", maxAuditKeep)
	}
	s.cfg = c
	s.token = sha256.Sum256([]byte(token))
	if !nilValue(d.Network) {
		if e = core.RequireCompatible(s.Protocol(), d.Network); e != nil {
			return nil, e
		}
	} else {
		s.deps.Network = nil
	}
	mux := std.NewServeMux()
	defer func() {
		if r := recover(); r != nil {
			out = nil
			err = fmt.Errorf("admin: conflicting routes: %v", r)
		}
	}()
	mux.HandleFunc("GET /v1/admin/node", s.node)
	mux.HandleFunc("POST /v1/admin/peers/{id}/disconnect", s.mutate("disconnect"))
	mux.HandleFunc("POST /v1/admin/peers/{id}/ban", s.mutate("ban"))
	mux.HandleFunc("DELETE /v1/admin/peers/{id}/ban", s.mutate("unban"))
	for _, m := range d.Modules {
		if nilValue(m) {
			return nil, fmt.Errorf("admin: nil route provider")
		}
		if e = core.RequireCompatible(s.Protocol(), m); e != nil {
			return nil, e
		}
		if m.LedgerID() != s.LedgerID() {
			return nil, core.ErrLedgerMismatch
		}
		for _, route := range m.Routes() {
			mux.Handle(route.Pattern, route.Handler)
		}
	}
	if !nilValue(d.Observer) {
		s.obs, _ = d.Observer.(observe.AdminObserver)
		if nilValue(s.obs) {
			s.obs = nil
			slog.Warn("optional capability unavailable", "component", "admin", "dependency", "observer", "capability", "AdminObserver", "fallback", "admin outcome metrics unavailable")
		}
	}
	handler := std.HandlerFunc(func(w std.ResponseWriter, r *std.Request) {
		raw := r.Header.Get("Authorization")
		supplied := sha256.Sum256([]byte(strings.TrimPrefix(raw, "Bearer ")))
		if !strings.HasPrefix(raw, "Bearer ") || subtle.ConstantTimeCompare(s.token[:], supplied[:]) != 1 {
			s.auditUnauthorized()
			s.report(observe.AdminUnauthenticated, observe.AdminDenied)
			std.Error(w, "unauthorized", std.StatusUnauthorized)
			return
		}
		class := AdminRequestClass(r.Method)
		if class == observe.AdminRead {
			sw := &statusWriter{ResponseWriter: w}
			mux.ServeHTTP(sw, r)
			s.report(class, adminStatus(sw.status, false))
			return
		}
		if err := s.audit("access", r.Method, r.URL.Path, "authorized"); err != nil {
			s.report(class, observe.AdminAuditUnavailable)
			std.Error(w, "audit unavailable", 503)
			return
		}
		failed := &auditFailure{}
		sw := &statusWriter{ResponseWriter: w}
		mux.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), auditFailureKey{}, failed)))
		s.report(class, adminStatus(sw.status, failed.set))
	})
	var actual std.Handler = handler
	var wrap []func(std.Handler) std.Handler
	if !nilValue(d.Observer) {
		actual = recordRoute(handler)
		wrap = append(wrap, observeRequests(d.Observer))
	}
	s.host, e = host.New(host.Config{Listen: c.Listen}, actual, host.Errors{}, wrap...)
	if e != nil {
		return nil, e
	}
	return s, nil
}

// AdminRequestClass classifies an authenticated admin request by method:
// GET, HEAD and OPTIONS are reads (observe.AdminRead) and are not audited;
// every other method is a mutation (observe.AdminMutation). Admin route
// providers must therefore change node state only on non-read methods.
func AdminRequestClass(method string) string {
	switch method {
	case std.MethodGet, std.MethodHead, std.MethodOptions:
		return observe.AdminRead
	}
	return observe.AdminMutation
}

func adminStatus(code int, auditFailed bool) string {
	switch {
	case auditFailed:
		return observe.AdminAuditUnavailable
	case code == 0 || code < 400:
		return observe.AdminOK
	case code == std.StatusUnauthorized:
		return observe.AdminDenied
	case code < 500:
		return observe.AdminClientError
	}
	return observe.AdminServerError
}

// auditFailure lets handlers mark a 503 as caused by the audit file.
type auditFailure struct{ set bool }
type auditFailureKey struct{}

func (s *AdminServer) auditUnavailable(w std.ResponseWriter, r *std.Request) {
	if f, ok := r.Context().Value(auditFailureKey{}).(*auditFailure); ok {
		f.set = true
	}
	std.Error(w, "audit unavailable", 503)
}

func (s *AdminServer) report(class, status string) {
	if s.obs != nil {
		s.obs.AdminRequest(class, status)
	}
}

func (s *AdminServer) Protocol() core.ProtocolDescriptor { return s.deps.Query.Protocol() }
func (s *AdminServer) LedgerID() *core.LedgerIdentity    { return s.deps.Query.LedgerID() }
func (s *AdminServer) Handler() std.Handler {
	if s.host == nil {
		return std.NotFoundHandler()
	}
	return s.host.Handler()
}
func (s *AdminServer) Addresses() []string {
	if s.host == nil {
		return nil
	}
	return s.host.Addresses()
}
func (s *AdminServer) Start(ctx context.Context) error {
	if s.host == nil {
		return nil
	}
	s.auditMu.Lock()
	if s.auditFile != nil {
		s.auditMu.Unlock()
		return fmt.Errorf("admin: already started")
	}
	f, e := os.OpenFile(s.cfg.AuditFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		s.auditMu.Unlock()
		return e
	}
	s.auditFile = f
	if info, err := f.Stat(); err == nil {
		s.reportSize(info.Size())
	}
	s.auditMu.Unlock()
	if e = s.host.Start(ctx); e != nil {
		s.auditMu.Lock()
		s.auditFile = nil
		s.auditMu.Unlock()
		_ = f.Close()
		return e
	}
	return nil
}
func (s *AdminServer) Run(ctx context.Context) error {
	if s.host == nil {
		<-ctx.Done()
		return nil
	}
	return s.host.Run(ctx)
}
func (s *AdminServer) Stop(ctx context.Context) error {
	if s.host == nil {
		return nil
	}
	e := s.host.Stop(ctx)
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if s.auditFile != nil {
		err := s.auditFile.Close()
		s.auditFile = nil
		if e == nil {
			e = err
		}
	}
	return e
}

// auditUnauthorized records at most one failed token check per second, and
// only while the file is below three quarters of its cap: the remaining space
// is reserved for mutations and unauthenticated records never rotate the file.
func (s *AdminServer) auditUnauthorized() {
	s.rejectMu.Lock()
	defer s.rejectMu.Unlock()
	if time.Since(s.lastReject) < time.Second {
		return
	}
	s.lastReject = time.Now()
	_ = s.write(auditRecord("unauthorized", "", "", "rejected"), s.cfg.AuditMaxBytes-s.cfg.AuditMaxBytes/4, false)
}

func auditRecord(action, method, target, result string) []byte {
	b, _ := json.Marshal(map[string]string{"time": time.Now().UTC().Format(time.RFC3339Nano), "action": action, "method": method, "target": target, "result": result})
	return append(b, '\n')
}

// audit durably records one mutation event, rotating the file when enabled.
func (s *AdminServer) audit(action, method, target, result string) error {
	return s.write(auditRecord(action, method, target, result), s.cfg.AuditMaxBytes, s.cfg.AuditKeep > 0)
}

func (s *AdminServer) write(b []byte, limit int64, rotate bool) error {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if s.auditFile == nil {
		return fmt.Errorf("audit unavailable")
	}
	info, e := s.auditFile.Stat()
	if e != nil {
		return e
	}
	size := info.Size()
	if size+int64(len(b)) > limit {
		if !rotate || size == 0 {
			return fmt.Errorf("audit file full")
		}
		if e = s.rotate(); e != nil {
			return e
		}
		size = 0
	}
	if _, e = s.auditFile.Write(b); e != nil {
		return e
	}
	if e = s.auditFile.Sync(); e != nil {
		return e
	}
	s.reportSize(size + int64(len(b)))
	return nil
}

// rotate shifts AuditFile.i to AuditFile.i+1, drops the oldest, renames the
// active file to AuditFile.1 and opens a fresh one. On failure the active file
// stays open when possible, so later writes fail closed with "audit file full".
func (s *AdminServer) rotate() error {
	path := s.cfg.AuditFile
	name := func(i int) string { return fmt.Sprintf("%s.%d", path, i) }
	if e := os.Remove(name(s.cfg.AuditKeep)); e != nil && !os.IsNotExist(e) {
		return e
	}
	for i := s.cfg.AuditKeep - 1; i >= 1; i-- {
		if e := os.Rename(name(i), name(i+1)); e != nil && !os.IsNotExist(e) {
			return e
		}
	}
	if e := os.Rename(path, name(1)); e != nil {
		return e
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		// The old handle now points at AuditFile.1; close it and fail closed.
		_ = s.auditFile.Close()
		s.auditFile = nil
		return e
	}
	_ = s.auditFile.Close()
	s.auditFile = f
	if d, e := os.Open(filepath.Dir(path)); e == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	s.reportSize(0)
	return nil
}

func (s *AdminServer) reportSize(n int64) {
	if s.obs != nil {
		s.obs.AdminAuditBytes(n)
	}
}

func (s *AdminServer) node(w std.ResponseWriter, r *std.Request) {
	out := map[string]any{"protocol": s.Protocol()}
	if s.deps.Network != nil {
		out["addresses"] = s.deps.Network.Addresses()
		out["peers"] = s.deps.Network.Peers()
	}
	WriteJSON(w, 200, out)
}
func (s *AdminServer) mutate(action string) std.HandlerFunc {
	return func(w std.ResponseWriter, r *std.Request) {
		id := r.PathValue("id")
		if e := s.audit(action, r.Method, id, "requested"); e != nil {
			s.auditUnavailable(w, r)
			return
		}
		var e error
		if s.deps.Network == nil {
			e = fmt.Errorf("network unavailable")
		} else {
			switch action {
			case "disconnect":
				e = s.deps.Network.Disconnect(r.Context(), id)
			case "ban", "unban":
				p, ok := s.deps.Network.(peerAdmin)
				if !ok {
					e = fmt.Errorf("persistent bans unavailable")
				} else if action == "ban" {
					e = p.Ban(r.Context(), id)
				} else {
					e = p.Unban(r.Context(), id)
				}
			}
		}
		result := "success"
		if e != nil {
			result = "failure"
		}
		if s.audit(action, r.Method, id, result) != nil {
			s.auditUnavailable(w, r)
			return
		}
		if e != nil {
			std.Error(w, "operation failed", 500)
			return
		}
		w.WriteHeader(204)
	}
}
