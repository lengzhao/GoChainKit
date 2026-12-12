package metrics

import (
	"bytes"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/observe"
)

func scrape(t *testing.T, r *Registry) string {
	t.Helper()
	var b bytes.Buffer
	if e := r.WriteMetrics(&b); e != nil {
		t.Fatal(e)
	}
	return b.String()
}

func requireLines(t *testing.T, body string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(body, l+"\n") {
			t.Fatalf("missing %q in\n%s", l, body)
		}
	}
}

// Every sample line belongs to a declared family and parses as name{labels} value.
var sampleLine = regexp.MustCompile(`^([a-z_]+)(\{[a-z_]+="[^"]*"(,[a-z_]+="[^"]*")*\})? -?[0-9.e+Inf-]+$`)

func checkFormat(t *testing.T, body string) {
	t.Helper()
	declared := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		if strings.HasPrefix(line, "# TYPE ") {
			f := strings.Fields(line)
			declared[f[2]] = f[3]
			continue
		}
		if strings.HasPrefix(line, "# HELP ") {
			continue
		}
		m := sampleLine.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("malformed line %q", line)
		}
		name := m[1]
		base := name
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			if trimmed, ok := strings.CutSuffix(name, suffix); ok && declared[trimmed] == "histogram" {
				base = trimmed
			}
		}
		if declared[base] == "" {
			t.Fatalf("sample %q without TYPE", line)
		}
	}
}

func TestRegistryCountersAndFormat(t *testing.T) {
	r := New()
	body := scrape(t, r)
	checkFormat(t, body)
	requireLines(t, body,
		"gochainkit_blocks_produced_total 0",
		`gochainkit_blocks_rejected_total{reason="invalid"} 0`,
		`gochainkit_storage_errors_total{op="commit"} 0`,
		`gochainkit_mempool_rejected_total{reason="full"} 0`,
		`gochainkit_chain_reorg_depth_bucket{le="+Inf"} 0`)
	if strings.Contains(body, "gochainkit_sync_") || strings.Contains(body, "gochainkit_http_") {
		t.Fatalf("unreported families emitted:\n%s", body)
	}

	r.BlockCommitted(observe.SourceProduced)
	r.BlockCommitted(observe.SourceImported)
	r.BlockCommitted(observe.SourceImported)
	r.BlockCommitted("bogus")
	r.Reorg(0)
	r.Reorg(1)
	r.Reorg(4)
	r.BlockRejected(observe.RejectUnknownParent)
	r.BlockRejected("bogus")
	r.StorageError(observe.StorageRead)
	r.MempoolRejected(observe.MempoolInvalid)
	r.SyncStatus(5, 3, true)
	r.HTTPRequest("/v1/chain/head", "GET", 200, 20*time.Millisecond)
	r.HTTPRequest("/v1/chain/head", "GET", 200, 2*time.Second)
	r.HTTPRequest("unmatched", "BREW", 404, time.Millisecond)
	body = scrape(t, r)
	checkFormat(t, body)
	requireLines(t, body,
		"gochainkit_blocks_produced_total 1",
		"gochainkit_blocks_imported_total 2",
		"gochainkit_chain_reorgs_total 2",
		`gochainkit_chain_reorg_depth_bucket{le="1"} 1`,
		`gochainkit_chain_reorg_depth_bucket{le="3"} 1`,
		`gochainkit_chain_reorg_depth_bucket{le="5"} 2`,
		"gochainkit_chain_reorg_depth_sum 5",
		"gochainkit_chain_reorg_depth_count 2",
		`gochainkit_blocks_rejected_total{reason="unknown_parent"} 1`,
		`gochainkit_storage_errors_total{op="read"} 1`,
		`gochainkit_mempool_rejected_total{reason="invalid"} 1`,
		"gochainkit_sync_local_height 5",
		"gochainkit_sync_best_peer_height 3",
		"gochainkit_sync_gap_blocks 0",
		`gochainkit_http_requests_total{route="/v1/chain/head",method="GET",status="200"} 2`,
		`gochainkit_http_requests_total{route="unmatched",method="other",status="404"} 1`,
		`gochainkit_http_request_duration_seconds_bucket{route="/v1/chain/head",method="GET",le="0.025"} 1`,
		`gochainkit_http_request_duration_seconds_bucket{route="/v1/chain/head",method="GET",le="+Inf"} 2`,
		`gochainkit_http_request_duration_seconds_count{route="/v1/chain/head",method="GET"} 2`)

	r.SyncStatus(5, 9, true)
	requireLines(t, scrape(t, r), "gochainkit_sync_gap_blocks 4")
	r.SyncStatus(5, 0, false)
	body = scrape(t, r)
	requireLines(t, body, "gochainkit_sync_local_height 5")
	if strings.Contains(body, "gochainkit_sync_gap_blocks") {
		t.Fatal("gap reported without a known peer height")
	}
}

func TestRegistryHTTPSeriesBounded(t *testing.T) {
	r := New()
	for i := range MaxHTTPSeries + 50 {
		r.HTTPRequest(fmt.Sprintf("/r%d", i), "GET", 200, time.Millisecond)
	}
	if n := len(r.httpRequests); n > MaxHTTPSeries+1 {
		t.Fatalf("%d series exceed bound", n)
	}
	requireLines(t, scrape(t, r), `gochainkit_http_requests_total{route="other",method="GET",status="200"} 50`)
}

func TestRegistryConcurrent(t *testing.T) {
	r := New()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 200 {
				r.BlockCommitted(observe.SourceImported)
				r.Reorg(j%5 + 1)
				r.StorageError(observe.StorageCommit)
				r.HTTPRequest(fmt.Sprintf("/r%d", j%3), "POST", 200+i%2, time.Microsecond)
				r.SyncStatus(uint64(j), uint64(j+i), true)
				if j%50 == 0 {
					var b bytes.Buffer
					_ = r.WriteMetrics(&b)
				}
			}
		}()
	}
	wg.Wait()
	body := scrape(t, r)
	checkFormat(t, body)
	requireLines(t, body, "gochainkit_blocks_imported_total 1600", "gochainkit_chain_reorg_depth_count 1600", `gochainkit_storage_errors_total{op="commit"} 1600`)
}

func TestRegistryConsensusExtensions(t *testing.T) {
	r := New()
	if body := scrape(t, r); strings.Contains(body, "gochainkit_poa_") || strings.Contains(body, "gochainkit_pow_") {
		t.Fatalf("consensus metrics before any report\n%s", body)
	}
	r.AuthoritySlot(true)
	r.AuthoritySlot(false)
	r.AuthoritySlot(false)
	r.WorkDifficulty(math.NaN())
	body := scrape(t, r)
	checkFormat(t, body)
	requireLines(t, body, "gochainkit_poa_slots_signed_total 1", "gochainkit_poa_slots_missed_total 2", "gochainkit_poa_consecutive_missed_slots 2")
	if strings.Contains(body, "gochainkit_pow_difficulty") {
		t.Fatal("invalid difficulty exported")
	}
	r.AuthoritySlot(true)
	r.WorkDifficulty(256)
	requireLines(t, scrape(t, r), "gochainkit_poa_consecutive_missed_slots 0", "gochainkit_poa_slots_signed_total 2", "gochainkit_pow_difficulty 256")
}

func TestRegistryAdminRequests(t *testing.T) {
	r := New()
	if body := scrape(t, r); strings.Contains(body, "gochainkit_admin_") {
		t.Fatalf("admin metrics before any report\n%s", body)
	}
	r.AdminRequest(observe.AdminRead, observe.AdminOK)
	r.AdminRequest(observe.AdminRead, observe.AdminOK)
	r.AdminRequest(observe.AdminMutation, observe.AdminAuditUnavailable)
	r.AdminRequest("attacker", observe.AdminOK) // unknown labels are dropped
	r.AdminAuditBytes(1234)
	body := scrape(t, r)
	checkFormat(t, body)
	requireLines(t, body,
		`gochainkit_admin_requests_total{class="read",status="ok"} 2`,
		`gochainkit_admin_requests_total{class="mutation",status="audit_unavailable"} 1`,
		`gochainkit_admin_requests_total{class="unauthenticated",status="denied"} 0`,
		"gochainkit_admin_audit_file_bytes 1234")
	if n := strings.Count(body, "gochainkit_admin_requests_total{"); n != 15 {
		t.Fatalf("admin series = %d, want 3 classes x 5 outcomes", n)
	}
}
