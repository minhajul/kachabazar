package logx

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strconv"
	"strings"

	"kachabazar/internal/trace"
)

type Format int

const (
	JSON Format = iota
	Text
)

func New(w io.Writer, service string, level slog.Level, format Format) *slog.Logger {
	if format == Text {
		return slog.New(newTextHandler(w, service, level))
	}
	return slog.New(&jsonHandler{next: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}).
		WithAttrs([]slog.Attr{slog.String("service", service)})})
}

func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "", "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("unknown log level %q", s)
	}
}

func LevelForStatus(status int) slog.Level {
	switch {
	case status >= 500:
		return slog.LevelError
	case status >= 400:
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}

type jsonHandler struct {
	next  slog.Handler
	attrs []slog.Attr
}

func (h *jsonHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h *jsonHandler) Handle(ctx context.Context, r slog.Record) error {
	var buf [16]slog.Attr
	as := buf[:0]
	if id := trace.FromContext(ctx); id != "" {
		as = append(as, slog.String("trace_id", id))
	}
	for _, a := range h.attrs {
		as = append(as, stableFloat(a))
	}
	r.Attrs(func(a slog.Attr) bool { as = append(as, stableFloat(a)); return true })

	nr := slog.NewRecord(r.Time.UTC(), r.Level, r.Message, r.PC)
	nr.AddAttrs(as...)
	return h.next.Handle(ctx, nr)
}

func (h *jsonHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &jsonHandler{next: h.next, attrs: append(h.attrs[:len(h.attrs):len(h.attrs)], as...)}
}

func (h *jsonHandler) WithGroup(name string) slog.Handler {
	return &jsonHandler{next: h.next.WithAttrs(h.attrs).WithGroup(name)}
}

func stableFloat(a slog.Attr) slog.Attr {
	if a.Value.Kind() != slog.KindFloat64 {
		return a
	}
	switch f := a.Value.Float64(); {
	case math.IsNaN(f) || math.IsInf(f, 0):
		return slog.Any(a.Key, nil)
	case f == math.Trunc(f):
		return slog.Any(a.Key, json.Number(strconv.FormatFloat(f, 'f', 1, 64)))
	default:
		return a
	}
}
