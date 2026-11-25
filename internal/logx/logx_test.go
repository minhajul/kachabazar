package logx

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"regexp"
	"strings"
	"testing"

	"kachabazar/internal/trace"
)

func TestLevelForStatus(t *testing.T) {
	tests := []struct {
		status int
		want   slog.Level
	}{
		{200, slog.LevelInfo},
		{201, slog.LevelInfo},
		{302, slog.LevelInfo},
		{399, slog.LevelInfo},
		{400, slog.LevelWarn},
		{401, slog.LevelWarn},
		{402, slog.LevelWarn},
		{409, slog.LevelWarn},
		{499, slog.LevelWarn},
		{500, slog.LevelError},
		{502, slog.LevelError},
		{503, slog.LevelError},
	}
	for _, tt := range tests {
		if got := LevelForStatus(tt.status); got != tt.want {
			t.Errorf("LevelForStatus(%d) = %v, want %v", tt.status, got, tt.want)
		}
	}
}

func TestParseLevel(t *testing.T) {
	tests := []struct {
		in      string
		want    slog.Level
		wantErr bool
	}{
		{"", slog.LevelInfo, false},
		{"debug", slog.LevelDebug, false},
		{"INFO", slog.LevelInfo, false},
		{" warn ", slog.LevelWarn, false},
		{"warning", slog.LevelWarn, false},
		{"error", slog.LevelError, false},
		{"verbose", slog.LevelInfo, true},
	}
	for _, tt := range tests {
		got, err := ParseLevel(tt.in)
		if got != tt.want || (err != nil) != tt.wantErr {
			t.Errorf("ParseLevel(%q) = %v, %v; want %v, err=%v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestJSONLoggerFields(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "orders", slog.LevelInfo, JSON)
	ctx := trace.WithID(context.Background(), "abc123")
	log.With("order_id", "ord-1").InfoContext(ctx, "order received", "qty", 2)
	log.DebugContext(ctx, "filtered out")

	line := strings.TrimSpace(buf.String())
	if strings.Count(line, "\n") != 0 {
		t.Fatalf("expected exactly one line (debug filtered), got %q", buf.String())
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("not JSON: %v: %s", err, line)
	}
	for k, want := range map[string]any{
		"level": "INFO", "msg": "order received", "service": "orders",
		"trace_id": "abc123", "order_id": "ord-1", "qty": float64(2),
	} {
		if m[k] != want {
			t.Errorf("field %s = %v, want %v", k, m[k], want)
		}
	}
	// Key order: time, level, msg, service, trace_id, then With() and call-site fields.
	if !regexp.MustCompile(`^\{"time":"[^"]+Z","level":"INFO","msg":"order received","service":"orders","trace_id":"abc123","order_id":"ord-1","qty":2\}$`).MatchString(line) {
		t.Errorf("unexpected field order: %s", line)
	}
}

func TestTextLoggerFormat(t *testing.T) {
	tests := []struct {
		name  string
		ctx   context.Context
		args  []any
		match string
	}{
		{
			name:  "with trace",
			ctx:   trace.WithID(context.Background(), "abc"),
			args:  []any{"sku", "sku-coffee", "qty", 2},
			match: `^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ INFO \[inventory\] trace=abc sku=sku-coffee qty=2 msg="stock reserved"\n$`,
		},
		{
			name:  "no trace, quoted value",
			ctx:   context.Background(),
			args:  []any{"note", "two words"},
			match: `^\S+ INFO \[inventory\] note="two words" msg="stock reserved"\n$`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			New(&buf, "inventory", slog.LevelInfo, Text).InfoContext(tt.ctx, "stock reserved", tt.args...)
			if !regexp.MustCompile(tt.match).MatchString(buf.String()) {
				t.Errorf("got %q, want match %s", buf.String(), tt.match)
			}
		})
	}
}

func TestJSONFloatsKeepDecimalPoint(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{
		{12, `"v":12.0`},
		{0, `"v":0.0`},
		{12.5, `"v":12.5`},
		{-3, `"v":-3.0`},
		{2900, `"v":2900.0`},
		{math.NaN(), `"v":null`},
		{math.Inf(1), `"v":null`},
		{math.Inf(-1), `"v":null`},
	}
	for _, tt := range tests {
		var buf bytes.Buffer
		New(&buf, "x", slog.LevelInfo, JSON).Info("m", "v", tt.in)
		if !strings.Contains(buf.String(), tt.want+"}") {
			t.Errorf("Float64(%v) logged as %s, want %s", tt.in, strings.TrimSpace(buf.String()), tt.want)
		}
	}
}
