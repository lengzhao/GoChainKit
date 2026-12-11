package integration

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/assembly"
	"github.com/lengzhao/GoChainKit/plugins/network"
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
	resp, e := apiClient.Get(url + "/metrics")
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
	url, _, _ := startAPIGraph(t, graph)

	apiCall(t, url+"/v1/blocks/zz", "GET", nil, 400)
	body := waitMetrics(t, url, func(b string) bool {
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
		url, result, _ := startAPIGraph(t, graph)
		return url, result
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
	checkAlertRules(t, body)
	// The miner sees the follower as a peer at a height not above its own.
	body = waitMetrics(t, minerURL, func(b string) bool { return metricValue(b, "gochainkit_sync_best_peer_height") >= 0 })
	if metricValue(body, "gochainkit_blocks_produced_total") < 3 || metricValue(body, `gochainkit_storage_errors_total{op="commit"}`) != 0 {
		t.Fatalf("miner metrics\n%s", body)
	}
}

// checkAlertRules parses the shipped rule examples and requires every
// gochainkit metric they reference to be exported by a fully wired node.
func checkAlertRules(t *testing.T, body string) {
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
				if !regexp.MustCompile(`(?m)^` + name + `[{ ]`).MatchString(body) {
					t.Fatalf("rule %s references %s, which the node does not export", r.Alert, name)
				}
			}
		}
	}
	if rules == 0 {
		t.Fatal("no alert rules")
	}
}
