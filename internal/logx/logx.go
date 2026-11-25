// Package logx builds the slog loggers used by every kachabazar service.
//
// Two output formats exist on purpose:
//   - JSON (gateway, orders, payments): structured, easy to query.
//   - plain text (inventory): a classic "key=value" line, to exercise pipelines
//     that have to cope with unstructured logs.
//
// Both formats pull trace_id from the context, so handlers should log with the
// *Context variants (InfoContext, WarnContext, ...).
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

// Format selects the log line encoding.
type Format int

const (
	JSON Format = iota
	Text
)

// New returns a logger that writes to w and tags every record with service.
func New(w io.Writer, service string, level slog.Level, format Format) *slog.Logger {
	if format == Text {
		return slog.New(newTextHandler(w, service, level))
	}
	return slog.New(&jsonHandler{next: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}).
		WithAttrs([]slog.Attr{slog.String("service", service)})})
}

// ParseLevel maps LOG_LEVEL values to slog levels. Unknown values return an error
// together with slog.LevelInfo so callers can fall back and complain.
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

// LevelForStatus picks the access-log level for an HTTP status code:
// 5xx → ERROR, 4xx → WARN, everything else → INFO.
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

// jsonHandler wraps slog's JSONHandler and rebuilds each record once so that:
//   - lines read: time (UTC), level, msg, service, trace_id, <other fields>;
//   - Logger.With attributes come after trace_id (the wrapped handler would
//     otherwise pre-render them in front of it);
//   - float fields keep one JSON type: Go encodes 12.0 as 12, which log stores
//     (OpenObserve, Elasticsearch) would infer as an integer column.
type jsonHandler struct {
	next  slog.Handler
	attrs []slog.Attr // from WithAttrs, emitted after trace_id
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

// WithGroup materialises held attributes first so they stay outside the group.
// (Not used by the services; trace_id would land inside the group.)
func (h *jsonHandler) WithGroup(name string) slog.Handler {
	return &jsonHandler{next: h.next.WithAttrs(h.attrs).WithGroup(name)}
}

// stableFloat renders whole-number floats with a decimal point (12 -> 12.0) and
// NaN/±Inf as null. JSON has no NaN/Inf; slog would write an "!ERROR:..." string
// instead, flipping the field to a string type.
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
