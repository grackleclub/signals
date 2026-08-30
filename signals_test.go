package signals_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grackleclub/signals"
	"go.opentelemetry.io/otel"
)

// These unit tests need no collector and no network. They pin the console-only
// contract: with no OTLP endpoint resolved, signals degrades to a working
// console logger with no error ("graceful off").

func TestSetup_GracefulOff(t *testing.T) {
	// No endpoint, no OTEL_* env => console-only, no exporters, no error.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	ctx := context.Background()

	shutdown, log, err := signals.Setup(ctx, signals.Config{Env: "test"})
	if err != nil {
		t.Fatalf("Setup graceful-off: unexpected error: %v", err)
	}
	if log == nil {
		t.Fatal("Setup returned nil logger")
	}
	if shutdown == nil {
		t.Fatal("Setup returned nil shutdown")
	}
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestLogger_ConsoleOnly(t *testing.T) {
	// Logger(cfg, nil) wires console-only and must hand back a usable logger.
	log := signals.Logger(signals.Config{Env: "test", StderrLevel: slog.LevelInfo}, nil)
	if log == nil {
		t.Fatal("Logger(cfg, nil) returned nil")
	}
	// Must not panic when used.
	log.Info("console-only logger works")
}

// TestSetup_TraceFile pins the file-tracing contract: a configured trace file
// installs a tracer provider on its own, with no OTLP endpoint in sight, and an
// unopenable path is an error rather than a silent degrade. Subtests are serial
// on purpose — t.Setenv forbids t.Parallel, and Setup installs process-global
// providers that concurrent subtests would race over.
func TestSetup_TraceFile(t *testing.T) {
	ctx := context.Background()

	t.Run("writes one json line per span", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_TRACE_FILE_PATH", "")
		path := filepath.Join(t.TempDir(), "traces.jsonl")

		shutdown, log, err := signals.Setup(ctx, signals.Config{
			Env:       "test",
			TraceFile: path,
		})
		if err != nil {
			t.Fatalf("Setup with trace file: %v", err)
		}
		if log == nil {
			t.Fatal("Setup returned nil logger")
		}

		_, span := otel.Tracer("signals/test").Start(ctx, "unit-span")
		span.End()

		// Shutdown flushes the batcher, then closes the file.
		if err := shutdown(ctx); err != nil {
			t.Fatalf("shutdown: %v", err)
		}

		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading trace file: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) != 1 {
			t.Fatalf("got %d lines, want 1:\n%s", len(lines), b)
		}
		var stub struct {
			Name        string
			SpanContext struct{ TraceID string }
		}
		if err := json.Unmarshal([]byte(lines[0]), &stub); err != nil {
			t.Fatalf("line is not valid JSON: %v\n%s", err, lines[0])
		}
		if stub.Name != "unit-span" {
			t.Errorf("span name = %q, want unit-span", stub.Name)
		}
		if stub.SpanContext.TraceID == "" {
			t.Error("span has no trace id")
		}
	})

	t.Run("unwritable path errors", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_TRACE_FILE_PATH", "")
		path := filepath.Join(t.TempDir(), "no-such-dir", "traces.jsonl")

		shutdown, _, err := signals.Setup(ctx, signals.Config{TraceFile: path})
		if err == nil {
			_ = shutdown(ctx)
			t.Fatal("want error for an unopenable trace file, got nil")
		}
		if !strings.Contains(err.Error(), "trace file") {
			t.Errorf("error %q does not name the trace file", err)
		}
	})
}
