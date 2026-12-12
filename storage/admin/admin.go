// Package admin provides an opt-in, filesystem-authorized local export socket.
package admin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lengzhao/pluginkit"
)

type Exporter interface {
	ExportSnapshot(context.Context, io.Writer) error
}
type Config struct {
	Socket string `json:"socket"`
}
type Deps struct {
	Ledger Exporter `json:"ledger"`
}
type Server struct {
	cfg      Config
	ledger   Exporter
	mu       sync.Mutex
	listener *net.UnixListener
	server   *http.Server
	active   chan struct{}
}

func init() { pluginkit.Register("storage/admin", New) }
func privateDirectory(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("admin socket requires an absolute path")
	}
	st, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return errors.New("admin socket parent must be a private directory (0700)")
	}
	return nil
}
func New(c Config, d Deps) (*Server, error) {
	if d.Ledger == nil {
		return nil, errors.New("snapshot ledger required")
	}
	if err := privateDirectory(c.Socket); err != nil {
		return nil, err
	}
	return &Server{cfg: c, ledger: d.Ledger, active: make(chan struct{}, 1)}, nil
}
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.server != nil {
		return errors.New("admin already started")
	}
	if err := privateDirectory(s.cfg.Socket); err != nil {
		return err
	}
	// Never remove an existing socket/file: it may belong to a live node.
	if _, err := os.Lstat(s.cfg.Socket); err == nil {
		return errors.New("admin socket already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.cfg.Socket, Net: "unix"})
	if err != nil {
		return err
	}
	if err := os.Chmod(s.cfg.Socket, 0600); err != nil {
		l.Close()
		return err
	}
	s.listener = l
	s.server = &http.Server{Handler: http.HandlerFunc(s.export), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second, WriteTimeout: 30 * time.Minute, MaxHeaderBytes: 8192, BaseContext: func(net.Listener) context.Context { return ctx }}
	return nil
}
func (s *Server) Run(ctx context.Context) error {
	s.mu.Lock()
	server, l := s.server, s.listener
	s.mu.Unlock()
	if server == nil {
		return errors.New("admin not started")
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			server.Close()
		case <-done:
		}
	}()
	err := server.Serve(l)
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	server, listener := s.server, s.listener
	s.mu.Unlock()
	if server == nil {
		return nil
	}
	err := server.Shutdown(ctx)
	if err != nil {
		err = errors.Join(err, server.Close())
	}
	// Start can succeed before a later resource fails, without Run ever calling
	// Serve. Shutdown does not own that listener yet, so close it explicitly.
	if listener != nil {
		if e := listener.Close(); e != nil && !errors.Is(e, net.ErrClosed) {
			err = errors.Join(err, e)
		}
	}
	return err
}

type countingWriter struct {
	w http.ResponseWriter
	n int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.n += int64(n)
	return n, err
}
func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/snapshot" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", 405)
		return
	}
	select {
	case s.active <- struct{}{}:
		defer func() { <-s.active }()
	default:
		http.Error(w, "snapshot already running", 409)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	w.Header().Set("Content-Type", "application/octet-stream")
	output := &countingWriter{w: w}
	if err := s.ledger.ExportSnapshot(ctx, output); err != nil {
		if output.n == 0 {
			http.Error(w, fmt.Sprintf("snapshot failed: %v", err), 500)
			return
		}
		// Terminate chunked transfer without an EOF so CLI discards partial data.
		panic(http.ErrAbortHandler)
	}
}
