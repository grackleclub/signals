package signals

import "testing"

// clearOTLPEnv makes a test hermetic against a developer shell that already
// exports OTLP settings. t.Setenv restores on cleanup.
func clearOTLPEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
		"OTEL_TRACE_FILE_PATH",
	} {
		t.Setenv(k, "")
	}
}

// TestConfig_TraceFile pins the trace-file precedence: a Config field wins over
// OTEL_TRACE_FILE_PATH, which wins over off.
func TestConfig_TraceFile(t *testing.T) {
	t.Run("defaults to off", func(t *testing.T) {
		clearOTLPEnv(t)
		if got := (Config{}).resolved().TraceFile; got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})

	t.Run("env enables it", func(t *testing.T) {
		clearOTLPEnv(t)
		t.Setenv("OTEL_TRACE_FILE_PATH", "/tmp/env.jsonl")
		if got := (Config{}).resolved().TraceFile; got != "/tmp/env.jsonl" {
			t.Errorf("got %q, want /tmp/env.jsonl", got)
		}
	})

	t.Run("config wins", func(t *testing.T) {
		clearOTLPEnv(t)
		t.Setenv("OTEL_TRACE_FILE_PATH", "/tmp/env.jsonl")
		if got := (Config{TraceFile: "/tmp/cfg.jsonl"}).resolved().TraceFile; got != "/tmp/cfg.jsonl" {
			t.Errorf("got %q, want /tmp/cfg.jsonl", got)
		}
	})
}

// TestConfig_TracesEnabled covers the gating matrix: traces install when either
// destination is configured, and the file stands alone without OTLP. Serial, not
// parallel — both predicates read the environment, and t.Setenv (needed to keep
// the cases hermetic) is incompatible with t.Parallel.
func TestConfig_TracesEnabled(t *testing.T) {
	tests := []struct {
		name   string
		cfg    Config
		otlp   bool
		traces bool
	}{
		{"nothing configured", Config{}, false, false},
		{"file only", Config{TraceFile: "/tmp/t.jsonl"}, false, true},
		{"otlp only", Config{Endpoint: "http://localhost:4318"}, true, true},
		{
			"both",
			Config{Endpoint: "http://localhost:4318", TraceFile: "/tmp/t.jsonl"},
			true,
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearOTLPEnv(t)
			if got := tt.cfg.otlpEnabled(); got != tt.otlp {
				t.Errorf("otlpEnabled() = %v, want %v", got, tt.otlp)
			}
			if got := tt.cfg.tracesEnabled(); got != tt.traces {
				t.Errorf("tracesEnabled() = %v, want %v", got, tt.traces)
			}
		})
	}
}
