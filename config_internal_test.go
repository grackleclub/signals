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
	} {
		t.Setenv(k, "")
	}
}

// TestConfig_SignalGating covers which providers Setup installs: OTLP turns on
// all three, and each Console toggle keeps its own signal alive on its own.
func TestConfig_SignalGating(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		traces  bool
		metrics bool
	}{
		{"nothing configured", Config{}, false, false},
		{"otlp", Config{Endpoint: "http://localhost:4318"}, true, true},
		{"console spans", Config{Console: Console{Spans: true}}, true, false},
		{"console metrics", Config{Console: Console{Metrics: true}}, false, true},
		{
			"console both",
			Config{Console: Console{Spans: true, Metrics: true}},
			true,
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearOTLPEnv(t)
			if got := tt.cfg.tracesEnabled(); got != tt.traces {
				t.Errorf("tracesEnabled() = %v, want %v", got, tt.traces)
			}
			if got := tt.cfg.metricsEnabled(); got != tt.metrics {
				t.Errorf("metricsEnabled() = %v, want %v", got, tt.metrics)
			}
		})
	}
}

// TestConfig_RuntimeMetricsEnabled: runtime instruments are collected only when
// something consumes them, and DisableRuntimeMetrics still wins outright.
func TestConfig_RuntimeMetricsEnabled(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want bool
	}{
		{"otlp collects", Config{Endpoint: "http://localhost:4318"}, true},
		{"disable wins", Config{
			Endpoint:              "http://localhost:4318",
			DisableRuntimeMetrics: true,
		}, false},
		{
			"console metrics alone do not",
			Config{Console: Console{Metrics: true}},
			false,
		},
		{
			"console runtime opts in",
			Config{Console: Console{Metrics: true, RuntimeMetrics: true}},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearOTLPEnv(t)
			if got := tt.cfg.runtimeMetricsEnabled(); got != tt.want {
				t.Errorf("runtimeMetricsEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}
