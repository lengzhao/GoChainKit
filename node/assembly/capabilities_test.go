package assembly

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/lengzhao/GoChainKit/cap/capability"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	"github.com/lengzhao/pluginkit/app/launch"
	"github.com/lengzhao/pluginkit/build"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStartupAndOpsUseSameConsumerReport(t *testing.T) {
	data, err := os.ReadFile("../../presets/single.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.ReplaceAll(string(data), "data/chain.db", filepath.Join(t.TempDir(), "chain.db"))
	cfg = strings.ReplaceAll(cfg, "127.0.0.1:8080", "127.0.0.1:0")
	root, result, err := Load(context.Background(), strings.NewReader(cfg))
	if err != nil {
		t.Fatal(err)
	}
	ops, err := build.RequireByID[httpcap.RouteProvider](result, "ops", "api-ops")
	if err != nil {
		t.Fatal(err)
	}
	var handler http.Handler
	for _, route := range ops.Routes() {
		if route.Pattern == "GET /capabilities" {
			handler = route.Handler
		}
	}
	if handler == nil {
		t.Fatal("capability route missing")
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/capabilities", nil))
	var entries []capability.Entry
	if err = json.Unmarshal(w.Body.Bytes(), &entries); err != nil || len(entries) < 7 {
		t.Fatal(err, w.Body.String())
	}
	var output bytes.Buffer
	root.(launch.InvocationReceiver).SetInvocation(launch.Invocation{Out: &output})
	api, err := build.RequireByID[httpcap.Server](result, "api", "api")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ready := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if len(api.Addresses()) > 0 {
					close(ready)
					cancel()
					return
				}
			}
		}
	}()
	if err = root.Run(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	default:
		t.Fatal("node API did not start")
	}
	for _, e := range entries {
		line := fmt.Sprintf("component=%s dependency=%s capability=%s status=%s reason=%s", e.Component, e.Dependency, e.Capability, e.Status, e.Reason)
		if !strings.Contains(output.String(), line) {
			t.Fatalf("startup omitted ops entry %q: %s", line, output.String())
		}
	}
}
