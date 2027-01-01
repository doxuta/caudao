package caudao

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"testing"
	"time"
)

// deprecationsURL is the model-status page. Its "Model status" table lists
// every model the Claude API serves, one Markdown row each.
const deprecationsURL = "https://platform.claude.com/docs/en/about-claude/model-deprecations.md"

var activeRow = regexp.MustCompile(`(?m)^\|\s*(claude-[a-z0-9-]+)\s*\|\s*Active\s*\|`)

// activeModels returns the IDs the status table marks Active.
func activeModels(page string) []string {
	var out []string
	for _, m := range activeRow.FindAllStringSubmatch(page, -1) {
		out = append(out, m[1])
	}
	return out
}

var dateSuffix = regexp.MustCompile(`-\d{8}$`)

// familyPriced are Active models init prices on purpose by a family entry,
// because their rates equal it (pricing page, 2026-12-31): Sonnet 4.6 is
// "claude-sonnet" $3 / $15, Haiku 4.5 is "claude-haiku" $1 / $5, both with
// 0.1x cache hits. Any other Active model needs an entry of its own.
var familyPriced = map[string]string{
	"claude-sonnet-4-6":         "claude-sonnet",
	"claude-haiku-4-5-20251001": "claude-haiku",
}

// uncoveredModels lists the Active models init does not price by their own
// entry (the ID, or the ID without its -YYYYMMDD suffix) or by the family
// entry familyPriced names. The longest-prefix match prices a new model by
// an older entry without a word: Opus 5.6 by "claude-opus-5" for a week
// (fixed in v0.6.2), and nothing matched Fable or Mythos at all (v0.6.3).
func uncoveredModels(c Config, active []string) []string {
	var out []string
	for _, m := range active {
		if _, own := c.Prices[dateSuffix.ReplaceAllString(m, "")]; own {
			continue
		}
		if _, own := c.Prices[m]; own {
			continue
		}
		if fam, ok := familyPriced[m]; ok {
			if _, has := c.Prices[fam]; has {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

func TestUncoveredModels(t *testing.T) {
	page := "| API model name | Current state | Deprecated | Tentative retirement date |\n" +
		"| :---- | :---- | :---- | :---- |\n" +
		"| claude-opus-9 | Active | N/A | Not sooner than 2099 |\n" +
		"| claude-opus-5-6 | Active | N/A | Not sooner than December 21, 2027 |\n" +
		"| claude-opus-4-8-20270101 | Active | N/A | Not sooner than 2099 |\n" +
		"| claude-haiku-4-5-20251001 | Active | N/A | Not sooner than October 15, 2026 |\n" +
		"| claude-opus-4-5-20251101 | Deprecated | November 23, 2026 | January 22, 2027 |\n" +
		"| claude-sonnet-4-20250514 | Retired | April 14, 2026 | June 15, 2026 |\n"
	active := activeModels(page)
	if len(active) != 4 {
		t.Fatalf("parsed %v, want the 4 Active rows", active)
	}
	var c Config
	if err := json.Unmarshal([]byte(ExampleConfig), &c); err != nil {
		t.Fatal(err)
	}
	got := uncoveredModels(c, active)
	if len(got) != 1 || got[0] != "claude-opus-9" {
		t.Fatalf("uncovered %v, want only claude-opus-9 (priced by claude-opus, an older entry)", got)
	}
}

// TestActiveModelsHaveOwnEntry reads the live status page, so it runs only
// with CAUDAO_LIVE_MODELS=1 (the weekly models workflow sets it). Red means a
// model the API serves is priced by an older entry or refused: add its entry
// to ExampleConfig from the pricing page.
func TestActiveModelsHaveOwnEntry(t *testing.T) {
	if os.Getenv("CAUDAO_LIVE_MODELS") != "1" {
		t.Skip("reads the live model-status page; set CAUDAO_LIVE_MODELS=1")
	}
	active := activeModels(livePage(t, deprecationsURL))
	// 18 Active rows on 2026-12-31. Far fewer means the table changed shape,
	// and a check that parses nothing must not pass.
	if len(active) < 10 {
		t.Fatalf("parsed only %d Active models from %s; has the table changed?", len(active), deprecationsURL)
	}
	var c Config
	if err := json.Unmarshal([]byte(ExampleConfig), &c); err != nil {
		t.Fatal(err)
	}
	for _, m := range uncoveredModels(c, active) {
		t.Errorf("%s is Active but caudao init has no entry of its own for it", m)
	}
	t.Logf("%d Active models checked", len(active))
}

// livePage fetches a docs page for the live checks.
func livePage(t *testing.T, url string) string {
	t.Helper()
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
