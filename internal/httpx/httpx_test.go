package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kachabazar/internal/logx"
	"kachabazar/internal/trace"
)

func TestWrapTraceID(t *testing.T) {
	tests := []struct {
		name       string
		header     string
		wantSame   bool // response echoes the inbound header
		wantLength int  // when generated
	}{
		{"generated when missing", "", false, 32},
		{"kept when present", "trace-from-client-01", true, 0},
		{"replaced when garbage", "bad id with spaces", false, 32},
		{"replaced when too long", strings.Repeat("a", 65), false, 32},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var seen string
			h := Wrap(slog.New(slog.NewTextHandler(io.Discard, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = trace.FromContext(r.Context())
			}))
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			if tt.header != "" {
				req.Header.Set(trace.Header, tt.header)
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			got := rr.Header().Get(trace.Header)
			if got != seen {
				t.Fatalf("response header %q != context trace %q", got, seen)
			}
			if tt.wantSame && got != tt.header {
				t.Errorf("trace = %q, want inbound %q", got, tt.header)
			}
			if !tt.wantSame && len(got) != tt.wantLength {
				t.Errorf("generated trace %q has length %d, want %d", got, len(got), tt.wantLength)
			}
		})
	}
}

func TestTraceTransportForwardsHeader(t *testing.T) {
	tests := []struct {
		name   string
		ctxID  string
		want   string
		preset string
	}{
		{"forwards context id", "t-1", "t-1", ""},
		{"no id, no header", "", "", ""},
		{"overrides stale header", "t-2", "t-2", "stale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get(trace.Header)
			}))
			defer srv.Close()

			ctx := context.Background()
			if tt.ctxID != "" {
				ctx = trace.WithID(ctx, tt.ctxID)
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			if tt.preset != "" {
				req.Header.Set(trace.Header, tt.preset)
			}
			resp, err := NewClient(0).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if got != tt.want {
				t.Errorf("server saw %q, want %q", got, tt.want)
			}
			if tt.preset != "" && req.Header.Get(trace.Header) != tt.preset {
				t.Errorf("caller's request was mutated")
			}
		})
	}
}

func TestAccessLogLevelAndHealthz(t *testing.T) {
	tests := []struct {
		path      string
		status    int
		wantLevel string // "" = no log line expected
	}{
		{"/ok", 200, "INFO"},
		{"/missing", 404, "WARN"},
		{"/boom", 503, "ERROR"},
		{HealthPath, 200, ""},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			var buf bytes.Buffer
			log := logx.New(&buf, "gateway", slog.LevelDebug, logx.JSON)
			h := Wrap(log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
			}))
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tt.path, nil))

			if tt.wantLevel == "" {
				if buf.Len() != 0 {
					t.Fatalf("expected no log for %s, got %s", tt.path, buf.String())
				}
				return
			}
			var m map[string]any
			if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
				t.Fatalf("bad JSON %q: %v", buf.String(), err)
			}
			if m["level"] != tt.wantLevel || m["status"] != float64(tt.status) || m["path"] != tt.path {
				t.Errorf("got level=%v status=%v path=%v", m["level"], m["status"], m["path"])
			}
			for _, k := range []string{"method", "duration_ms", "trace_id", "service"} {
				if _, ok := m[k]; !ok {
					t.Errorf("missing field %q in %s", k, buf.String())
				}
			}
		})
	}
}
