package caudao

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Config names that match nothing (2026-12-25). json.Unmarshal drops a key it
// does not know and ModelScope never consults a pool no priced model can
// reach, so a typo used to load without a word and switch a limit off.

func loadString(t *testing.T, body string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "caudao.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestConfigNamesThatMatchNothingAreRefused(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{
			// "long_promt": Haiku 5.5 prompts over 100k tokens billed at
			// $0.10 instead of $0.50 per MTok, 5x under.
			name: "misspelled price field",
			body: `{"daily_total_usd": 5, "prices": {"claude-haiku-5-5": {
				"input_per_mtok": 0.10, "output_per_mtok": 0.50,
				"long_prompt_over_tokens": 100000,
				"long_promt": {"input_per_mtok": 0.50, "output_per_mtok": 2.50}}}}`,
			want: `"long_promt"`,
		},
		{
			// "daily_per_model": every per-model ceiling gone, only the
			// total left.
			name: "misspelled top-level field",
			body: `{"daily_total_usd": 25, "daily_per_model": {"claude-opus": 15},
				"prices": {"claude-opus": {"input_per_mtok": 5, "output_per_mtok": 25}}}`,
			want: `"daily_per_model"`,
		},
		{
			// json.Unmarshal refused this before the switch to a Decoder.
			name: "data after the object",
			body: `{"daily_total_usd": 5, "prices": {"m": {"input_per_mtok": 1, "output_per_mtok": 1}}} {}`,
			want: "data after the config object",
		},
		{
			// "claude-opsu": no priced model can fall in this pool, so Opus
			// spends from the $25 total, not the $5 the user wrote.
			name: "pool no priced model can reach",
			body: `{"daily_total_usd": 25, "daily_per_model_usd": {"claude-opsu": 5},
				"prices": {"claude-opus": {"input_per_mtok": 5, "output_per_mtok": 25}}}`,
			want: `"claude-opsu"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadString(t, tc.body)
			if err == nil {
				t.Fatalf("config loaded; want an error naming %s", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %s", err, tc.want)
			}
		})
	}
}

func TestConfigNamesThatMatchSomethingStillLoad(t *testing.T) {
	for name, body := range map[string]string{
		"example config": ExampleConfig,
		// A pool narrower than its price prefix governs claude-opus-5-5 only.
		"pool narrower than price": `{"daily_total_usd": 25, "daily_per_model_usd": {"claude-opus-5-5": 5},
			"prices": {"claude-opus": {"input_per_mtok": 5, "output_per_mtok": 25}}}`,
		// A pool wider than its price prefixes groups them.
		"pool wider than price": `{"daily_total_usd": 25, "daily_per_model_usd": {"claude-": 5},
			"prices": {"claude-opus": {"input_per_mtok": 5, "output_per_mtok": 25}}}`,
	} {
		if _, err := loadString(t, body); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
