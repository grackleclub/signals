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
// For dev, Console.Spans and Console.Metrics render traces and metrics on the
// console in the same pterm styling as the logs, with or without an endpoint.
// Production leaves both off and ships all three signals over OTLP.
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
	"time"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	otlpmetrichttp "go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otlptracehttp "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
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
// With no OTLP endpoint resolved (Config.Endpoint and the OTEL_* env vars all
// empty) and no console rendering asked for, Setup degrades to a console-only
// logger: no providers, no error ("graceful off"). Console.Spans and
// Console.Metrics each install their own provider without an endpoint; logs
// reach OTLP only.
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

	// Graceful off: nothing configured => console logs only, no providers.
	if !cfg.tracesEnabled() && !cfg.metricsEnabled() {
		return shutdown, Logger(cfg, nil), nil
	}

	oc, err := cfg.otlp()
	if err != nil {
		return nil, nil, fmt.Errorf("signals setup: %w", err)
	}

	// The console exporters write through their own console-only logger, never
	// the fanout: routing them through the OTLP log sink would ship every span
	// and data point to SigNoz a second time, as logs.
	console := Logger(cfg, nil)

	// On any failure past here, flush/close what's already installed before
	// returning — a failed Setup must not leak exporters or batch goroutines.
	if cfg.tracesEnabled() {
		tp, err := tracerProvider(ctx, cfg, oc, res, console)
		if err != nil {
			_ = shutdown(ctx)
			return nil, nil, fmt.Errorf("signals setup traces: %w", err)
		}
		otel.SetTracerProvider(tp)
		closers = append(closers, tp.Shutdown)
	}

	if cfg.metricsEnabled() {
		mp, err := meterProvider(ctx, cfg, oc, res, console)
		if err != nil {
			_ = shutdown(ctx)
			return nil, nil, fmt.Errorf("signals setup metrics: %w", err)
		}
		otel.SetMeterProvider(mp)
		closers = append(closers, mp.Shutdown)

		if cfg.runtimeMetricsEnabled() {
			if err := runtime.Start(runtime.WithMeterProvider(mp)); err != nil {
				_ = shutdown(ctx)
				return nil, nil, fmt.Errorf("signals setup runtime metrics: %w", err)
			}
		}
	}

	// Logs have no console-only mode to install: the console logger is always
	// built. Without an endpoint there is nothing more to do.
	if !cfg.otlpEnabled() {
		return shutdown, console, nil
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

// tracerProvider builds the TracerProvider over whatever is configured: OTLP
// batched, the console synchronously (Console.Spans), or both. The default
// sampler is ParentBased(AlwaysSample) — overridable via OTEL_TRACES_SAMPLER —
// so the SigNoz ingester sees complete traces to tail-sample.
func tracerProvider(
	ctx context.Context,
	cfg Config,
	oc otlpConfig,
	res *resource.Resource,
	console *slog.Logger,
) (*sdktrace.TracerProvider, error) {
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
			return nil, fmt.Errorf("otlp trace exporter: %w", err)
		}
		tpOpts = append(tpOpts, sdktrace.WithBatcher(exp))
	}

	if cfg.Console.Spans {
		// A syncer, not a batcher: the line belongs on screen when the span
		// ends, in the order a dev watched it happen.
		tpOpts = append(tpOpts, sdktrace.WithSyncer(&spanConsole{log: console}))
	}

	return sdktrace.NewTracerProvider(tpOpts...), nil
}

// consoleMetricInterval is how often Console.Metrics prints. The SDK's own
// default (60s, OTEL_METRIC_EXPORT_INTERVAL) is right for an ingester and far
// too slow for someone watching a terminal.
const consoleMetricInterval = 10 * time.Second

// meterProvider builds the MeterProvider with a reader per destination: OTLP on
// the SDK default interval (overridable via OTEL_METRIC_EXPORT_INTERVAL), and
// the console on consoleMetricInterval.
func meterProvider(
	ctx context.Context,
	cfg Config,
	oc otlpConfig,
	res *resource.Resource,
	console *slog.Logger,
) (*sdkmetric.MeterProvider, error) {
	mpOpts := []sdkmetric.Option{sdkmetric.WithResource(res)}

	if cfg.otlpEnabled() {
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
		mpOpts = append(mpOpts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)))
	}

	if cfg.Console.Metrics {
		exp := &metricConsole{log: console, runtime: cfg.Console.RuntimeMetrics}
		mpOpts = append(mpOpts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(
			exp,
			sdkmetric.WithInterval(consoleMetricInterval),
		)))
	}

	return sdkmetric.NewMeterProvider(mpOpts...), nil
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
