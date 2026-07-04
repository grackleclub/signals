# examples

`Setup` returns an `*slog.Logger`; that is the surface. The console sink is a [pterm](https://github.com/pterm/pterm) logger, and because pterm is a process-global singleton the styling signals sets is shared: import pterm directly and its `Default*` printers (tables, spinners, boxes) match your logs with no wiring. See pterm's own docs for those.

## logging

Pass a `ctx` that carries a span and the console renders a short `trace_id` inline, while the OTLP sink ships the full trace context.

```go
shutdown, log, err := signals.Setup(ctx, signals.Config{Env: "prod"})
if err != nil {
	return fmt.Errorf("setup signals: %w", err)
}
defer shutdown(ctx)

log.InfoContext(ctx, "listening", "addr", ":8080", "tls", true)
log.WarnContext(ctx, "retrying", "attempt", 3)
log.ErrorContext(ctx, "upstream failed", "err", err)
```

## console tuning

Tuning lives on `Config.Console`:

```go
signals.Setup(ctx, signals.Config{
	Console: signals.Console{Time: signals.TimeOff, Layout: signals.LayoutTree},
})
```

`Time` defaults to `TimeAuto`: the timestamp is hidden at an interactive terminal (local) and shown when stderr is captured (CI, a file, journald), because a captured log needs its own clock. Force it with `TimeOn` / `TimeOff`.

`Layout` defaults to `LayoutAuto`, arranging args by where output lands. On a terminal or in GitHub Actions it uses a tree, each arg on its own line with values aligned in a column:

```
INFO  listening
    ├ addr: :8080
    └ tls:  true
```

Everywhere else (journald, files, other line-oriented capture, where a multi-line record would fragment into separate entries) it keeps the record on one line:

```
13:37:00.220 INFO  listening addr: :8080 tls: true
```

Force either with `LayoutTree` / `LayoutOneline`.

## notes

- Color and layout track the same signal: on a terminal or in GitHub Actions (both render ANSI and multi-line) you get color and the tree; elsewhere (journald, files) output is stripped to plain and one line. `NO_COLOR` forces plain everywhere; `CLICOLOR_FORCE` keeps color even when captured.
- signals renders the console through its own slog handler rather than pterm's bundled bridge, so attribute order is preserved, open groups prefix their keys (`req.method`), and chained `.With` accumulates. pterm's own `NewSlogHandler` does none of these.
