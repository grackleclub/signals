package signals

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// consoleBuf builds a console-only logger over a buffer, the same handler chain
// Logger installs on stderr, so these tests assert what a dev actually sees.
func consoleBuf(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	h := consoleHandler(&buf, slog.LevelInfo, false, Console{Layout: LayoutOneline})
	return slog.New(h), &buf
}

// TestSpanConsole_Export renders a finished span as one console record: the span
// name is the message, with duration and ids alongside it.
func TestSpanConsole_Export(t *testing.T) {
	log, buf := consoleBuf(t)
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(&spanConsole{log: log}))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	_, span := tp.Tracer("signals/test").Start(context.Background(), "GET /widgets")
	span.SetAttributes(attribute.String("http.method", "GET"))
	span.End()

	out := buf.String()
	for _, want := range []string{
		"GET /widgets",  // span name is the message
		"dur: ",         // duration
		"trace_id: ",    // correlation, short form from traceHandler
		"span_id: ",     //
		"http.method: ", // span attributes are carried through
	} {
		if !strings.Contains(out, want) {
			t.Errorf("console output missing %q:\n%s", want, out)
		}
	}
}

// TestMetricConsole_Export covers one record per data point across the three
// metricdata shapes, and the runtime-scope filter.
func TestMetricConsole_Export(t *testing.T) {
	ctx := context.Background()
	attrs := attribute.NewSet(attribute.String("route", "/widgets"))

	app := metricdata.ScopeMetrics{
		Scope: instrumentation.Scope{Name: "app"},
		Metrics: []metricdata.Metrics{
			{
				Name: "requests",
				Unit: "{request}",
				Data: metricdata.Sum[int64]{
					DataPoints: []metricdata.DataPoint[int64]{
						{Attributes: attrs, Value: 3},
					},
				},
			},
			{
				Name: "queue.depth",
				Data: metricdata.Gauge[float64]{
					DataPoints: []metricdata.DataPoint[float64]{{Value: 1.5}},
				},
			},
			{
				Name: "latency",
				Unit: "ms",
				Data: metricdata.Histogram[float64]{
					DataPoints: []metricdata.HistogramDataPoint[float64]{
						{Count: 4, Sum: 20},
					},
				},
			},
		},
	}
	goRuntime := metricdata.ScopeMetrics{
		Scope: instrumentation.Scope{Name: runtime.ScopeName},
		Metrics: []metricdata.Metrics{
			{
				Name: "go.memory.used",
				Data: metricdata.Sum[int64]{
					DataPoints: []metricdata.DataPoint[int64]{{Value: 42}},
				},
			},
		},
	}
	rm := &metricdata.ResourceMetrics{
		ScopeMetrics: []metricdata.ScopeMetrics{app, goRuntime},
	}

	t.Run("one record per data point", func(t *testing.T) {
		log, buf := consoleBuf(t)
		exp := &metricConsole{log: log}
		if err := exp.Export(ctx, rm); err != nil {
			t.Fatalf("Export: %v", err)
		}
		out := buf.String()
		for _, want := range []string{
			"requests", "value: 3", "unit: {request}", "route: /widgets",
			"queue.depth", "value: 1.5",
			"latency", "count: 4", "sum: 20",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("console output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("runtime metrics are dropped by default", func(t *testing.T) {
		log, buf := consoleBuf(t)
		exp := &metricConsole{log: log}
		if err := exp.Export(ctx, rm); err != nil {
			t.Fatalf("Export: %v", err)
		}
		if strings.Contains(buf.String(), "go.memory.used") {
			t.Errorf("runtime metric reached the console:\n%s", buf)
		}
	})

	t.Run("no trace_id on data points", func(t *testing.T) {
		// Collection can run under a context that still holds a span (shutdown
		// does). A data point is not part of that trace.
		log, buf := consoleBuf(t)
		exp := &metricConsole{log: log}
		tp := sdktrace.NewTracerProvider()
		t.Cleanup(func() { _ = tp.Shutdown(ctx) })
		spanCtx, span := tp.Tracer("signals/test").Start(ctx, "op")
		defer span.End()

		if err := exp.Export(spanCtx, rm); err != nil {
			t.Fatalf("Export: %v", err)
		}
		if strings.Contains(buf.String(), "trace_id") {
			t.Errorf("data point carries a trace_id:\n%s", buf)
		}
	})

	t.Run("runtime metrics opt in", func(t *testing.T) {
		log, buf := consoleBuf(t)
		exp := &metricConsole{log: log, runtime: true}
		if err := exp.Export(ctx, rm); err != nil {
			t.Fatalf("Export: %v", err)
		}
		if !strings.Contains(buf.String(), "go.memory.used") {
			t.Errorf("runtime metric missing with RuntimeMetrics on:\n%s", buf)
		}
	})
}
