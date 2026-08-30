// Package signals is OTel-native observability for grackleclub services:
// logs, metrics, and traces bootstrapped from one Setup call, exported over
// OTLP/HTTP to SigNoz as the single source of truth.
//
// Call Setup once from main: it installs the global tracer, meter, and logger
// providers plus the W3C propagator — all sharing one Resource — and returns a
// ready *slog.Logger and a shutdown that flushes every exporter. Libraries do
// not call Setup; they obtain a tracer/meter from the installed globals via
// otel.Tracer(scope) / otel.Meter(scope).
//
// Logs emitted with a context inside a span are correlated with their trace by
// construction. With no OTLP endpoint configured, signals degrades to a
// console-only logger — no exporters, no error ("graceful off").
//
// Config.TraceFile (OTEL_TRACE_FILE_PATH) appends every span to a JSON Lines
// file for local debugging, with or without an OTLP endpoint.
//
// The console sink is a pterm logger. Because pterm is a process-global
// singleton, the styling signals sets is shared by any pterm component a
// consumer prints directly (tables, spinners, boxes), so they match the logs
// with no wiring — see examples.md. signals renders through its own slog
// handler rather than pterm's bundled bridge, so attribute order is preserved,
// open groups prefix their keys, and chained With accumulates. Tune the sink
// via Config.Console.
package signals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	otlpmetrichttp "go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otlptracehttp "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	logglobal "go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// scopeName is this package's instrumentation scope (convention: import path).
const scopeName = "github.com/grackleclub/signals"

// Setup installs the global tracer, meter, and logger providers plus the W3C
// propagator, all sharing one Resource, and returns a ready slog.Logger and a
// shutdown that flushes/closes every exporter.
//
// Call once from main; defer the shutdown. Libraries must not call Setup —
// they obtain a tracer/meter from the installed globals via otel.Tracer(scope)
// / otel.Meter(scope).
//
// With nothing resolved (Config.Endpoint, Config.TraceFile, and the OTEL_* env
// vars all empty), Setup degrades to a console-only logger: no exporters, no
// error ("graceful off"). A Config.TraceFile alone installs traces to that
// file; metrics and logs need an OTLP endpoint.
func Setup(ctx context.Context, cfg Config) (
	shutdown func(context.Context) error,
	logger *slog.Logger,
	err error,
) {
	cfg = cfg.resolved()

	res, err := newResource(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("signals setup: %w", err)
	}

	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	// closers run in reverse install order on shutdown.
	var closers []func(context.Context) error
	shutdown = func(ctx context.Context) error {
		var errs []error
		for i := len(closers) - 1; i >= 0; i-- {
			if err := closers[i](ctx); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	// Graceful off: nothing configured => console only, no exporters.
	if !cfg.tracesEnabled() {
		return shutdown, Logger(cfg, nil), nil
	}

	oc, err := cfg.otlp()
	if err != nil {
		return nil, nil, fmt.Errorf("signals setup: %w", err)
	}

	// On any failure past here, flush/close what's already installed before
	// returning — a failed Setup must not leak exporters or batch goroutines.
	tp, closeTraceFile, err := tracerProvider(ctx, cfg, oc, res)
	if err != nil {
		_ = shutdown(ctx)
		return nil, nil, fmt.Errorf("signals setup traces: %w", err)
	}
	otel.SetTracerProvider(tp)
	// closers run in reverse, so the file close is appended first: the provider
	// flushes its last spans into a file that is still open.
	if closeTraceFile != nil {
		closers = append(closers, closeTraceFile)
	}
	closers = append(closers, tp.Shutdown)

	// A trace file alone installs traces; metrics and logs have no sink without
	// an OTLP endpoint, so they stay off.
	if !cfg.otlpEnabled() {
		return shutdown, Logger(cfg, nil), nil
	}

	mp, err := meterProvider(ctx, oc, res)
	if err != nil {
		_ = shutdown(ctx)
		return nil, nil, fmt.Errorf("signals setup metrics: %w", err)
	}
	otel.SetMeterProvider(mp)
	closers = append(closers, mp.Shutdown)

	if !cfg.DisableRuntimeMetrics {
		if err := runtime.Start(runtime.WithMeterProvider(mp)); err != nil {
			_ = shutdown(ctx)
			return nil, nil, fmt.Errorf("signals setup runtime metrics: %w", err)
		}
	}

	lp, err := loggerProvider(ctx, oc, res)
	if err != nil {
		_ = shutdown(ctx)
		return nil, nil, fmt.Errorf("signals setup logs: %w", err)
	}
	logglobal.SetLoggerProvider(lp)
	closers = append(closers, lp.Shutdown)

	return shutdown, Logger(cfg, lp), nil
}

// tracerProvider builds the TracerProvider over whatever is configured:
// OTLP/HTTP, a JSON Lines file (Config.TraceFile), or both, each behind its own
// batcher. The default sampler is ParentBased(AlwaysSample) — overridable via
// OTEL_TRACES_SAMPLER — so the SigNoz ingester sees complete traces to
// tail-sample.
//
// The second return closes the trace file and is nil when none is configured.
// The caller must run it after tp.Shutdown, so the final flush still lands.
func tracerProvider(ctx context.Context, cfg Config, oc otlpConfig, res *resource.Resource) (
	*sdktrace.TracerProvider,
	func(context.Context) error,
	error,
) {
	tpOpts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res)}

	if cfg.otlpEnabled() {
		var opts []otlptracehttp.Option
		if oc.host != "" {
			opts = append(opts, otlptracehttp.WithEndpoint(oc.host))
			if oc.insecure {
				opts = append(opts, otlptracehttp.WithInsecure())
			}
			if oc.path != "" {
				opts = append(opts, otlptracehttp.WithURLPath(oc.path))
			}
		}
		if len(oc.headers) > 0 {
			opts = append(opts, otlptracehttp.WithHeaders(oc.headers))
		}
		exp, err := otlptracehttp.New(ctx, opts...)
		if err != nil {
			return nil, nil, fmt.Errorf("otlp trace exporter: %w", err)
		}
		tpOpts = append(tpOpts, sdktrace.WithBatcher(exp))
	}

	var closeFile func(context.Context) error
	if cfg.TraceFile != "" {
		// Append, so a restart adds to the file rather than truncating it.
		f, err := os.OpenFile(cfg.TraceFile,
			os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, nil, fmt.Errorf("opening trace file %q: %w", cfg.TraceFile, err)
		}
		// stdouttrace's encoder is compact by default: one span per line, so the
		// file is JSON Lines.
		exp, err := stdouttrace.New(stdouttrace.WithWriter(f))
		if err != nil {
			_ = f.Close()
			return nil, nil, fmt.Errorf("trace file exporter: %w", err)
		}
		closeFile = func(context.Context) error { return f.Close() }
		tpOpts = append(tpOpts, sdktrace.WithBatcher(exp))
	}

	return sdktrace.NewTracerProvider(tpOpts...), closeFile, nil
}

// meterProvider builds the OTLP/HTTP MeterProvider with a periodic reader (the
// SDK default interval, overridable via OTEL_METRIC_EXPORT_INTERVAL).
func meterProvider(ctx context.Context, oc otlpConfig, res *resource.Resource) (*sdkmetric.MeterProvider, error) {
	var opts []otlpmetrichttp.Option
	if oc.host != "" {
		opts = append(opts, otlpmetrichttp.WithEndpoint(oc.host))
		if oc.insecure {
			opts = append(opts, otlpmetrichttp.WithInsecure())
		}
		if oc.path != "" {
			opts = append(opts, otlpmetrichttp.WithURLPath(oc.path))
		}
	}
	if len(oc.headers) > 0 {
		opts = append(opts, otlpmetrichttp.WithHeaders(oc.headers))
	}
	exp, err := otlpmetrichttp.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("otlp metric exporter: %w", err)
	}
	return sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)),
	), nil
}

// otlpConfig is the OTLP/HTTP transport resolved once from Config and shared by
// all three exporters. A zero host means "no explicit endpoint" — the exporters
// then read OTEL_EXPORTER_OTLP[_*]_ENDPOINT natively (per-signal precedence,
// default /v1/{signal} paths). nil headers likewise defer to the SDK's env.
type otlpConfig struct {
	host     string
	insecure bool
	path     string
	headers  map[string]string
}

// otlp resolves the OTLP transport from Config. An explicit Config.Endpoint is
// validated and split into host/insecure/path (and, being explicit, overrides
// the env). A Token becomes a bearer header merged over OTEL_EXPORTER_OTLP_-
// HEADERS so both are honored rather than one clobbering the other.
func (c Config) otlp() (otlpConfig, error) {
	var oc otlpConfig
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil {
			return otlpConfig{}, fmt.Errorf("parsing endpoint %q: %w", c.Endpoint, err)
		}
		if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return otlpConfig{}, fmt.Errorf(
				"endpoint %q must be an http(s) URL with a host", c.Endpoint)
		}
		oc.host = u.Host
		oc.insecure = u.Scheme == "http"
		if oc.path = u.Path; oc.path == "/" {
			oc.path = ""
		}
	}
	if c.Token != "" {
		oc.headers = envHeaders()
		oc.headers["Authorization"] = "Bearer " + c.Token
	}
	return oc, nil
}

// envHeaders parses OTEL_EXPORTER_OTLP_HEADERS ("k1=v1,k2=v2") so a bearer Token
// can be merged with caller-set headers instead of replacing them.
func envHeaders() map[string]string {
	h := map[string]string{}
	for kv := range strings.SplitSeq(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok || k == "" {
			continue
		}
		h[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return h
}
