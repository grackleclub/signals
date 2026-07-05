package signals

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/pterm/pterm"
	"go.opentelemetry.io/otel/trace"
)

func spanContext() context.Context {
	tid, _ := trace.TraceIDFromHex("0123456789abcdef0123456789abcdef")
	sid, _ := trace.SpanIDFromHex("0123456789abcdef")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
	})
	return trace.ContextWithSpanContext(context.Background(), sc)
}

// TestTraceHandler_TopLevelTraceID locks the correlation rendering: the
// trace_id stays at the top level even when the caller opened a group, while
// the caller's own attrs remain grouped.
func TestTraceHandler_TopLevelTraceID(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(newTraceHandler(slog.NewTextHandler(&buf, nil)))

	log.InfoContext(spanContext(), "plain")
	if got := buf.String(); !strings.Contains(got, "trace_id=01234567") {
		t.Errorf("plain: want top-level trace_id, got: %q", got)
	}

	buf.Reset()
	log.WithGroup("req").InfoContext(spanContext(), "grouped", "method", "GET")
	got := buf.String()
	if !strings.Contains(got, "trace_id=01234567") || strings.Contains(got, "req.trace_id") {
		t.Errorf("grouped: want top-level trace_id (not nested under req), got: %q", got)
	}
	if !strings.Contains(got, "req.method=GET") {
		t.Errorf("grouped: caller attr should stay grouped, got: %q", got)
	}
}

// TestTraceHandler_NoSpan: without a span context, no trace_id is added.
func TestTraceHandler_NoSpan(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(newTraceHandler(slog.NewTextHandler(&buf, nil)))

	log.Info("no ctx")
	if strings.Contains(buf.String(), "trace_id") {
		t.Errorf("want no trace_id without a span, got: %q", buf.String())
	}
}

// TestPtermHandler_GroupsAndAttrs locks the reason ptermHandler exists over
// pterm's own bridge: open groups prefix their keys, and chained With accumulates
// rather than dropping all but the last attr.
func TestPtermHandler_GroupsAndAttrs(t *testing.T) {
	var buf bytes.Buffer
	// Strip color per-writer rather than via the global pterm.DisableColor.
	lg := pterm.DefaultLogger.WithWriter(&plainWriter{&buf}).WithLevel(pterm.LogLevelDebug).WithTime(false)
	log := slog.New(&ptermHandler{logger: lg})

	log.WithGroup("req").Info("grouped", "method", "GET")
	if got := buf.String(); !strings.Contains(got, "req.method") {
		t.Errorf("grouped: want req.method prefix, got: %q", got)
	}

	buf.Reset()
	log.With("a", 1).With("b", 2).Info("chained")
	got := buf.String()
	if !strings.Contains(got, "a:") || !strings.Contains(got, "b:") {
		t.Errorf("chained: want both a and b, got: %q", got)
	}
}

func TestTimeMode_show(t *testing.T) {
	cases := []struct {
		m         TimeMode
		tty, want bool
	}{
		{TimeAuto, true, false}, // local terminal: hide
		{TimeAuto, false, true}, // captured: show
		{TimeOn, true, true}, {TimeOn, false, true},
		{TimeOff, true, false}, {TimeOff, false, false},
	}
	for _, c := range cases {
		if got := c.m.show(c.tty); got != c.want {
			t.Errorf("TimeMode(%d).show(%v) = %v, want %v", c.m, c.tty, got, c.want)
		}
	}
}

func TestLayout_expand(t *testing.T) {
	cases := []struct {
		l          Layout
		rich, want bool
	}{
		{LayoutAuto, true, true},   // terminal or GitHub: tree
		{LayoutAuto, false, false}, // journald etc.: one line
		{LayoutTree, true, true}, {LayoutTree, false, true},
		{LayoutOneline, true, false}, {LayoutOneline, false, false},
	}
	for _, c := range cases {
		if got := c.l.expand(c.rich); got != c.want {
			t.Errorf("Layout(%d).expand(%v) = %v, want %v", c.l, c.rich, got, c.want)
		}
	}
}

func TestPlainWriter(t *testing.T) {
	var buf bytes.Buffer
	_, _ = (&plainWriter{&buf}).Write([]byte("\x1b[31mred\x1b[0m plain"))
	if got, want := buf.String(), "red plain"; got != want {
		t.Errorf("plainWriter = %q, want %q", got, want)
	}
}

func TestOnelineWriter(t *testing.T) {
	var buf bytes.Buffer
	_, _ = (&onelineWriter{&buf}).Write([]byte("msg\n    ├ a: 1\n    └ b: 2\n"))
	if got, want := buf.String(), "msg a: 1 b: 2\n"; got != want {
		t.Errorf("onelineWriter = %q, want %q", got, want)
	}
}

// TestConsoleOneline_NoWrap guards the journald invariant: a long record in the
// one-line layout stays one physical line even though pterm wraps to the stdout
// terminal width (80 by fallback). Without the onelineWriter it fragments into
// the tree, splitting one record across several journald entries.
func TestConsoleOneline_NoWrap(t *testing.T) {
	var buf bytes.Buffer
	h := consoleHandler(&buf, slog.LevelDebug, false, Console{Time: TimeOff, Layout: LayoutOneline})
	slog.New(h).Info("processing a request with quite a few fields to log",
		"method", "POST", "path", "/api/v1/things", "status", 200,
		"duration_ms", 42, "user", "alice", "region", "us-west-2")
	if out := strings.TrimRight(buf.String(), "\n"); strings.Contains(out, "\n") {
		t.Errorf("one-line layout must be a single physical line, got:\n%s", buf.String())
	}
}

// TestPtermLevel locks the level mapping, including the mute: a threshold above
// Error disables the console so a caller can own the visible output.
func TestPtermLevel(t *testing.T) {
	cases := []struct {
		name string
		in   slog.Level
		want pterm.LogLevel
	}{
		{"below debug", slog.LevelDebug - 1, pterm.LogLevelDebug},
		{"debug", slog.LevelDebug, pterm.LogLevelDebug},
		{"info", slog.LevelInfo, pterm.LogLevelInfo},
		{"warn", slog.LevelWarn, pterm.LogLevelWarn},
		{"error", slog.LevelError, pterm.LogLevelError},
		{"above error disables", slog.LevelError + 1, pterm.LogLevelDisabled},
	}
	for _, c := range cases {
		if got := ptermLevel(c.in); got != c.want {
			t.Errorf("ptermLevel(%d) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestConsoleMuted proves StderrLevel above Error silences the console sink
// entirely, even for an Error record, so a caller rendering its own output is
// not doubled.
func TestConsoleMuted(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(consoleHandler(&buf, slog.LevelError+1, false, Console{Time: TimeOff}))
	log.Info("info line")
	log.Error("error line")
	if buf.Len() != 0 {
		t.Errorf("muted console must emit nothing, got: %q", buf.String())
	}
}
