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
	"fmt"
	"io"
	"log/slog"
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
	var h slog.Handler
	switch format {
	case Text:
		h = newTextHandler(w, service, level)
	default:
		h = &traceHandler{next: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: utcTime}).
			WithAttrs([]slog.Attr{slog.String("service", service)})}
	}
	return slog.New(h)
}

// utcTime renders the record time in UTC so every service (and both formats) agree.
func utcTime(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
		a.Value = slog.TimeValue(a.Value.Time().UTC())
	}
	return a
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

// traceHandler injects trace_id (from ctx) right after "service", so JSON lines
// always read: time, level, msg, service, trace_id, <other fields>.
//
// Attributes added with Logger.With are held back and emitted after trace_id
// (the wrapped JSON handler would otherwise pre-render them before it).
type traceHandler struct {
	next  slog.Handler
	attrs []slog.Attr
}

func (h *traceHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h *traceHandler) Handle(ctx context.Context, r slog.Record) error {
	id := trace.FromContext(ctx)
	if id == "" && len(h.attrs) == 0 {
		return h.next.Handle(ctx, r)
	}
	nr := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	if id != "" {
		nr.AddAttrs(slog.String("trace_id", id))
	}
	nr.AddAttrs(h.attrs...)
	r.Attrs(func(a slog.Attr) bool { nr.AddAttrs(a); return true })
	return h.next.Handle(ctx, nr)
}

func (h *traceHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &traceHandler{next: h.next, attrs: append(h.attrs[:len(h.attrs):len(h.attrs)], as...)}
}

// WithGroup materialises held attributes first so they stay outside the group.
func (h *traceHandler) WithGroup(name string) slog.Handler {
	return &traceHandler{next: h.next.WithAttrs(h.attrs).WithGroup(name)}
}
