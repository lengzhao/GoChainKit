package http

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	std "net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/api"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
	host "github.com/lengzhao/GoChainKit/runtime/http"
)

type AdminConfig struct {
	Enabled   bool   `json:"enabled"`
	Listen    string `json:"listen"`
	TokenEnv  string `json:"tokenEnv"`
	AuditFile string `json:"auditFile"`
}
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
	handler := std.HandlerFunc(func(w std.ResponseWriter, r *std.Request) {
		raw := r.Header.Get("Authorization")
		supplied := sha256.Sum256([]byte(strings.TrimPrefix(raw, "Bearer ")))
		if !strings.HasPrefix(raw, "Bearer ") || subtle.ConstantTimeCompare(s.token[:], supplied[:]) != 1 {
			s.auditUnauthorized()
			std.Error(w, "unauthorized", std.StatusUnauthorized)
			return
		}
		if err := s.audit("access", r.Method, r.URL.Path, "authorized"); err != nil {
			std.Error(w, "audit unavailable", 503)
			return
		}
		mux.ServeHTTP(w, r)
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
func (s *AdminServer) auditUnauthorized() {
	s.rejectMu.Lock()
	defer s.rejectMu.Unlock()
	if time.Since(s.lastReject) < time.Second {
		return
	}
	s.lastReject = time.Now()
	_ = s.audit("unauthorized", "", "", "rejected")
}

const maxAuditBytes = 64 << 20

func (s *AdminServer) audit(action, method, target, result string) error {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if s.auditFile == nil {
		return fmt.Errorf("audit unavailable")
	}
	b, e := json.Marshal(map[string]string{"time": time.Now().UTC().Format(time.RFC3339Nano), "action": action, "method": method, "target": target, "result": result})
	if e != nil {
		return e
	}
	b = append(b, '\n')
	info, e := s.auditFile.Stat()
	if e != nil {
		return e
	}
	if info.Size()+int64(len(b)) > maxAuditBytes {
		return fmt.Errorf("audit file full")
	}
	if _, e = s.auditFile.Write(b); e != nil {
		return e
	}
	return s.auditFile.Sync()
}
func (s *AdminServer) node(w std.ResponseWriter, r *std.Request) {
	if e := s.audit("status", r.Method, r.URL.Path, "requested"); e != nil {
		std.Error(w, "audit unavailable", 503)
		return
	}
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
			std.Error(w, "audit unavailable", 503)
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
			std.Error(w, "audit unavailable", 503)
			return
		}
		if e != nil {
			std.Error(w, "operation failed", 500)
			return
		}
		w.WriteHeader(204)
	}
}
