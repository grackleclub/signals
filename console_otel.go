package signals

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// The console exporters render spans and metrics as log records rather than
// formatting anything themselves: the pterm handler already knows how to lay
// out a message and its args, so a span line and a log line look alike and
// obey the same Console knobs (time, layout, color).
//
// Both take a console-only logger. Handing them the fanout logger would ship
// every span and data point to SigNoz a second time, as logs.

// spanConsole prints each finished span to the console. Dev only: pair it with
// a syncer, not a batcher, so a line appears when the span ends.
type spanConsole struct {
	log *slog.Logger
}

// ExportSpans renders one record per span: the name is the message, with the
// duration and ids alongside. The span's own context is rebuilt so the console
// shows the same short trace_id it puts on correlated log lines.
func (e *spanConsole) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	for _, s := range spans {
		sc := s.SpanContext()
		args := []any{
			slog.Duration("dur", s.EndTime().Sub(s.StartTime())),
			slog.String("span_id", sc.SpanID().String()),
		}
		if st := s.Status(); st.Code != codes.Unset {
			args = append(args, slog.String("status", st.Code.String()))
			if st.Description != "" {
				args = append(args, slog.String("status_msg", st.Description))
			}
		}
		args = appendKVs(args, s.Attributes())
		e.log.InfoContext(trace.ContextWithSpanContext(ctx, sc), s.Name(), args...)
	}
	return nil
}

// Shutdown is a no-op: the exporter owns no resources, and the console writer
// belongs to the logger.
func (e *spanConsole) Shutdown(context.Context) error { return nil }

// metricConsole prints each exported data point to the console. Dev only: pair
// it with a short-interval reader, since it is meant to be watched.
type metricConsole struct {
	log *slog.Logger
	// runtime includes the Go runtime instrumentation. Off by default: those
	// instruments are dozens of series per export, which drowns everything else
	// on a terminal. They still reach OTLP either way — this filter is the
	// console's alone.
	runtime bool
}

// Temporality and Aggregation defer to the SDK defaults, so the console reader
// aggregates exactly like the OTLP one and the two never disagree.
func (e *metricConsole) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

func (e *metricConsole) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

// Export renders one record per data point, skipping the runtime scope unless
// asked for it.
func (e *metricConsole) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	// Collection runs under whatever context triggered it, which at shutdown
	// can still hold a span. A data point is not correlated to that trace, so
	// clear the span context rather than printing a misleading trace_id.
	ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	for _, sm := range rm.ScopeMetrics {
		if !e.runtime && sm.Scope.Name == runtime.ScopeName {
			continue
		}
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				points(ctx, e.log, m, d.DataPoints)
			case metricdata.Gauge[float64]:
				points(ctx, e.log, m, d.DataPoints)
			case metricdata.Sum[int64]:
				points(ctx, e.log, m, d.DataPoints)
			case metricdata.Sum[float64]:
				points(ctx, e.log, m, d.DataPoints)
			case metricdata.Histogram[int64]:
				histogram(ctx, e.log, m, d.DataPoints)
			case metricdata.Histogram[float64]:
				histogram(ctx, e.log, m, d.DataPoints)
			}
		}
	}
	return nil
}

func (e *metricConsole) ForceFlush(context.Context) error { return nil }

// Shutdown is a no-op, as for spanConsole.
func (e *metricConsole) Shutdown(context.Context) error { return nil }

// points renders a gauge or sum: the value, then unit and point attributes.
// Free functions rather than methods because Go has no generic methods.
func points[N int64 | float64](
	ctx context.Context,
	log *slog.Logger,
	m metricdata.Metrics,
	dps []metricdata.DataPoint[N],
) {
	for _, dp := range dps {
		args := []any{slog.Any("value", dp.Value)}
		log.InfoContext(ctx, m.Name, tail(args, m, dp.Attributes)...)
	}
}

// histogram renders count and sum. The buckets stay out of the console: they
// are what SigNoz is for.
func histogram[N int64 | float64](
	ctx context.Context,
	log *slog.Logger,
	m metricdata.Metrics,
	dps []metricdata.HistogramDataPoint[N],
) {
	for _, dp := range dps {
		args := []any{
			slog.Uint64("count", dp.Count),
			slog.Any("sum", dp.Sum),
		}
		log.InfoContext(ctx, m.Name, tail(args, m, dp.Attributes)...)
	}
}

// tail appends what every data point carries: the unit, when the instrument
// declares one, then the point's attributes.
func tail(args []any, m metricdata.Metrics, attrs attribute.Set) []any {
	if m.Unit != "" {
		args = append(args, slog.String("unit", m.Unit))
	}
	return appendKVs(args, attrs.ToSlice())
}

// appendKVs carries OTel attributes across to slog, keys and all.
func appendKVs(args []any, kvs []attribute.KeyValue) []any {
	for _, kv := range kvs {
		args = append(args, slog.Any(string(kv.Key), kv.Value.AsInterface()))
	}
	return args
}
