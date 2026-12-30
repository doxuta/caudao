package caudao

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---- FINDING 2: zero/missing price rates make Cost() return $0 -------------

func TestValidateRejectsBadLongPrompt(t *testing.T) {
	long := &Price{InputPerMTok: 0.5, OutputPerMTok: 2.5}
	cases := map[string]Price{
		"no threshold":   {InputPerMTok: 0.1, OutputPerMTok: 0.5, LongPrompt: long},
		"cheaper input":  {InputPerMTok: 1, OutputPerMTok: 0.5, LongPromptOverTokens: 100000, LongPrompt: long},
		"zero output":    {InputPerMTok: 0.1, OutputPerMTok: 0.5, LongPromptOverTokens: 100000, LongPrompt: &Price{InputPerMTok: 0.5}},
		"nested tier":    {InputPerMTok: 0.1, OutputPerMTok: 0.5, LongPromptOverTokens: 100000, LongPrompt: &Price{InputPerMTok: 0.5, OutputPerMTok: 2.5, LongPrompt: long}},
		"negative cache": {InputPerMTok: 0.1, OutputPerMTok: 0.5, LongPromptOverTokens: 100000, LongPrompt: &Price{InputPerMTok: 0.5, OutputPerMTok: 2.5, CacheReadMult: -1}},
	}
	for name, p := range cases {
		c := &Config{DailyTotalUSD: 25, Prices: PriceTable{"claude-haiku-5-5": p}}
		if err := c.Validate(); err == nil {
			t.Errorf("%s: Validate accepted a long_prompt price that can under-charge", name)
		}
	}
	ok := &Config{DailyTotalUSD: 25, Prices: PriceTable{"claude-haiku-5-5": {InputPerMTok: 0.1, OutputPerMTok: 0.5, LongPromptOverTokens: 100000, LongPrompt: long}}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("Validate refused a good long_prompt price: %v", err)
	}
}

func TestValidateRejectsNonPositivePrice(t *testing.T) {
	cases := map[string]PriceTable{
		"output omitted":  {"claude-": {InputPerMTok: 15}},
		"input omitted":   {"claude-": {OutputPerMTok: 75}},
		"both zero":       {"claude-": {}},
		"negative output": {"claude-": {InputPerMTok: 15, OutputPerMTok: -1}},
	}
	for name, prices := range cases {
		c := &Config{DailyTotalUSD: 25, Prices: prices}
		if err := c.Validate(); err == nil {
			t.Fatalf("%s: Validate accepted a price that can never trip the breaker", name)
		}
	}
	c := &Config{DailyTotalUSD: 25, Prices: PriceTable{"claude-": {InputPerMTok: 15, OutputPerMTok: 75, CacheReadMult: -1}}}
	if err := c.Validate(); err == nil {
		t.Fatal("Validate accepted a negative cache multiplier")
	}
	c = &Config{DailyTotalUSD: 25, Prices: PriceTable{"claude-": {InputPerMTok: 15, OutputPerMTok: 75, WebSearchPer1K: -10}}}
	if err := c.Validate(); err == nil {
		t.Fatal("Validate accepted a negative web search fee")
	}
}

// ---- FINDING 10: upstream URL validation and path prefix ------------------

func TestValidateRejectsUnusableUpstream(t *testing.T) {
	for _, raw := range []string{"api.anthropic.com", "localhost:8484", "https://", "ftp://api.anthropic.com"} {
		c := &Config{
			Upstream:      raw,
			DailyTotalUSD: 25,
			Prices:        PriceTable{"claude-": {InputPerMTok: 15, OutputPerMTok: 75}},
		}
		if err := c.Validate(); err == nil {
			t.Fatalf("Validate accepted unusable upstream %q", raw)
		}
		c.Upstream = raw
		if _, err := NewProxy(c, memLedger()); err == nil {
			t.Fatalf("NewProxy accepted unusable upstream %q", raw)
		}
	}
}

func TestUpstreamPathPrefixIsPreserved(t *testing.T) {
	var gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"usage":{"input_tokens":10,"output_tokens":10}}`))
	}))
	defer up.Close()

	cfg := testConfig(up.URL+"/anthropic-gateway", 5)
	p, err := NewProxy(cfg, memLedger())
	if err != nil {
		t.Fatal(err)
	}
	px := httptest.NewServer(p)
	defer px.Close()

	resp, err := http.Post(px.URL+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"claude-opus-5","max_tokens":16,"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotPath != "/anthropic-gateway/v1/messages" {
		t.Fatalf("upstream path prefix dropped: got %q", gotPath)
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	var c Config
	if err := json.Unmarshal([]byte(ExampleConfig), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.Prices.Lookup("claude-haiku-5-5"); p.LongPrompt == nil {
		t.Fatal("the example has no long-prompt tier for claude-haiku-5-5")
	}
	// Published rates (pricing page, 2026-11-18, re-read 2026-12-06): a broad prefix must not
	// under-price an older, dearer model it still matches.
	for model, want := range map[string][2]float64{
		"claude-opus-4-20250514": {15, 75}, "claude-opus-4-1-20250805": {15, 75}, "claude-opus-5-5": {4, 20},
		"claude-sonnet-4-6": {3, 15}, "claude-sonnet-5": {2, 10}, "claude-sonnet-5-5": {2, 10},
		"claude-haiku-4-5": {1, 5}, "claude-haiku-5-5": {0.1, 0.5},
	} {
		p, _ := c.Prices.Lookup(model)
		if p.InputPerMTok < want[0] || p.OutputPerMTok < want[1] {
			t.Errorf("%s priced %g / %g, below the published %g / %g", model, p.InputPerMTok, p.OutputPerMTok, want[0], want[1])
		}
	}
	if p, _ := c.Prices.Lookup("claude-haiku-5-5"); math.Abs(p.Cost(Usage{CacheReadTokens: 1_000_000})-0.05) > 1e-9 {
		t.Error("claude-haiku-5-5 long-prompt cache reads are not the published $0.05 / MTok")
	}
	// Exact rates for every model init gives its own entry (pricing page,
	// re-read 2026-12-28): standard, cache hits (0.05x on Opus 5.5 / 5.6 and
	// Sonnet 5.5 / 5.6, 0.1x otherwise), and fast mode where offered. A broad prefix
	// standing in for one of these over-charges it, and the breaker then stops
	// the agent early. Opus 4.6 has no fast mode: a fast-flagged request runs
	// and bills at standard speed (fast-mode page), so its fast tier is 5 / 25.
	// Opus 4.5 is deprecated, retiring 2027-01-22; the dated ID resolves
	// through the prefix.
	for model, want := range map[string]struct{ in, out, cache, fastIn, fastOut float64 }{
		"claude-opus-4-5-20251101": {5, 25, 0.50, 0, 0},
		"claude-opus-4-6":          {5, 25, 0.50, 5, 25},
		"claude-opus-4-7":          {5, 25, 0.50, 0, 0},
		"claude-opus-4-8":          {5, 25, 0.50, 0, 0},
		"claude-opus-5":            {5, 25, 0.50, 10, 50},
		"claude-opus-5-5":          {4, 20, 0.20, 8, 40},
		"claude-opus-5-6":          {4, 20, 0.20, 0, 0},
		"claude-sonnet-5":          {2, 10, 0.20, 0, 0},
		"claude-sonnet-5-5":        {2, 10, 0.10, 0, 0},
		"claude-sonnet-5-6":        {2, 10, 0.10, 0, 0},
		"claude-haiku-5-5":         {0.1, 0.5, 0.01, 0, 0},
		// Fable and Mythos 5.x (pricing page, 2026-12-30): cache hits 0.025x on
		// 5.1 and 5.2, 0.1x on 5; fast mode only on 5.2. Until v0.6.3 init
		// priced none of them, so every request to them was refused.
		"claude-fable-5":    {10, 50, 1, 0, 0},
		"claude-fable-5-1":  {10, 50, 0.25, 0, 0},
		"claude-fable-5-2":  {8, 40, 0.20, 16, 80},
		"claude-mythos-5":   {10, 50, 1, 0, 0},
		"claude-mythos-5-1": {10, 50, 0.25, 0, 0},
		"claude-mythos-5-2": {8, 40, 0.20, 16, 80},
	} {
		p, _ := c.Prices.Lookup(model)
		if p.InputPerMTok != want.in || p.OutputPerMTok != want.out {
			t.Errorf("%s priced %g / %g, published %g / %g", model, p.InputPerMTok, p.OutputPerMTok, want.in, want.out)
		}
		if got := p.InputPerMTok * p.cacheRead(); math.Abs(got-want.cache) > 1e-9 {
			t.Errorf("%s cache reads priced %g / MTok, published %g", model, got, want.cache)
		}
		if want.fastIn == 0 {
			continue
		}
		if p.Fast == nil || p.Fast.InputPerMTok != want.fastIn || p.Fast.OutputPerMTok != want.fastOut {
			t.Errorf("%s fast mode not priced at the published %g / %g", model, want.fastIn, want.fastOut)
		}
	}
	// No fast mode on these on the Claude API, so caudao refuses a fast request
	// rather than guess its price. Opus 5.6 has fast mode only on Google Cloud
	// (fast-mode page, 2026-12-28); without its own entry it fell through to
	// "claude-opus-5" and its $10 / $50 fast tier.
	for _, model := range []string{"claude-opus-4-5", "claude-opus-4-7", "claude-opus-4-8", "claude-opus-5-6",
		"claude-fable-5", "claude-fable-5-1", "claude-mythos-5", "claude-mythos-5-1"} {
		if p, _ := c.Prices.Lookup(model); p.Fast != nil {
			t.Errorf("%s has a fast tier; the model has no fast mode", model)
		}
	}
}
