package caudao

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
)

// Config is caudao's whole configuration. Budgets are hard daily ceilings in
// USD; a zero or missing budget means "no requests allowed" for that scope —
// caudao is fail-closed by design, you opt models IN.
type Config struct {
	// Upstream is the real API origin, default https://api.anthropic.com.
	Upstream string `json:"upstream,omitempty"`
	// DailyTotalUSD is the hard ceiling across all models per local day.
	DailyTotalUSD float64 `json:"daily_total_usd"`
	// DailyPerModelUSD are per-model-prefix ceilings (longest prefix wins).
	// Each prefix is one pool: every model it governs spends from one ceiling.
	DailyPerModelUSD map[string]float64 `json:"daily_per_model_usd,omitempty"`
	// Prices per model prefix. A request whose model matches no prefix is
	// refused. Prices change — keep this table yours, not ours.
	Prices PriceTable `json:"prices"`
	// LedgerPath is where daily spend is persisted. LoadConfig resolves a
	// relative path against the config file's directory and defaults an empty
	// one to caudao-ledger.json there; an empty path on a Config built in code
	// means an in-memory ledger.
	LedgerPath string `json:"ledger_path,omitempty"`
}

// LoadConfig reads a JSON config file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// A field caudao does not know is a typo, not a comment: dropped in
	// silence, "long_promt" billed Haiku 5.5's long prompts 5x under and
	// "daily_per_model" removed every per-model ceiling.
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("caudao: parse %s: %w", path, err)
	}
	// Unmarshal refused trailing data; Decode stops after the first value.
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("caudao: parse %s: data after the config object", path)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	// The ledger belongs to the config, not to wherever serve was started:
	// resolved against the working directory, a restart from another
	// directory opened a fresh ledger and refilled the day's budget.
	if c.LedgerPath == "" {
		c.LedgerPath = "caudao-ledger.json"
	}
	if !filepath.IsAbs(c.LedgerPath) {
		c.LedgerPath = filepath.Join(filepath.Dir(path), c.LedgerPath)
	}
	return &c, nil
}

// Validate enforces the fail-closed invariants.
func (c *Config) Validate() error {
	if c.Upstream == "" {
		c.Upstream = "https://api.anthropic.com"
	}
	if _, err := parseUpstream(c.Upstream); err != nil {
		return err
	}
	if c.DailyTotalUSD <= 0 {
		return fmt.Errorf("caudao: daily_total_usd must be > 0 (fail-closed: no budget, no requests)")
	}
	if len(c.Prices) == 0 {
		return fmt.Errorf("caudao: prices table is empty (fail-closed: unpriced models are refused)")
	}
	// A zero rate is not a price, it is a free pass: Cost() would return $0,
	// the ledger would record $0, and the breaker could never trip. Refuse it
	// as loudly as an empty table.
	for _, prefix := range c.Prices.Prefixes() {
		p := c.Prices[prefix]
		if p.InputPerMTok <= 0 || p.OutputPerMTok <= 0 {
			return fmt.Errorf("caudao: price entry %q has a non-positive rate "+
				"(input %g, output %g) — a $0 price can never trip the breaker (fail-closed)",
				prefix, p.InputPerMTok, p.OutputPerMTok)
		}
		if p.CacheWriteMult < 0 || p.CacheWrite1hMult < 0 || p.CacheReadMult < 0 || p.WebSearchPer1K < 0 {
			return fmt.Errorf("caudao: price entry %q has a negative cache multiplier or web search fee (fail-closed)", prefix)
		}
		if f := p.Fast; f != nil {
			// Fast mode costs more, never less, and a tier has no tiers.
			if f.Fast != nil || f.LongPrompt != nil ||
				f.InputPerMTok < p.InputPerMTok || f.OutputPerMTok < p.OutputPerMTok ||
				f.CacheWriteMult < 0 || f.CacheWrite1hMult < 0 || f.CacheReadMult < 0 || f.WebSearchPer1K < 0 {
				return fmt.Errorf("caudao: price entry %q has a bad fast price: it needs rates no lower than "+
					"the base price and no tier of its own (fail-closed)", prefix)
			}
		}
		if l := p.LongPrompt; l != nil {
			// A long-prompt price below the base rate would charge less for
			// the bigger request: a cheaper tier is a typo, not a price.
			if p.LongPromptOverTokens <= 0 || l.LongPrompt != nil || l.Fast != nil ||
				l.InputPerMTok < p.InputPerMTok || l.OutputPerMTok < p.OutputPerMTok ||
				l.CacheWriteMult < 0 || l.CacheWrite1hMult < 0 || l.CacheReadMult < 0 || l.WebSearchPer1K < 0 {
				return fmt.Errorf("caudao: price entry %q has a bad long_prompt: it needs long_prompt_over_tokens > 0 "+
					"and rates no lower than the base price (fail-closed)", prefix)
			}
		}
	}
	// A priced model's own name starts with a price prefix, so a pool can
	// govern it only when the pool and some price prefix are one a prefix of
	// the other. Any other pool is a typo that leaves those models on the
	// total alone.
	for pool := range c.DailyPerModelUSD {
		reachable := false
		for _, prefix := range c.Prices.Prefixes() {
			if hasPrefix(pool, prefix) || hasPrefix(prefix, pool) {
				reachable = true
				break
			}
		}
		if !reachable {
			return fmt.Errorf("caudao: daily_per_model_usd pool %q matches no price prefix, "+
				"so no request can spend from it (fail-closed)", pool)
		}
	}
	return nil
}

// parseUpstream parses the upstream origin and rejects the spellings url.Parse
// accepts but no client can dial: "api.anthropic.com" (no scheme, no host),
// "localhost:8484" (scheme "localhost"). caudao fails at startup, not at the
// first request.
func parseUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("caudao: bad upstream %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("caudao: upstream %q needs an http:// or https:// scheme (fail-closed)", raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("caudao: upstream %q has no host (fail-closed)", raw)
	}
	return u, nil
}

// ModelScope resolves which per-model ceiling governs a model: the longest
// matching daily_per_model_usd prefix, and that ceiling. A model with no
// matching prefix returns ("", DailyTotalUSD). The prefix names a POOL: every
// model whose own longest match is the same prefix spends from one ceiling.
func (c *Config) ModelScope(model string) (prefix string, budget float64) {
	for p := range c.DailyPerModelUSD {
		if len(p) > len(prefix) && hasPrefix(model, p) {
			prefix = p
		}
	}
	if prefix != "" {
		return prefix, c.DailyPerModelUSD[prefix]
	}
	return "", c.DailyTotalUSD
}

func hasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}

// ExampleConfig is written by `caudao init` as a starting point.
const ExampleConfig = `{
  "upstream": "https://api.anthropic.com",
  "daily_total_usd": 25.0,
  "daily_per_model_usd": {
    "claude-opus": 15.0,
    "claude-sonnet": 10.0,
    "claude-haiku": 2.0
  },
  "prices": {
    "claude-opus": {
      "input_per_mtok": 15.0, "output_per_mtok": 75.0,
      "fast": { "input_per_mtok": 15.0, "output_per_mtok": 75.0 }
    },
    "claude-opus-4-5": { "input_per_mtok": 5.0, "output_per_mtok": 25.0 },
    "claude-opus-4-6": {
      "input_per_mtok": 5.0, "output_per_mtok": 25.0,
      "fast": { "input_per_mtok": 5.0, "output_per_mtok": 25.0 }
    },
    "claude-opus-4-7": { "input_per_mtok": 5.0, "output_per_mtok": 25.0 },
    "claude-opus-4-8": { "input_per_mtok": 5.0, "output_per_mtok": 25.0 },
    "claude-opus-5": {
      "input_per_mtok": 5.0, "output_per_mtok": 25.0,
      "fast": { "input_per_mtok": 10.0, "output_per_mtok": 50.0 }
    },
    "claude-opus-5-5": {
      "input_per_mtok": 4.0, "output_per_mtok": 20.0, "cache_read_mult": 0.05,
      "fast": { "input_per_mtok": 8.0, "output_per_mtok": 40.0 }
    },
    "claude-opus-5-6": { "input_per_mtok": 4.0, "output_per_mtok": 20.0, "cache_read_mult": 0.05 },
    "claude-fable-5": { "input_per_mtok": 10.0, "output_per_mtok": 50.0 },
    "claude-fable-5-1": { "input_per_mtok": 10.0, "output_per_mtok": 50.0, "cache_read_mult": 0.025 },
    "claude-fable-5-2": {
      "input_per_mtok": 8.0, "output_per_mtok": 40.0, "cache_read_mult": 0.025,
      "fast": { "input_per_mtok": 16.0, "output_per_mtok": 80.0 }
    },
    "claude-mythos-5": { "input_per_mtok": 10.0, "output_per_mtok": 50.0 },
    "claude-mythos-5-1": { "input_per_mtok": 10.0, "output_per_mtok": 50.0, "cache_read_mult": 0.025 },
    "claude-mythos-5-2": {
      "input_per_mtok": 8.0, "output_per_mtok": 40.0, "cache_read_mult": 0.025,
      "fast": { "input_per_mtok": 16.0, "output_per_mtok": 80.0 }
    },
    "claude-sonnet": { "input_per_mtok": 3.0, "output_per_mtok": 15.0 },
    "claude-sonnet-5": { "input_per_mtok": 2.0, "output_per_mtok": 10.0 },
    "claude-sonnet-5-5": { "input_per_mtok": 2.0, "output_per_mtok": 10.0, "cache_read_mult": 0.05 },
    "claude-sonnet-5-6": { "input_per_mtok": 2.0, "output_per_mtok": 10.0, "cache_read_mult": 0.05 },
    "claude-haiku": { "input_per_mtok": 1.0, "output_per_mtok": 5.0 },
    "claude-haiku-5-5": {
      "input_per_mtok": 0.10, "output_per_mtok": 0.50,
      "long_prompt_over_tokens": 100000,
      "long_prompt": { "input_per_mtok": 0.50, "output_per_mtok": 2.50 }
    }
  },
  "ledger_path": "caudao-ledger.json"
}
`
