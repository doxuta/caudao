package caudao

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// pricingURL is the pricing page. Its "Model pricing" table gives five rates
// per model and its "Fast mode pricing" table two more.
const pricingURL = "https://platform.claude.com/docs/en/about-claude/pricing.md"

// pageRate is one priced row of the pricing page, in USD per million tokens.
type pageRate struct {
	model string // API ID without date, from the row name: "Claude Opus 5.6" is claude-opus-5-6
	long  bool   // the row prices prompts over the model's long-prompt threshold
	fast  bool   // the row is from the fast mode table
	// input, 5m cache write, 1h cache write, cache hit, output; fast rows
	// carry only input and output.
	rates []float64
}

var dollars = regexp.MustCompile(`\$([0-9]+(?:\.[0-9]+)?)`)

// modelID turns a row name into the API ID it prices. What follows the name,
// "(for prompts over 100,000 tokens)" or a link with parentheses inside, goes.
func modelID(name string) string {
	name, _, _ = strings.Cut(strings.TrimSpace(name), " (")
	name, _, _ = strings.Cut(name, "<sup>")
	return strings.NewReplacer(" ", "-", ".", "-").Replace(strings.ToLower(name))
}

// pageRates parses the two tables. A table is found by its header row and
// read until the first line that is not a table row.
func pageRates(page string) []pageRate {
	var out []pageRate
	read := func(header string, cells int, fast bool) {
		lines := strings.Split(page, "\n")
		for i, l := range lines {
			if !strings.HasPrefix(l, header) {
				continue
			}
			for _, row := range lines[i+2:] {
				if !strings.HasPrefix(row, "|") {
					break
				}
				c := strings.Split(strings.Trim(row, "| "), "|")
				if len(c) != cells || !strings.HasPrefix(strings.TrimSpace(c[0]), "Claude ") {
					continue
				}
				r := pageRate{model: modelID(c[0]), long: strings.Contains(c[0], "prompts over"), fast: fast}
				for _, cell := range c[1:] {
					m := dollars.FindStringSubmatch(cell)
					if m == nil {
						break
					}
					v, _ := strconv.ParseFloat(m[1], 64)
					r.rates = append(r.rates, v)
				}
				if len(r.rates) == cells-1 {
					out = append(out, r)
				}
			}
			return
		}
	}
	read("| Model | Base input tokens |", 6, false)
	read("| Model | Input | Output |", 3, true)
	return out
}

// fastElsewhere are fast mode rows init leaves out on purpose: the page says
// Opus 5.6's fast price applies on Google Cloud, not on the Claude API that
// caudao proxies (pricing and fast-mode pages, 2026-12-31).
var fastElsewhere = map[string]bool{"claude-opus-5-6": true}

// rateMismatches prices a million tokens of each kind through the price init
// resolves for the row's model, the way a request is billed, and reports
// every rate that differs from the page.
func rateMismatches(c Config, rows []pageRate) []string {
	var out []string
	for _, r := range rows {
		p, ok := c.Prices.Lookup(r.model)
		if !ok {
			out = append(out, r.model+": no price in init")
			continue
		}
		kind := "rate"
		var got []float64
		switch {
		case r.fast:
			kind = "fast rate"
			f, ok := p.ForSpeed("fast")
			if !ok {
				if !fastElsewhere[r.model] {
					out = append(out, r.model+": the page has a fast price, init has none")
				}
				continue
			}
			got = []float64{f.Cost(Usage{InputTokens: 1e6}), f.Cost(Usage{OutputTokens: 1e6})}
		default:
			if r.long {
				kind = "long-prompt rate"
				if p.LongPrompt == nil {
					out = append(out, r.model+": the page has a long-prompt price, init has none")
					continue
				}
				p = p.at(Usage{InputTokens: p.LongPromptOverTokens + 1})
			}
			got = []float64{
				p.rate(Usage{InputTokens: 1e6}),
				p.rate(Usage{CacheCreationTokens: 1e6}),
				p.rate(Usage{CacheCreationTokens: 1e6, CacheCreation: CacheCreation{OneHourTokens: 1e6}}),
				p.rate(Usage{CacheReadTokens: 1e6}),
				p.rate(Usage{OutputTokens: 1e6}),
			}
		}
		names := []string{"input", "5m cache write", "1h cache write", "cache hit", "output"}
		if r.fast {
			names = []string{"input", "output"}
		}
		for i, want := range r.rates {
			if math.Abs(got[i]-want) > 1e-9*math.Max(1, want) {
				out = append(out, fmt.Sprintf("%s: %s %s $%g, page $%g", r.model, kind, names[i], got[i], want))
			}
		}
	}
	return out
}

func TestRateMismatches(t *testing.T) {
	page := "| Model | Base input tokens | 5m cache writes | 1h cache writes | Cache hits and refreshes | Output tokens |\n" +
		"| :---- | :---- | :---- | :---- | :---- | :---- |\n" +
		"| Claude Opus 5.6 | $4 / MTok | $5 / MTok | $8 / MTok | $0.20 / MTok<sup>2</sup> | $20 / MTok |\n" +
		"| Claude Opus 5 | $5 / MTok | $6.25 / MTok | $10 / MTok | $0.50 / MTok | $25 / MTok |\n" +
		"| Claude Opus 4.1 ([retired, except on Cloud (Google managed) and Bedrock](x)) | $15 / MTok | $18.75 / MTok | $30 / MTok | $1.50 / MTok | $75 / MTok |\n" +
		"| Claude Sonnet 5 | $3 / MTok<sup>3</sup> | $3.75 / MTok | $6 / MTok | $0.30 / MTok | $15 / MTok<sup>3</sup> |\n" +
		"| Claude Haiku 5.5 (for prompts over 100,000 tokens) | $0.50 / MTok | $0.625 / MTok | $1 / MTok | $0.05 / MTok | $2.50 / MTok |\n" +
		"| Claude Haiku 4.5 | $1 / MTok | $1.25 / MTok | $2 / MTok | $0.10 / MTok | $5 / MTok |\n" +
		"\ntext\n\n| Model | Input | Output |\n| ----- | ----- | ----- |\n" +
		"| Claude Opus 5.6 | $8 USD / MTok | $40 USD / MTok |\n" +
		"| Claude Opus 5 | $10 USD / MTok | $60 USD / MTok |\n" +
		"| Claude Sonnet 5.6 | $4 USD / MTok | $20 USD / MTok |\n"
	rows := pageRates(page)
	if len(rows) != 9 {
		t.Fatalf("parsed %d rows, want 9: %+v", len(rows), rows)
	}
	if r := rows[4]; r.model != "claude-haiku-5-5" || !r.long {
		t.Fatalf("row 5 = %+v, want claude-haiku-5-5, long", r)
	}
	var c Config
	if err := json.Unmarshal([]byte(ExampleConfig), &c); err != nil {
		t.Fatal(err)
	}
	// The fixture raises Sonnet 5 to $3 / $15, gives Opus 5 a $60 fast
	// output and Sonnet 5.6 a fast tier; Opus 5.6's fast row is exempt.
	want := []string{
		"claude-sonnet-5: rate input $2, page $3",
		"claude-sonnet-5: rate 5m cache write $2.5, page $3.75",
		"claude-sonnet-5: rate 1h cache write $4, page $6",
		"claude-sonnet-5: rate cache hit $0.2, page $0.3",
		"claude-sonnet-5: rate output $10, page $15",
		"claude-opus-5: fast rate output $50, page $60",
		"claude-sonnet-5-6: the page has a fast price, init has none",
	}
	got := rateMismatches(c, rows)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("mismatches:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestPricesMatchPricingPage reads the live pricing page, so it runs only with
// CAUDAO_LIVE_MODELS=1 (the weekly models workflow sets it). Red means a rate
// in caudao init differs from the published one: fix the entry in
// ExampleConfig from the pricing page.
func TestPricesMatchPricingPage(t *testing.T) {
	if os.Getenv("CAUDAO_LIVE_MODELS") != "1" {
		t.Skip("reads the live pricing page; set CAUDAO_LIVE_MODELS=1")
	}
	rows := pageRates(livePage(t, pricingURL))
	// 24 model rows and 5 fast rows on 2027-01-01. Far fewer means a table
	// changed shape, and a check that parses nothing must not pass.
	var fast int
	for _, r := range rows {
		if r.fast {
			fast++
		}
	}
	if len(rows)-fast < 15 || fast < 3 {
		t.Fatalf("parsed %d model and %d fast rows from %s; has a table changed?", len(rows)-fast, fast, pricingURL)
	}
	var c Config
	if err := json.Unmarshal([]byte(ExampleConfig), &c); err != nil {
		t.Fatal(err)
	}
	for _, m := range rateMismatches(c, rows) {
		t.Error(m)
	}
	t.Logf("%d model rows and %d fast rows checked", len(rows)-fast, fast)
}
