package signals_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"testing"

	"github.com/grackleclub/signals"
	"github.com/pterm/pterm"
	"go.opentelemetry.io/otel/trace"
)

// TestPretty is the kitchen sink: it emits a record at every level and a wide
// spread of attribute shapes, inside a span context, so the pterm console
// output is inspectable when the test runs:
//
//	./bin/test pretty      # local (no time) and CI (time) variants
//
// It is not a golden-file assertion — the value is eyeballing the pretty
// output (color, timestamp, inline trace_id correlation). SIGNALS_PRETTY_TIME
// forces the timestamp on/off (unset = the TimeAuto default); the harness shows
// both the local and captured looks.
func TestPretty(t *testing.T) {
	log := signals.Logger(signals.Config{
		StderrLevel: slog.LevelDebug,
		Console:     signals.Console{Time: prettyTime(), Layout: signals.LayoutTree},
	}, nil)
	if log == nil {
		t.Fatal("Logger returned nil")
	}

	// A fixed span context so the console handler renders a short trace_id
	// inline, demonstrating the correlation contract in dev.
	tid, _ := trace.TraceIDFromHex("0123456789abcdef0123456789abcdef")
	sid, _ := trace.SpanIDFromHex("0123456789abcdef")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	// Every level.
	log.DebugContext(ctx, "debug: fine-grained detail", "count", 1)
	log.InfoContext(ctx, "info: the normal case", "addr", ":8080", "ready", true)
	log.WarnContext(ctx, "warn: something to watch", "retries", 3)
	log.ErrorContext(ctx, "error: it broke", "err", errors.New("boom"))

	// A spread of attribute shapes / a group.
	log.InfoContext(ctx, "kitchen sink",
		slog.String("string", "value"),
		slog.Int("int", 42),
		slog.Float64("float", 3.14),
		slog.Bool("bool", true),
		slog.Duration("dur", 0),
		slog.Group("nested",
			slog.String("inner", "x"),
			slog.Int("n", 7),
		),
	)

	// A child logger with bound attributes, no ctx (uncorrelated on purpose).
	log.With("component", "demo").Warn("uncorrelated: no ctx, no trace_id")
}

// TestBadges prints the six aligned pterm prefix printers — the badges a
// consumer prints directly via pterm.Info.Println and friends — so their
// normalized widths are inspectable:
//
//	./bin/test badges
//
// Logger() aligns the badges (SUCCESS->OK, WARNING->WARN, padded to one width)
// as a side effect; this just exercises each printer. Like TestPretty it is an
// eyeball test, not a golden assertion.
func TestBadges(t *testing.T) {
	if signals.Logger(signals.Config{StderrLevel: slog.LevelDebug}, nil) == nil {
		t.Fatal("Logger returned nil")
	}
	pterm.Info.Println("info message")
	pterm.Warning.Println("warning message")
	pterm.Success.Println("success message")
	pterm.Error.Println("error message")
	pterm.Fatal.WithFatal(false).Println("fatal message")
	pterm.Debug.WithDebugger(false).Println("debug message")

	// The six defaults draw from only Bg{Cyan, Yellow, Green, LightRed,
	// LightRed, Gray} — Error and Fatal share LightRed, Debug reuses Gray. This
	// palette prints every named pterm background (fg picked for contrast) so
	// alternatives are eyeballable. pterm also does truecolor via NewRGBStyle.
	t.Log("palette: named background colors")
	for _, s := range []struct {
		name   string
		fg, bg pterm.Color
	}{
		{"black", pterm.FgLightWhite, pterm.BgBlack},
		{"red", pterm.FgLightWhite, pterm.BgRed},
		{"green", pterm.FgBlack, pterm.BgGreen},
		{"yellow", pterm.FgBlack, pterm.BgYellow},
		{"blue", pterm.FgLightWhite, pterm.BgBlue},
		{"magenta", pterm.FgLightWhite, pterm.BgMagenta},
		{"cyan", pterm.FgBlack, pterm.BgCyan},
		{"white", pterm.FgBlack, pterm.BgWhite},
		{"lightRed", pterm.FgBlack, pterm.BgLightRed},
		{"lightGreen", pterm.FgBlack, pterm.BgLightGreen},
		{"lightYellow", pterm.FgBlack, pterm.BgLightYellow},
		{"lightBlue", pterm.FgBlack, pterm.BgLightBlue},
		{"lightMagenta", pterm.FgBlack, pterm.BgLightMagenta},
		{"lightCyan", pterm.FgBlack, pterm.BgLightCyan},
		{"lightWhite", pterm.FgBlack, pterm.BgLightWhite},
		{"darkGray", pterm.FgLightWhite, pterm.BgDarkGray},
	} {
		badge := pterm.PrefixPrinter{
			MessageStyle: pterm.NewStyle(pterm.FgDefault),
			Prefix: pterm.Prefix{
				Style: pterm.NewStyle(s.fg, s.bg),
				Text:  fmt.Sprintf("%-12s", s.name),
			},
		}
		badge.Println(s.name)
	}
}

// prettyTime reads SIGNALS_PRETTY_TIME so the harness can force the timestamp
// on (the captured/CI look) or off (the local look); unset is the TimeAuto
// default, which under go test's piped stderr resolves to on.
func prettyTime() signals.TimeMode {
	switch os.Getenv("SIGNALS_PRETTY_TIME") {
	case "off":
		return signals.TimeOff
	case "on":
		return signals.TimeOn
	default:
		return signals.TimeAuto
	}
}
