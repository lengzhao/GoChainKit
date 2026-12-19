package integration

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	apihttp "github.com/lengzhao/GoChainKit/api/http"
	network "github.com/lengzhao/GoChainKit/network"
	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/GoChainKit/node/devnet"
	"github.com/lengzhao/GoChainKit/node/devnet/authority"
	"github.com/lengzhao/GoChainKit/node/devnet/utxopow"
	"github.com/lengzhao/pluginkit/build"
	"gopkg.in/yaml.v3"
)

// presetGraph decodes a shipped preset so tests exercise the real plugin graph.
func presetGraph(t *testing.T, name string) map[string]any {
	t.Helper()
	data, e := os.ReadFile("../../presets/" + name)
	if e != nil {
		t.Fatal(e)
	}
	cfg, e := assembly.Decode(bytes.NewReader(data))
	if e != nil {
		t.Fatal(e)
	}
	return cfg.Plugins
}

func scrapeMetrics(t *testing.T, url string) string {
	t.Helper()
	req, e := http.NewRequest("GET", url+"/metrics", nil)
	if e != nil {
		t.Fatal(e)
	}
	req.Header.Set("Authorization", "Bearer integration-admin-token")
	resp, e := apiClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	body, e := io.ReadAll(resp.Body)
	if e != nil || resp.StatusCode != 200 {
		t.Fatalf("scrape: %d %v", resp.StatusCode, e)
	}
	return string(body)
}

// startObservedGraph explicitly enables the separately authenticated ops listener.
func startObservedGraph(t *testing.T, graph map[string]any) (string, string, *build.Result) {
	t.Helper()
	t.Setenv("GCK_INTEGRATION_ADMIN_TOKEN", "integration-admin-token")
	graph["admin"] = map[string]any{"use": "api/http/admin", "config": map[string]any{"enabled": true, "listen": "127.0.0.1:0", "tokenEnv": "GCK_INTEGRATION_ADMIN_TOKEN", "auditFile": filepath.Join(t.TempDir(), "audit.log")}, "deps": map[string]any{"query": "api-query", "modules": []string{"api-ops"}, "observer": "metrics"}}
	deps := graph["node"].(map[string]any)["deps"].(map[string]any)
	appendName := func(key string) {
		switch old := deps[key].(type) {
		case []any:
			deps[key] = append(old, "admin")
		case []string:
			deps[key] = append(old, "admin")
		case nil:
			deps[key] = []string{"admin"}
		default:
			t.Fatalf("unexpected %s: %T", key, old)
		}
	}
	appendName("resources")
	appendName("workers")
	public, result, stop := startAPIGraph(t, graph)
	admin, e := build.RequireByID[*apihttp.AdminServer](result, "admin", "admin")
	if e != nil {
		t.Fatal(e)
	}
	var noErr error
	waitStarted(t, "admin API", func() bool { return len(admin.Addresses()) != 0 }, nil, &noErr, stop)
	return public, admin.Addresses()[0], result
}

// metricValue returns the sample value of one exact series, or -1 if absent.
func metricValue(body, series string) float64 {
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`).FindStringSubmatch(body)
	if m == nil {
		return -1
	}
	v, e := strconv.ParseFloat(m[1], 64)
	if e != nil {
		return -1
	}
	return v
}

func waitMetrics(t *testing.T, url string, ok func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		body := scrapeMetrics(t, url)
		if ok(body) {
			return body
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics condition not reached:\n%s", body)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSinglePresetExposesChainStorageAndHTTPMetrics(t *testing.T) {
	graph := presetGraph(t, "single.yaml")
	plugin := func(id string) map[string]any { return graph[id].(map[string]any) }
	plugin("backend")["config"] = map[string]any{"path": filepath.Join(t.TempDir(), "chain.db")}
	plugin("api")["config"] = map[string]any{"listen": "127.0.0.1:0"}
	plugin("consensus")["config"] = map[string]any{"interval": "20ms"}
	url, metricsURL, _ := startObservedGraph(t, graph)

	apiCall(t, url+"/v1/blocks/zz", "GET", nil, 400)
	apiCall(t, url+"/metrics", "GET", nil, 404)
	resp, err := apiClient.Get(metricsURL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated metrics: %d", resp.StatusCode)
	}
	body := waitMetrics(t, metricsURL, func(b string) bool {
		return metricValue(b, "gochainkit_blocks_produced_total") >= 3 && metricValue(b, "gochainkit_chain_head_height") >= 3
	})
	for series, want := range map[string]float64{
		"gochainkit_blocks_imported_total":                                                  0,
		`gochainkit_storage_errors_total{op="read"}`:                                        0,
		`gochainkit_storage_errors_total{op="commit"}`:                                      0,
		`gochainkit_mempool_rejected_total{reason="invalid"}`:                               0,
		`gochainkit_http_requests_total{route="/v1/blocks/{id}",method="GET",status="400"}`: 1,
	} {
		if got := metricValue(body, series); got != want {
			t.Fatalf("%s = %v, want %v\n%s", series, got, want, body)
		}
	}
	if metricValue(body, `gochainkit_http_requests_total{route="/metrics",method="GET",status="200"}`) < 1 {
		t.Fatalf("scrapes not counted\n%s", body)
	}
}

func TestPoWPresetReportsProductionImportAndSyncGap(t *testing.T) {
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "integration-only-password")
	node := func(mining bool, seeds []string) (string, *build.Result) {
		graph := presetGraph(t, "pow.yaml")
		plugin := func(id string) map[string]any { return graph[id].(map[string]any) }
		dir := t.TempDir()
		plugin("backend")["config"] = map[string]any{"path": filepath.Join(dir, "chain.db")}
		plugin("keys")["config"] = map[string]any{"directory": filepath.Join(dir, "keys")}
		plugin("network")["config"] = map[string]any{"listen": []string{"/ip4/127.0.0.1/tcp/0"}, "seeds": seeds}
		plugin("api")["config"] = map[string]any{"listen": "127.0.0.1:0"}
		plugin("consensus")["config"] = map[string]any{"interval": "20ms", "mining": mining}
		plugin("replication")["config"] = map[string]any{"interval": "50ms"}
		_, metricsURL, result := startObservedGraph(t, graph)
		return metricsURL, result
	}
	minerURL, miner := node(true, nil)
	transport, e := build.RequireByID[*network.Transport](miner, "network", "network")
	if e != nil {
		t.Fatal(e)
	}
	waitMetrics(t, minerURL, func(b string) bool { return metricValue(b, "gochainkit_blocks_produced_total") >= 3 })
	followerURL, _ := node(false, transport.Addresses())

	body := waitMetrics(t, followerURL, func(b string) bool {
		return metricValue(b, "gochainkit_blocks_imported_total") >= 3 &&
			metricValue(b, "gochainkit_sync_best_peer_height") >= 3 &&
			metricValue(b, "gochainkit_network_peers") >= 1
	})
	if metricValue(body, "gochainkit_blocks_produced_total") != 0 {
		t.Fatalf("follower counted production\n%s", body)
	}
	for _, series := range []string{"gochainkit_sync_gap_blocks", "gochainkit_sync_local_height", "gochainkit_chain_head_height", "gochainkit_chain_reorgs_total"} {
		if metricValue(body, series) < 0 {
			t.Fatalf("missing %s\n%s", series, body)
		}
	}
	if metricValue(body, "gochainkit_pow_difficulty") <= 0 {
		t.Fatalf("follower lacks head difficulty\n%s", body)
	}
	// The miner sees the follower as a peer at a height not above its own.
	body = waitMetrics(t, minerURL, func(b string) bool { return metricValue(b, "gochainkit_sync_best_peer_height") >= 0 })
	if metricValue(body, "gochainkit_blocks_produced_total") < 3 || metricValue(body, `gochainkit_storage_errors_total{op="commit"}`) != 0 {
		t.Fatalf("miner metrics\n%s", body)
	}
}

// graphOverrides points a decoded graph at ephemeral ports, fast schedules and,
// when dir is set, temporary state. Generated configurations already keep
// their state (and keys) in a temporary directory.
func graphOverrides(graph map[string]any, dir string) {
	set := func(id, key string, v any) {
		p, ok := graph[id].(map[string]any)
		if !ok {
			return
		}
		cfg, _ := p["config"].(map[string]any)
		if cfg == nil {
			cfg = map[string]any{}
			p["config"] = cfg
		}
		cfg[key] = v
	}
	if dir != "" {
		set("backend", "path", filepath.Join(dir, "chain.db"))
		set("archive-backend", "path", filepath.Join(dir, "archive.db"))
		set("keys", "directory", filepath.Join(dir, "keys"))
	}
	set("network", "listen", []string{"/ip4/127.0.0.1/tcp/0"})
	set("network", "seeds", []string{})
	set("api", "listen", "127.0.0.1:0")
	set("replication", "interval", "50ms")
	if c, ok := graph["consensus"].(map[string]any); ok && c["use"] != "consensus/authority" {
		set("consensus", "interval", "20ms")
	} else {
		set("consensus", "interval", "50ms")
	}
}

func decodeGraph(t *testing.T, path string) map[string]any {
	t.Helper()
	data, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	cfg, e := assembly.Decode(bytes.NewReader(data))
	if e != nil {
		t.Fatal(e)
	}
	return cfg.Plugins
}

// TestPresetsExportCoreMetrics assembles a real node from every shipped preset
// and generated configuration, scrapes /metrics and requires the core series.
// The union of all scrapes must cover every metric the alert rules reference.
func TestPresetsExportCoreMetrics(t *testing.T) {
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "integration-only-password")
	preset := func(name string) func(*testing.T, string) map[string]any {
		return func(t *testing.T, _ string) map[string]any { return presetGraph(t, name) }
	}
	cases := []struct {
		name      string
		graph     func(*testing.T, string) map[string]any
		network   bool
		consensus string // single, pow or poa
		files     []string
		generated bool
	}{
		{"single", preset("single.yaml"), false, "single", []string{"chain.db"}, false},
		// follower: a second, non-mining node also exercises sync gap gauges.
		{"pow", preset("pow.yaml"), true, "pow", []string{"chain.db"}, false},
		{"pow-account", preset("pow-account.yaml"), true, "pow", []string{"chain.db"}, false},
		{"pow-utxo", preset("pow-utxo.yaml"), true, "pow", []string{"chain.db"}, false},
		{"pow-reference", preset("pow-reference.yaml"), true, "pow", []string{"chain.db", "archive.db"}, false},
		{"native-bitcoin", preset("native-bitcoin.yaml"), true, "pow", []string{"chain.db"}, false},
		{"native-evm", preset("native-evm.yaml"), true, "pow", []string{"chain.db"}, false},
		{"devnet-template", func(t *testing.T, dir string) map[string]any {
			m, e := devnet.Initialize(context.Background(), devnet.Config{Profile: utxopow.Name, Directory: filepath.Join(dir, "devnet"), DataRoot: filepath.Join(dir, "devnet-data")})
			if e != nil {
				t.Fatal(e)
			}
			return decodeGraph(t, m.Nodes[0].Config)
		}, true, "pow", []string{"chain.db"}, true},
		{"authority-init", func(t *testing.T, dir string) map[string]any {
			// Genesis two seconds back puts the clock in slot 1, the first
			// producible slot.
			path, e := authority.Initialize(context.Background(), filepath.Join(dir, "authority"), time.Now().Unix()-2)
			if e != nil {
				t.Fatal(e)
			}
			return decodeGraph(t, path)
		}, true, "poa", []string{"chain.db"}, true},
	}
	fsSupported := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	var bodies []string
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			graph := c.graph(t, dir)
			if c.generated {
				graphOverrides(graph, "")
			} else {
				graphOverrides(graph, dir)
			}
			url, metricsURL, result := startObservedGraph(t, graph)
			apiCall(t, url+"/v1/blocks/zz", "GET", nil, 400)
			body := waitMetrics(t, metricsURL, func(b string) bool {
				ok := metricValue(b, "gochainkit_blocks_produced_total") >= 1 && metricValue(b, "gochainkit_chain_head_height") >= 1
				switch c.consensus {
				case "pow":
					ok = ok && metricValue(b, "gochainkit_pow_difficulty") > 0
				case "poa":
					ok = ok && metricValue(b, "gochainkit_poa_slots_signed_total") >= 1
				}
				if c.network {
					ok = ok && metricValue(b, "gochainkit_sync_local_height") >= 0
				}
				return ok
			})
			for series, want := range map[string]float64{
				"gochainkit_up":                                1,
				"gochainkit_ready":                             1,
				"gochainkit_ledger_head_readable":              1,
				`gochainkit_storage_errors_total{op="commit"}`: 0,
				`gochainkit_storage_errors_total{op="read"}`:   0,
				`gochainkit_http_requests_total{route="/v1/blocks/{id}",method="GET",status="400"}`: 1,
			} {
				if got := metricValue(body, series); got != want {
					t.Fatalf("%s = %v, want %v\n%s", series, got, want, body)
				}
			}
			present := []string{"gochainkit_mempool_transactions", "gochainkit_blocks_imported_total", "gochainkit_chain_reorgs_total",
				`gochainkit_mempool_rejected_total{reason="full"}`, `gochainkit_blocks_rejected_total{reason="invalid"}`}
			if c.network {
				present = append(present, "gochainkit_network_peers", "gochainkit_sync_local_height")
			}
			if c.consensus == "poa" {
				present = append(present, "gochainkit_poa_slots_missed_total", "gochainkit_poa_consecutive_missed_slots")
			}
			for _, f := range c.files {
				present = append(present, `gochainkit_storage_file_size_bytes{file="`+f+`"}`)
				if fsSupported {
					present = append(present, `gochainkit_storage_filesystem_avail_bytes{file="`+f+`"}`, `gochainkit_storage_filesystem_size_bytes{file="`+f+`"}`)
				}
			}
			if runtime.GOOS == "linux" {
				present = append(present, "gochainkit_process_open_fds", "gochainkit_process_max_fds")
			}
			for _, series := range present {
				if metricValue(body, series) < 0 {
					t.Fatalf("missing %s\n%s", series, body)
				}
			}
			if metricValue(body, `gochainkit_storage_file_size_bytes{file="chain.db"}`) <= 0 {
				t.Fatalf("empty database size\n%s", body)
			}
			if c.consensus != "pow" && metricValue(body, "gochainkit_pow_difficulty") >= 0 || c.consensus != "poa" && metricValue(body, "gochainkit_poa_slots_signed_total") >= 0 {
				t.Fatalf("foreign consensus metrics\n%s", body)
			}
			bodies = append(bodies, body)
			if c.name == "pow" {
				bodies = append(bodies, powFollower(t, result))
			}
		})
	}
	if len(bodies) == len(cases) {
		checkAlertRules(t, bodies)
	}
}

// powFollower starts a non-mining pow.yaml node seeded with miner and returns
// its scrape once it reports a peer height.
func powFollower(t *testing.T, miner *build.Result) string {
	t.Helper()
	transport, e := build.RequireByID[*network.Transport](miner, "network", "network")
	if e != nil {
		t.Fatal(e)
	}
	graph := presetGraph(t, "pow.yaml")
	graphOverrides(graph, t.TempDir())
	graph["network"].(map[string]any)["config"].(map[string]any)["seeds"] = transport.Addresses()
	graph["consensus"].(map[string]any)["config"].(map[string]any)["mining"] = false
	_, metricsURL, _ := startObservedGraph(t, graph)
	return waitMetrics(t, metricsURL, func(b string) bool {
		return metricValue(b, "gochainkit_sync_best_peer_height") >= 1 && metricValue(b, "gochainkit_sync_gap_blocks") >= 0
	})
}

// checkAlertRules parses the shipped rule examples and requires every
// gochainkit metric they reference to be exported by at least one of the
// scraped nodes, except metrics this platform does not implement.
func checkAlertRules(t *testing.T, bodies []string) {
	t.Helper()
	data, e := os.ReadFile("../../deploy/prometheus/gochainkit-alerts.yaml")
	if e != nil {
		t.Fatal(e)
	}
	var doc struct {
		Groups []struct {
			Name  string
			Rules []struct {
				Alert, Expr string
				Labels      map[string]string
			}
		}
	}
	if e = yaml.Unmarshal(data, &doc); e != nil {
		t.Fatal(e)
	}
	names := regexp.MustCompile(`gochainkit_[a-z_]+`)
	rules := 0
	for _, g := range doc.Groups {
		for _, r := range g.Rules {
			rules++
			if r.Alert == "" || r.Expr == "" || r.Labels["severity"] == "" {
				t.Fatalf("incomplete rule %+v in %s", r, g.Name)
			}
			for _, name := range names.FindAllString(r.Expr, -1) {
				if strings.HasPrefix(name, "gochainkit_process_") && runtime.GOOS != "linux" ||
					strings.HasPrefix(name, "gochainkit_storage_filesystem_") && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
					continue
				}
				if !regexp.MustCompile(`(?m)^` + name + `[{ ]`).MatchString(strings.Join(bodies, "\n")) {
					t.Fatalf("rule %s references %s, which the node does not export", r.Alert, name)
				}
			}
		}
	}
	if rules == 0 {
		t.Fatal("no alert rules")
	}
}
