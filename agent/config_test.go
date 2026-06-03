package main

import (
	"strings"
	"testing"
	"time"
)

// setRequiredURLs sets the three mandatory URL vars so loadConfig succeeds.
// Callers override or blank individual vars afterwards to drive failure paths.
func setRequiredURLs(t *testing.T) {
	t.Helper()
	t.Setenv("PROMETHEUS_URL", "http://prometheus:9090")
	t.Setenv("LOKI_URL", "http://loki:3100")
	t.Setenv("OLLAMA_URL", "http://ollama:11434")
}

// clearOptionalVars blanks every optional var so loadConfig falls back to its
// built-in defaults regardless of the ambient environment.
func clearOptionalVars(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OLLAMA_MODEL", "BACKEND_ORDER", "ESCALATE_NTFY_URL",
		"INCIDENTS_PATH", "POLL_INTERVAL_SECONDS", "HTTP_TIMEOUT_SECONDS",
	} {
		t.Setenv(k, "")
	}
}

// TestLoadConfigDefaults verifies that with the three required URLs present and
// every optional var blank, loadConfig applies its documented defaults.
func TestLoadConfigDefaults(t *testing.T) {
	setRequiredURLs(t)
	clearOptionalVars(t)

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig() error = %v, want nil", err)
	}
	if cfg.OllamaModel != "gemma2:2b" {
		t.Errorf("OllamaModel = %q, want default gemma2:2b", cfg.OllamaModel)
	}
	if cfg.IncidentsPath != "/data/incidents.json" {
		t.Errorf("IncidentsPath = %q, want default /data/incidents.json", cfg.IncidentsPath)
	}
	if cfg.PollInterval != 30*time.Second {
		t.Errorf("PollInterval = %v, want default 30s", cfg.PollInterval)
	}
	if cfg.HTTPTimeout != 120*time.Second {
		t.Errorf("HTTPTimeout = %v, want default 120s", cfg.HTTPTimeout)
	}
	if len(cfg.BackendOrder) != 1 || cfg.BackendOrder[0] != "ollama" {
		t.Errorf("BackendOrder = %v, want default [ollama]", cfg.BackendOrder)
	}
}

// TestLoadConfigMissingRequired verifies that blanking any one required URL
// fails the load and names the offending variable.
func TestLoadConfigMissingRequired(t *testing.T) {
	tests := []struct {
		name    string
		blank   string
		wantVar string
	}{
		{name: "missing prometheus", blank: "PROMETHEUS_URL", wantVar: "PROMETHEUS_URL"},
		{name: "missing loki", blank: "LOKI_URL", wantVar: "LOKI_URL"},
		{name: "missing ollama", blank: "OLLAMA_URL", wantVar: "OLLAMA_URL"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredURLs(t)
			clearOptionalVars(t)
			t.Setenv(tc.blank, "") // blank exactly one required var

			cfg, err := loadConfig()
			if err == nil {
				t.Fatalf("loadConfig() = %+v, want error for missing %s", cfg, tc.wantVar)
			}
			if !strings.Contains(err.Error(), tc.wantVar) {
				t.Errorf("err = %q, want it to name %q", err.Error(), tc.wantVar)
			}
		})
	}
}

// TestParseSecondsDefault covers the unset / valid / non-numeric / non-positive
// branches of the duration parser.
func TestParseSecondsDefault(t *testing.T) {
	const fallback = 30

	t.Run("unset uses fallback", func(t *testing.T) {
		// A key we never set — exercises the empty-string branch.
		got := parseSecondsDefault("ACESO_TEST_SECONDS_UNSET", fallback)
		if got != time.Duration(fallback)*time.Second {
			t.Errorf("got %v, want fallback %ds", got, fallback)
		}
	})

	cases := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{name: "valid positive int", raw: "45", want: 45 * time.Second},
		{name: "non-numeric falls back", raw: "abc", want: fallback * time.Second},
		{name: "zero falls back", raw: "0", want: fallback * time.Second},
		{name: "negative falls back", raw: "-5", want: fallback * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const key = "ACESO_TEST_SECONDS"
			t.Setenv(key, tc.raw)
			if got := parseSecondsDefault(key, fallback); got != tc.want {
				t.Errorf("parseSecondsDefault(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestGetenvDefault covers the set vs. empty/unset branches of getenvDefault.
func TestGetenvDefault(t *testing.T) {
	const key = "ACESO_TEST_GETENV"

	t.Run("set value wins", func(t *testing.T) {
		t.Setenv(key, "actual")
		if got := getenvDefault(key, "fallback"); got != "actual" {
			t.Errorf("got %q, want %q", got, "actual")
		}
	})
	t.Run("empty value falls back", func(t *testing.T) {
		t.Setenv(key, "")
		if got := getenvDefault(key, "fallback"); got != "fallback" {
			t.Errorf("got %q, want %q", got, "fallback")
		}
	})
}

// TestParseCSVDefault locks the edge cases that BACKEND_ORDER may receive
// from operators. None of these should panic, and none should return zero
// elements when the env var is genuinely set — the caller buildBackendChain
// handles unknown names; the parser just normalises whitespace and case.
func TestParseCSVDefault(t *testing.T) {
	const envKey = "ACESO_TEST_BACKEND_ORDER"
	// fallback mirrors the production default in loadConfig: V0 has only
	// the local Ollama backend. The parser itself is name-agnostic — names
	// like "deepseek" appear in some test cases below to exercise the
	// trim/lowercase logic, but they are NOT valid app-level backends and
	// are rejected at chain-build time (see fallback_test.go's defense-in-
	// depth test).
	fallback := []string{"ollama"}

	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "single entry no trailing comma",
			raw:  "ollama",
			want: []string{"ollama"},
		},
		{
			name: "trailing comma is ignored",
			raw:  "ollama,deepseek,gemini,",
			want: []string{"ollama", "deepseek", "gemini"},
		},
		{
			name: "whitespace and case are normalised",
			raw:  "Ollama,  DeepSeek , GEMINI",
			want: []string{"ollama", "deepseek", "gemini"},
		},
		{
			name: "unknown names are passed through (chain builder skips them)",
			raw:  "ollama,nonexistent",
			want: []string{"ollama", "nonexistent"},
		},
		{
			name: "all-empty after trim falls back to default",
			raw:  ", , ,",
			want: fallback,
		},
		{
			name: "duplicate entries are preserved verbatim",
			raw:  "ollama,ollama,deepseek",
			want: []string{"ollama", "ollama", "deepseek"},
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// Cannot t.Parallel() while mutating env in the same key across cases.
			t.Setenv(envKey, tc.raw)
			got := parseCSVDefault(envKey, fallback)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("parseCSVDefault(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestParseCSVDefaultEmptyEnvUsesFallback covers the unset-env path explicitly,
// since t.Setenv cannot unset — only overwrite.
func TestParseCSVDefaultEmptyEnvUsesFallback(t *testing.T) {
	t.Parallel()

	const envKey = "ACESO_TEST_BACKEND_ORDER_UNSET"
	fallback := []string{"ollama"}

	got := parseCSVDefault(envKey, fallback)
	if strings.Join(got, ",") != strings.Join(fallback, ",") {
		t.Errorf("unset env: got %v, want fallback %v", got, fallback)
	}
}
