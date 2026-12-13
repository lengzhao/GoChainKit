package startup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lengzhao/GoChainKit/api"
	_ "github.com/lengzhao/GoChainKit/api/height"
	_ "github.com/lengzhao/GoChainKit/api/http"
	_ "github.com/lengzhao/GoChainKit/api/http/account"
	_ "github.com/lengzhao/GoChainKit/api/http/bitcoin"
	_ "github.com/lengzhao/GoChainKit/api/http/evm"
	_ "github.com/lengzhao/GoChainKit/api/http/height"
	_ "github.com/lengzhao/GoChainKit/api/http/ops"
	_ "github.com/lengzhao/GoChainKit/api/http/utxo"
	_ "github.com/lengzhao/GoChainKit/api/metrics"
	_ "github.com/lengzhao/GoChainKit/api/transactions"
	_ "github.com/lengzhao/GoChainKit/builder"
	_ "github.com/lengzhao/GoChainKit/builder/selector"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	_ "github.com/lengzhao/GoChainKit/consensus"
	"github.com/lengzhao/GoChainKit/core"
	_ "github.com/lengzhao/GoChainKit/keystore"
	_ "github.com/lengzhao/GoChainKit/keystore/ed25519"
	_ "github.com/lengzhao/GoChainKit/keystore/secret"
	_ "github.com/lengzhao/GoChainKit/keystore/signer"
	_ "github.com/lengzhao/GoChainKit/mempool"
	_ "github.com/lengzhao/GoChainKit/model/account"
	_ "github.com/lengzhao/GoChainKit/model/bitcoin"
	_ "github.com/lengzhao/GoChainKit/model/bitcoin/adapter"
	_ "github.com/lengzhao/GoChainKit/model/evm"
	_ "github.com/lengzhao/GoChainKit/model/evm/adapter"
	_ "github.com/lengzhao/GoChainKit/model/utxo"
	_ "github.com/lengzhao/GoChainKit/network"
	_ "github.com/lengzhao/GoChainKit/network/identity"
	_ "github.com/lengzhao/GoChainKit/network/router"
	_ "github.com/lengzhao/GoChainKit/node"
	_ "github.com/lengzhao/GoChainKit/node/application"
	_ "github.com/lengzhao/GoChainKit/node/capabilities"
	_ "github.com/lengzhao/GoChainKit/protocol/composed"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	_ "github.com/lengzhao/GoChainKit/protocol/powkv"
	_ "github.com/lengzhao/GoChainKit/replication"
	_ "github.com/lengzhao/GoChainKit/replication/body"
	_ "github.com/lengzhao/GoChainKit/replication/materializer"
	_ "github.com/lengzhao/GoChainKit/storage"
	_ "github.com/lengzhao/GoChainKit/storage/admin"
	_ "github.com/lengzhao/GoChainKit/storage/archive"
	_ "github.com/lengzhao/GoChainKit/storage/backend"
	_ "github.com/lengzhao/GoChainKit/storage/journal"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/app/launch"
)

func execute(t *testing.T, ctx context.Context, args ...string) (error, string) {
	t.Helper()
	var out bytes.Buffer
	err := launch.Execute(ctx, Profile().Bootstrap, launch.Invocation{Args: args, Out: &out})
	return err, out.String()
}

func TestStartupHelpAndInvalidArgumentsDoNotLoadConfig(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"--help", "--config", "/missing/config"}, 0},
		{[]string{"--run-for=-1s", "--config", "/missing/config"}, 2},
		{[]string{"--run-for=bad"}, 2},
		{[]string{"--unknown"}, 2},
		{[]string{"unexpected"}, 2},
	} {
		err, out := execute(t, context.Background(), tc.args...)
		var stderr bytes.Buffer
		if code := Profile().Finish(err, &stderr); code != tc.code {
			t.Fatalf("%v: code %d: %v", tc.args, code, err)
		}
		if tc.code == 0 && !strings.Contains(out, "--run-for") {
			t.Fatalf("missing help: %q", out)
		}
	}
}

func TestStartupBoundedNodeAndReopen(t *testing.T) {
	data, err := os.ReadFile("../../presets/single.yaml")
	if err != nil {
		t.Fatal(err)
	}
	config := strings.ReplaceAll(string(data), "data/chain.db", filepath.Join(t.TempDir(), "chain.db"))
	config = strings.ReplaceAll(config, "127.0.0.1:8080", "127.0.0.1:0")
	path := filepath.Join(t.TempDir(), "node.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		// The run-for timer starts before config decoding and plugin assembly, so
		// leave enough headroom for slow race-enabled CI runners to reach the API
		// report before the bounded run cancels start-up.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err, out := execute(t, ctx, "--config", path, "--run-for", "1s")
		cancel()
		if err != nil || !strings.Contains(out, "API: http://127.0.0.1:") || !strings.Contains(out, "capability=AdmissionChecker status=enabled") || !strings.Contains(out, "capability=MempoolInspector status=enabled") || !strings.Contains(out, "capability=TrustedDecoder status=enabled") {
			t.Fatalf("bounded run: %v output=%q", err, out)
		}
	}
}

var testKindSequence atomic.Uint64

type failedMain struct {
	business, cleanup error
	wait              bool
	started           chan struct{}
}

func (m *failedMain) Run(ctx context.Context) error {
	if m.started != nil {
		close(m.started)
	}
	if m.wait {
		<-ctx.Done()
	}
	return m.business
}
func (m *failedMain) Close(context.Context) error { return m.cleanup }

func TestStartupPreservesBusinessAndCleanupFailures(t *testing.T) {
	boom := errors.New("business failed")
	cleanup := errors.New("cleanup failed")
	for _, tc := range []struct {
		name              string
		business, cleanup error
		wait              bool
	}{
		{"business", boom, nil, false},
		{"cleanup", nil, cleanup, true},
		{"mixed", boom, cleanup, true},
		{"business-usage", &launch.UsageError{Reason: "business usage failure"}, nil, false},
		{"committed-cancel", &core.CommittedError{Cause: context.Canceled}, nil, true},
		{"transaction-cancel", &core.TransactionError{Cause: context.Canceled}, nil, true},
		{"service-cancel", &replicationcap.LocalServiceError{Cause: context.Canceled}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := fmt.Sprintf("test/startup/%s/%d", tc.name, testKindSequence.Add(1))
			pluginkit.Register(kind, func() (*failedMain, error) {
				return &failedMain{business: tc.business, cleanup: tc.cleanup, wait: tc.wait}, nil
			})
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("main: {use: "+kind+"}"), 0600); err != nil {
				t.Fatal(err)
			}
			// The bounded-run timer starts before config loading, so a short
			// deadline can expire before Run is entered under load; that is a
			// clean bounded exit, not this test's subject. Immediate failures
			// get a deadline that never fires; waiting cases a generous one.
			runFor := "10s"
			if tc.wait {
				runFor = "500ms"
			}
			err, _ := execute(t, context.Background(), "--config", path, "--run-for", runFor)
			var stderr bytes.Buffer
			if Profile().Finish(err, &stderr) != 1 {
				t.Fatalf("failure reported as success/usage: %v", err)
			}
			for _, want := range []error{tc.business, tc.cleanup} {
				if want != nil && !errors.Is(err, want) {
					t.Fatalf("lost %v: %v", want, err)
				}
			}
		})
	}
}

func TestStartupParentCancellationPreservesCommittedFailure(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprint(committed), func(t *testing.T) {
			started := make(chan struct{})
			var failure error = context.Canceled
			wantCode := 0
			if committed {
				failure = &core.CommittedError{Cause: context.Canceled}
				wantCode = 1
			}
			kind := fmt.Sprintf("test/startup/parent-cancel/%d", testKindSequence.Add(1))
			pluginkit.Register(kind, func() (*failedMain, error) { return &failedMain{business: failure, wait: true, started: started}, nil })
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("main: {use: "+kind+"}"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			go func() {
				select {
				case <-started:
					cancel()
				case <-ctx.Done():
				}
			}()
			err, _ := execute(t, ctx, "--config", path)
			var stderr bytes.Buffer
			if code := Profile().Finish(err, &stderr); code != wantCode {
				t.Fatalf("exit=%d want=%d: %v", code, wantCode, err)
			}
			if committed && !errors.Is(err, failure) {
				t.Fatalf("committed failure lost: %v", err)
			}
		})
	}
}

// This protocol deliberately hides optional extensions while preserving the
// required protocol contract. Startup must describe the resulting fallbacks.
type requiredProtocol interface{ core.Protocol }
type protocolWithoutOptional struct{ requiredProtocol }

func init() {
	pluginkit.Register("test/no-optional-protocol", func(c kv.Config) (core.Protocol, error) {
		p, err := kv.New(c)
		if err != nil {
			return nil, err
		}
		return protocolWithoutOptional{p}, nil
	})
}
func TestRealStartupWarnsForConfiguredMissingCapability(t *testing.T) {
	data, err := os.ReadFile("../../presets/single.yaml")
	if err != nil {
		t.Fatal(err)
	}
	config := strings.ReplaceAll(string(data), "data/chain.db", filepath.Join(t.TempDir(), "chain.db"))
	config = strings.ReplaceAll(config, "127.0.0.1:8080", "127.0.0.1:0")
	config = strings.Replace(config, "use: protocol/kv\n", "use: test/no-optional-protocol\n", 1)
	config = strings.Replace(config, ", height: protocol", "", 1)
	path := filepath.Join(t.TempDir(), "node.yaml")
	if err = os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	err, out := execute(t, context.Background(), "--config", path, "--run-for", "1s")
	if err != nil {
		t.Fatal(err, out)
	}
	for _, want := range []string{"WARN capability: component=ledger dependency=protocol capability=TrustedDecoder status=degraded", "WARN capability: component=pool dependency=protocol/ledger capability=AdmissionChecker status=degraded"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %s", want, out)
		}
	}
}
