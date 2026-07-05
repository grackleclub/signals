package signals

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/pterm/pterm"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	otlploghttp "go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
)

// timeFormat is the console timestamp: local wall-clock to the millisecond, no
// date and no zone. The console is a live dev convenience, so the date is
// noise; OTLP carries the authoritative absolute timestamp, which SigNoz shows
// in UTC. It renders time.Now() (local), so a zone marker would only lie.
const timeFormat = "15:04:05.000"

// Logger builds the fanout slog.Logger: a pterm console handler plus, when lp is
// non-nil, an otelslog handler bridging to lp. It installs no globals and owns
// no lifecycle; the caller created lp and is responsible for lp.Shutdown. Pass
// nil for console-only.
func Logger(cfg Config, lp otellog.LoggerProvider) *slog.Logger {
	level, addSource := cfg.levelSource()

	// The console sink is gated by Config.StderrLevel. The OTLP sink is added
	// without a level on purpose: it ships every severity to SigNoz, which is
	// the source of truth and the place to filter. See Config.StderrLevel.
	handlers := []slog.Handler{consoleHandler(os.Stderr, level, addSource, cfg.Console)}
	if lp != nil {
		handlers = append(handlers, otelslog.NewHandler(
			scopeName,
			otelslog.WithLoggerProvider(lp),
		))
	}
	return slog.New(&fanoutHandler{handlers: handlers})
}

// consoleHandler is the pretty dev sink: a pterm logger, wrapped so a span
// context in the log's ctx renders a short trace_id inline (the dev half of the
// correlation contract). pterm is a global singleton, so configuring color here
// also styles any pterm tables/spinners a consumer prints directly — the
// fleet-wide consistency that signals is here to provide.
func consoleHandler(w io.Writer, level slog.Level, addSource bool, c Console) slog.Handler {
	tty := isTerminal(w)
	// A "rich" sink renders ANSI color and multi-line well: an interactive
	// terminal or the GitHub Actions log viewer. Everything else (journald,
	// files, other line-oriented capture) gets plain, one-line output.
	rich := tty || os.Getenv("GITHUB_ACTIONS") == "true"
	// pterm colorizes through a process-global (gookit) with no per-stream
	// toggle. NO_COLOR means "nowhere", so disable it globally; but a plain
	// sink must not disable color for pterm output a consumer sends to its own
	// terminal (e.g. tables on stdout), so strip the color on this stream only
	// rather than reaching for the global.
	switch {
	case os.Getenv("NO_COLOR") != "":
		pterm.DisableColor()
	case os.Getenv("CLICOLOR_FORCE") != "":
		// force color even to a pipe (e.g. bin/test pretty)
	case !rich:
		w = &plainWriter{w}
	}
	// Like color, the prefix-printer badges (pterm.Info/Warning/Error/... that a
	// consumer prints directly) are a process-global we normalize for fleet-wide
	// consistency: pterm ships them at ragged widths and verbose labels, so their
	// background-colored blocks stagger. Give them short tags at one width, the
	// way the logger's own %-5s level tags already line up. Guarded by a Once so
	// the singletons are written just here on the first construction, not raced
	// or rewritten on every consoleHandler call.
	alignBadgesOnce.Do(alignPrefixBadges)
	expand := c.Layout.expand(rich)
	if !expand {
		// pterm wraps a long line to the terminal width (of stdout, 80 by
		// fallback) no matter the sink, which would split a record across
		// several journald entries. Rejoin those continuations so one record is
		// one physical line.
		w = &onelineWriter{w}
	}
	// Caller is not delegated to pterm's WithCaller: pterm walks the stack by a
	// fixed offset, which our fanout/trace wrappers throw off. ptermHandler adds
	// it from the record PC (the true call site) as a normal arg instead, so it
	// also aligns with the other args in the tree.
	logger := pterm.DefaultLogger.
		WithWriter(w).
		WithLevel(ptermLevel(level)).
		WithTime(c.Time.show(tty)).
		WithTimeFormat(timeFormat)
	h := &ptermHandler{logger: logger, expand: expand, caller: addSource}
	if expand {
		h.prefixWidth = prefixWidth(logger)
	}
	return newTraceHandler(h)
}

// treeCont matches pterm's wrapped-continuation prefix: a newline, the pad, and
// the tree glyph (├/└ for an arg, │ for a message wrap). pterm emits the glyph
// and pad unstyled, so this holds whether or not the line is colored.
var treeCont = regexp.MustCompile("\n[ \t]*[│├└][ \t]*")

// onelineWriter rejoins pterm's wrapped continuations into a single line, so the
// one-line layout stays one physical line (one journald entry) even when pterm
// wraps a long record to the stdout terminal width.
type onelineWriter struct{ w io.Writer }

func (o *onelineWriter) Write(b []byte) (int, error) {
	if _, err := o.w.Write(treeCont.ReplaceAll(b, []byte(" "))); err != nil {
		return 0, err
	}
	return len(b), nil
}

// prefixWidth is the display width pterm renders before the message: the 5-wide
// level tag and its trailing space, plus the fixed-width timestamp and its
// space when shown. The timestamp width is constant for timeFormat, so this is
// computed once per handler rather than per record.
func prefixWidth(l *pterm.Logger) int {
	w := 6 // "%-5s" level tag + trailing space
	if l.ShowTime {
		// timeFormat is fixed-width, so measure it off the zero time.
		w += runewidth.StringWidth(time.Time{}.Format(l.TimeFormat)) + 1
	}
	return w
}

// alignBadgesOnce gates alignPrefixBadges so the process-global pterm printers
// are mutated at most once per process, on the first Logger construction. This
// avoids racing a concurrent pterm.Info.Println and re-doing the work on every
// consoleHandler call.
var alignBadgesOnce sync.Once

// alignPrefixBadges normalizes pterm's global PrefixPrinter texts to short tags
// at one display width, centered, so the background-colored badges a consumer
// prints directly (pterm.Info.Println, pterm.Error.Println, ...) form an even
// column. pterm's defaults are ragged and verbose — "INFO" is 4 wide, "SUCCESS"
// and "WARNING" are 7 — so we relabel SUCCESS -> OK and WARNING -> WARN and pad
// every tag to the widest (ERROR/FATAL/DEBUG, 5), which pterm then frames with a
// space on each side. Setting each from a fixed base makes this idempotent. Its
// printers are process-global singletons, so this holds for every consumer.
func alignPrefixBadges() {
	badges := []struct {
		p     *pterm.PrefixPrinter
		label string
	}{
		{&pterm.Info, "INFO"},
		{&pterm.Warning, "WARN"},
		{&pterm.Success, "OK"},
		{&pterm.Error, "ERROR"},
		{&pterm.Fatal, "FATAL"},
		{&pterm.Debug, "DEBUG"},
	}
	width := 0
	for _, b := range badges {
		if w := runewidth.StringWidth(b.label); w > width {
			width = w
		}
	}
	for _, b := range badges {
		b.p.Prefix.Text = centerPad(b.label, width)
	}
}

// centerPad centers s in a field of the given display width, splitting an odd
// remainder with the extra space on the right. A string already at or over the
// width is returned unchanged.
func centerPad(s string, width int) string {
	pad := width - runewidth.StringWidth(s)
	if pad <= 0 {
		return s
	}
	left := pad / 2
	return strings.Repeat(" ", left) + s + strings.Repeat(" ", pad-left)
}

// sgr matches ANSI SGR (color/style) escape sequences, the only control codes
// pterm's logger emits to its writer.
var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

// plainWriter strips SGR sequences from each write so a captured (non-TTY)
// console stays plain without disabling pterm's global color. pterm writes one
// full line per record, so a sequence never straddles two writes.
type plainWriter struct{ w io.Writer }

func (p *plainWriter) Write(b []byte) (int, error) {
	if _, err := p.w.Write(sgr.ReplaceAll(b, nil)); err != nil {
		return 0, err
	}
	return len(b), nil
}

// ptermHandler renders slog records through a pterm.Logger. It replaces
// pterm.NewSlogHandler, whose bridge drops grouped key prefixes, keeps only the
// last WithAttrs (so chained .With loses earlier fields), and orders fields off
// a map. This honors slog's contract instead: attrs accumulate, groups prefix
// their keys, and field order is preserved. Output is otherwise pterm-native —
// it calls the same logger.Args/Info path.
type ptermHandler struct {
	logger      *pterm.Logger
	expand      bool // size each line to its message so every arg trees
	caller      bool // append the record's source location as a "caller" arg
	prefixWidth int  // rendered width before the message, for expand sizing
	groups      []string
	preArgs     []any // bound attrs, already flattened to prefixed key/value pairs
}

func (h *ptermHandler) Enabled(_ context.Context, level slog.Level) bool {
	return h.logger.CanPrint(ptermLevel(level))
}

func (h *ptermHandler) Handle(_ context.Context, r slog.Record) error {
	args := slices.Clip(h.preArgs)
	prefix := h.prefix()
	r.Attrs(func(a slog.Attr) bool {
		args = appendArg(args, prefix, a)
		return true
	})
	if h.caller {
		args = appendCaller(args, r.PC)
	}
	logger := h.logger
	if h.expand {
		// Size MaxWidth to exactly the prefix plus message: the message still
		// fits (no message wrap) while any arg overflows, so every arg drops to
		// pterm's tree. See renderColorful's two width checks.
		args = alignArgs(args)
		logger = logger.WithMaxWidth(h.prefixWidth + msgWidth(r.Message))
	}
	la := logger.Args(args...)
	switch {
	case r.Level >= slog.LevelError:
		logger.Error(r.Message, la)
	case r.Level >= slog.LevelWarn:
		logger.Warn(r.Message, la)
	case r.Level >= slog.LevelInfo:
		logger.Info(r.Message, la)
	default:
		logger.Debug(r.Message, la)
	}
	return nil
}

// alignArgs left-pads each value so the values line up in a column while each
// colon stays tight against its key. Keys are untouched, so pterm's KeyStyles
// (err/error/caller) still apply. It returns args unchanged when there is
// nothing to align (fewer than two keys, or all keys the same width), so the
// common path allocates nothing.
func alignArgs(args []any) []any {
	widest, narrowest := 0, -1
	for i := 0; i+1 < len(args); i += 2 {
		k, ok := args[i].(string)
		if !ok {
			continue
		}
		w := runewidth.StringWidth(k)
		if w > widest {
			widest = w
		}
		if narrowest < 0 || w < narrowest {
			narrowest = w
		}
	}
	if narrowest < 0 || widest == narrowest {
		return args
	}
	out := slices.Clone(args)
	for i := 0; i+1 < len(out); i += 2 {
		k, ok := out[i].(string)
		if !ok {
			continue
		}
		if pad := widest - runewidth.StringWidth(k); pad > 0 {
			out[i+1] = strings.Repeat(" ", pad) + pterm.Sprint(out[i+1])
		}
	}
	return out
}

// appendCaller adds the record's source location as a trailing "caller" arg,
// styled to match pterm's own caller line (gray value, gray-bold key via the
// default KeyStyles). It reads the location from the record PC — the true call
// site — rather than pterm's stack-offset guess, and being a normal arg it
// aligns with the rest in the tree.
func appendCaller(args []any, pc uintptr) []any {
	if pc == 0 {
		return args
	}
	f, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	if f.File == "" {
		return args
	}
	return append(args, "caller", pterm.FgGray.Sprint(fmt.Sprintf("%s:%d", f.File, f.Line)))
}

// msgWidth is the display width of the widest line in msg.
func msgWidth(msg string) int {
	width := 0
	for _, line := range strings.Split(msg, "\n") {
		if w := runewidth.StringWidth(line); w > width {
			width = w
		}
	}
	return width
}

func (h *ptermHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	nh := *h
	nh.preArgs = slices.Clip(h.preArgs)
	prefix := h.prefix()
	for _, a := range attrs {
		nh.preArgs = appendArg(nh.preArgs, prefix, a)
	}
	return &nh
}

func (h *ptermHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	nh := *h
	nh.groups = append(slices.Clip(h.groups), name)
	return &nh
}

func (h *ptermHandler) prefix() string {
	if len(h.groups) == 0 {
		return ""
	}
	return strings.Join(h.groups, ".") + "."
}

// appendArg flattens an attr onto the key/value slice pterm.Args expects,
// prefixing the key with the open group path and recursing into groups (an
// empty-key group inlines its members, matching slog).
func appendArg(args []any, prefix string, a slog.Attr) []any {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return args
	}
	key := prefix + a.Key
	if a.Value.Kind() == slog.KindGroup {
		group := a.Value.Group()
		if len(group) == 0 {
			return args
		}
		if a.Key != "" {
			key += "."
		} else {
			key = prefix
		}
		for _, ga := range group {
			args = appendArg(args, key, ga)
		}
		return args
	}
	return append(args, key, a.Value.Any())
}

// ptermLevel maps an slog threshold onto pterm's coarser level enum, rounding a
// custom level down to the nearest standard severity. A threshold above Error
// disables the console entirely, so a caller that renders its own output (e.g.
// pterm feedback lines) can mute this sink with StderrLevel: slog.LevelError+1
// while OTLP still ships every level.
func ptermLevel(l slog.Level) pterm.LogLevel {
	switch {
	case l <= slog.LevelDebug:
		return pterm.LogLevelDebug
	case l < slog.LevelWarn:
		return pterm.LogLevelInfo
	case l < slog.LevelError:
		return pterm.LogLevelWarn
	case l <= slog.LevelError:
		return pterm.LogLevelError
	default:
		return pterm.LogLevelDisabled
	}
}

// isTerminal reports whether w is a character device (a TTY), so color is only
// emitted to a real terminal — not to a pipe or a captured test buffer.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// traceHandler decorates records with a short trace_id when the ctx carries a
// valid span context. Only the console path uses it; otelslog attaches full
// trace context to OTLP records natively.
//
// The trace_id is kept at the top level even when the caller has opened a
// group: in the common (no-group) case it is appended to the record; once a
// group is open it is injected at the ungrouped base and the caller's
// groups/attrs are replayed over it. The record handed to Handle is already a
// private copy (fanoutHandler clones per child), so it is mutated in place.
type traceHandler struct {
	inner   slog.Handler                      // base + caller mods, for emit
	base    slog.Handler                      // ungrouped base, for top-level id
	mods    []func(slog.Handler) slog.Handler // caller WithAttrs/WithGroup, in order
	grouped bool                              // any WithGroup applied
}

func newTraceHandler(base slog.Handler) *traceHandler {
	return &traceHandler{inner: base, base: base}
}

func (h *traceHandler) with(mod func(slog.Handler) slog.Handler, group bool) *traceHandler {
	return &traceHandler{
		inner:   mod(h.inner),
		base:    h.base,
		mods:    append(slices.Clip(h.mods), mod),
		grouped: h.grouped || group,
	}
}

func (h *traceHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *traceHandler) Handle(ctx context.Context, r slog.Record) error {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return h.inner.Handle(ctx, r)
	}
	id := slog.String("trace_id", shortID(sc.TraceID().String()))
	if !h.grouped {
		r.AddAttrs(id)
		return h.inner.Handle(ctx, r)
	}
	emit := h.base.WithAttrs([]slog.Attr{id})
	for _, m := range h.mods {
		emit = m(emit)
	}
	return emit.Handle(ctx, r)
}

func (h *traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	return h.with(func(x slog.Handler) slog.Handler { return x.WithAttrs(attrs) }, false)
}

func (h *traceHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return h.with(func(x slog.Handler) slog.Handler { return x.WithGroup(name) }, true)
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// fanoutHandler dispatches each record to every enabled child handler, so logs
// reach the console and OTLP from one slog call. Per-handler Enabled gating
// lets each sink keep its own threshold.
type fanoutHandler struct {
	handlers []slog.Handler
}

func (f *fanoutHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range f.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (f *fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range f.handlers {
		if !h.Enabled(ctx, r.Level) {
			continue
		}
		if err := h.Handle(ctx, r.Clone()); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (f *fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	hs := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		hs[i] = h.WithAttrs(attrs)
	}
	return &fanoutHandler{handlers: hs}
}

func (f *fanoutHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return f
	}
	hs := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		hs[i] = h.WithGroup(name)
	}
	return &fanoutHandler{handlers: hs}
}

// loggerProvider builds the OTLP/HTTP LoggerProvider. The caller installs it as
// the global and owns its Shutdown.
func loggerProvider(ctx context.Context, oc otlpConfig, res *resource.Resource) (*sdklog.LoggerProvider, error) {
	var opts []otlploghttp.Option
	if oc.host != "" {
		opts = append(opts, otlploghttp.WithEndpoint(oc.host))
		if oc.insecure {
			opts = append(opts, otlploghttp.WithInsecure())
		}
		if oc.path != "" {
			opts = append(opts, otlploghttp.WithURLPath(oc.path))
		}
	}
	if len(oc.headers) > 0 {
		opts = append(opts, otlploghttp.WithHeaders(oc.headers))
	}
	exp, err := otlploghttp.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("otlp log exporter: %w", err)
	}
	lp := sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)),
	)
	return lp, nil
}
