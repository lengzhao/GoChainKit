package http

import (
	"bytes"
	metrics "github.com/lengzhao/GoChainKit/api/metrics"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDisabledAdminDoesNotReportObserversEnabled(t *testing.T) {
	observer := metrics.New()
	s, err := NewAdmin(AdminConfig{}, AdminDeps{Query: service(t), Observer: observer})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range s.Capabilities() {
		if e.Status != capability.Disabled {
			t.Fatal(e)
		}
	}
}

type httpOnlyObserver struct{}

func (httpOnlyObserver) HTTPRequest(string, string, int, time.Duration) {}
func TestAdminMissingOutcomeObserverWarns(t *testing.T) {
	t.Setenv("GCK_TEST_CAP_TOKEN", "report-test-token")
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	defer slog.SetDefault(old)
	s, err := NewAdmin(AdminConfig{Enabled: true, TokenEnv: "GCK_TEST_CAP_TOKEN", AuditFile: filepath.Join(t.TempDir(), "audit.log")}, AdminDeps{Query: service(t), Observer: httpOnlyObserver{}})
	if err != nil {
		t.Fatal(err)
	}
	got := s.Capabilities()
	if got[0].Status != capability.Enabled || got[1].Status != capability.Degraded || !strings.Contains(out.String(), "level=WARN") || !strings.Contains(out.String(), "capability=AdminObserver") {
		t.Fatal(got, out.String())
	}
}
