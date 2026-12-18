package caudao

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The ledger can stop persisting after caudao has started: the disk fills,
// or the ledger directory loses its write bit. Proxy.account then logs
// "persist failed (still enforcing in memory)". Nothing tested that promise:
// changing that branch to `return false, ""`, which turns the breaker off on
// the first failed write, left the whole suite green.
func TestBreakerStillTripsWhenTheLedgerStopsPersisting(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.json")
	ledger, err := OpenLedger(path) // writable at start, as serve requires
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })

	// message_start alone reports 1000 input tokens = $0.10 at mock-model's
	// $100/MTok, twice the cap: the usage path (Proxy.account) must cut the
	// stream there, before any delta. The running estimate would also cut it,
	// but only later, so counting deltas tells the two apart.
	mock := &MockUpstream{InputTokens: 1000, Deltas: 50, TokensPerDelta: 1000, Delay: time.Millisecond}
	up := httpServer(t, mock)
	p, err := NewProxy(testConfig(up, 0.05), ledger) // $0.05 vs mock-model $500/MTok output
	if err != nil {
		t.Fatal(err)
	}
	px := httpServer(t, p)

	resp, err := http.Post(px+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"mock-model","stream":true,"max_tokens":100000,"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	s := string(body)
	if n := strings.Count(s, "event: content_block_delta"); !strings.Contains(s, "caudao_budget_exhausted") || n != 0 {
		t.Fatalf("ledger write failing: %d deltas forwarded after a message_start over the cap, want 0 and a breaker event", n)
	}

	resp, err = http.Post(px+"/v1/messages", "application/json", strings.NewReader(`{"model":"mock-model","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("follow-up request with a failing ledger write: HTTP %d, want 402", resp.StatusCode)
	}

	// Control: the writes really failed, so the branch under test ran. The
	// file on disk still holds the $0 OpenLedger wrote; memory holds the spend.
	var disk struct {
		Total float64 `json:"total_usd"`
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &disk); err != nil || disk.Total != 0 {
		t.Fatalf("the ledger file was written ($%.4f, %v): the test did not exercise a failed persist", disk.Total, err)
	}
	if _, total := ledger.Committed("mock-model"); total < 0.05 {
		t.Fatalf("in-memory ledger holds $%.4f, want >= $0.05", total)
	}
}

// The routing table is the fail-closed surface: README "What it is not" says
// caudao meters POST /v1/messages, passes GETs and count_tokens through, and
// refuses everything else. Only one refused path was tested, and removing
// either passthrough case left the suite green. The budget is exhausted here
// on purpose: the free endpoints keep working, the paid one does not, and a
// refused request never reaches upstream.
func TestRoutingIsFailClosed(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	})
	px, ledger := startProxy(t, up, 1.0)
	ledger.Add("mock-model", Usage{}, 1.0) // the breaker is open
	_, before := ledger.Spent("mock-model")

	for _, c := range []struct {
		method, path string
		want         int
		upstream     bool
	}{
		{"GET", "/v1/models", 200, true},
		{"GET", "/v1/messages/batches/msgbatch_1", 200, true},
		{"POST", "/v1/messages/count_tokens", 200, true},
		{"POST", "/v1/messages", 402, false},
		{"POST", "/v1/messages/", 403, false},
		{"POST", "/v1/messages/batches", 403, false},
		{"POST", "/v1/complete", 403, false},
		{"PUT", "/v1/messages", 403, false},
		{"DELETE", "/v1/messages/batches/msgbatch_1", 403, false},
	} {
		mu.Lock()
		hits = nil
		mu.Unlock()
		req, _ := http.NewRequest(c.method, px.URL+c.path, strings.NewReader(`{"model":"mock-model","messages":[]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		mu.Lock()
		reached := len(hits) > 0
		mu.Unlock()
		if resp.StatusCode != c.want || reached != c.upstream {
			t.Errorf("%s %s: HTTP %d, upstream reached %v; want %d, %v", c.method, c.path, resp.StatusCode, reached, c.want, c.upstream)
		}
	}
	if _, after := ledger.Spent("mock-model"); after != before {
		t.Fatalf("passthrough and refusals changed the ledger: $%.4f -> $%.4f", before, after)
	}
}

func httpServer(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}
