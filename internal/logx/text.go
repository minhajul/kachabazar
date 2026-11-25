package logx

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"kachabazar/internal/trace"
)

// textHandler writes deliberately "legacy" plain-text lines:
//
//	2026-11-25T15:30:01Z INFO [inventory] trace=abc sku=sku-coffee qty=2 msg="stock reserved"
type textHandler struct {
	mu      *sync.Mutex
	w       io.Writer
	service string
	level   slog.Leveler
	prefix  string // group prefix, e.g. "req."
	attrs   []byte // pre-rendered " k=v" pairs from WithAttrs
}

func newTextHandler(w io.Writer, service string, level slog.Leveler) *textHandler {
	return &textHandler{mu: &sync.Mutex{}, w: w, service: service, level: level}
}

func (h *textHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= h.level.Level()
}

func (h *textHandler) Handle(ctx context.Context, r slog.Record) error {
	var b bytes.Buffer
	t := r.Time
	if t.IsZero() {
		t = time.Now()
	}
	b.WriteString(t.UTC().Format(time.RFC3339))
	b.WriteByte(' ')
	b.WriteString(r.Level.String())
	b.WriteString(" [")
	b.WriteString(h.service)
	b.WriteByte(']')
	if id := trace.FromContext(ctx); id != "" {
		b.WriteString(" trace=")
		b.WriteString(id)
	}
	b.Write(h.attrs)
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(&b, h.prefix, a)
		return true
	})
	b.WriteString(" msg=")
	b.WriteString(strconv.Quote(r.Message))
	b.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.w.Write(b.Bytes())
	return err
}

func (h *textHandler) WithAttrs(as []slog.Attr) slog.Handler {
	var b bytes.Buffer
	b.Write(h.attrs)
	for _, a := range as {
		appendAttr(&b, h.prefix, a)
	}
	nh := *h
	nh.attrs = b.Bytes()
	return &nh
}

func (h *textHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	nh := *h
	nh.prefix = h.prefix + name + "."
	return &nh
}

func appendAttr(b *bytes.Buffer, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, ga := range a.Value.Group() {
			appendAttr(b, p, ga)
		}
		return
	}
	b.WriteByte(' ')
	b.WriteString(prefix)
	b.WriteString(a.Key)
	b.WriteByte('=')
	var s string
	if a.Value.Kind() == slog.KindTime {
		s = a.Value.Time().UTC().Format(time.RFC3339Nano)
	} else {
		s = a.Value.String()
	}
	if needsQuote(s) {
		s = strconv.Quote(s)
	}
	b.WriteString(s)
}

func needsQuote(s string) bool {
	return s == "" || strings.ContainsAny(s, " \t\n\r\"=")
}
