// Package httpx holds the HTTP plumbing shared by all services: trace + access-log
// middleware, a trace-forwarding client, and small JSON helpers.
package httpx

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"runtime/debug"
	"time"

	"kachabazar/internal/logx"
	"kachabazar/internal/trace"
)

// HealthPath is served by every service and never access-logged.
const HealthPath = "/healthz"

// Wrap returns the outer handler for a service:
//   - GET /healthz answers "ok" without logging;
//   - every other request gets a trace ID (from X-Trace-Id, or a new one),
//     echoes it back in the response, is protected against panics,
//     and produces one access-log line whose level follows the status code.
func Wrap(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == HealthPath {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("ok\n"))
			return
		}

		id := trace.FromRequest(r)
		if id == "" {
			id = trace.NewID()
		}
		ctx := trace.WithID(r.Context(), id)
		r = r.WithContext(ctx)
		w.Header().Set(trace.Header, id)

		rec := &statusRecorder{ResponseWriter: w}
		start := time.Now()
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				log.ErrorContext(ctx, "handler panic",
					"panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				if !rec.wroteHeader {
					http.Error(rec, "internal error", http.StatusInternalServerError)
				}
			}
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			log.LogAttrs(ctx, logx.LevelForStatus(status), "http request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", status),
				slog.Int64("duration_ms", Millis(time.Since(start))),
				slog.Int("bytes", rec.bytes),
				slog.String("remote_ip", remoteIP(r)),
				slog.String("user_agent", r.UserAgent()),
			)
		}()
		next.ServeHTTP(rec, r)
	})
}

// Millis converts d to whole milliseconds (rounded).
//
// Always an integer on purpose: a float field would serialise 12.0 as 12, and
// log stores that infer column types (OpenObserve, Elasticsearch, ...) then see
// the same field as both int and float.
func Millis(d time.Duration) int64 {
	return int64(math.Round(float64(d) / float64(time.Millisecond)))
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status, s.wroteHeader = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// NewClient returns the shared outgoing client. It applies conservative timeouts
// and copies the trace ID from each request's context into X-Trace-Id.
func NewClient(timeout time.Duration) *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialContext = (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	base.TLSHandshakeTimeout = 3 * time.Second
	base.ResponseHeaderTimeout = timeout
	base.IdleConnTimeout = 60 * time.Second
	base.MaxIdleConnsPerHost = 32
	return &http.Client{Timeout: timeout, Transport: &TraceTransport{Base: base}}
}

// TraceTransport forwards the context trace ID on every outgoing request.
type TraceTransport struct{ Base http.RoundTripper }

func (t *TraceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if id := trace.FromContext(r.Context()); id != "" && r.Header.Get(trace.Header) != id {
		r = r.Clone(r.Context()) // RoundTrippers must not mutate the caller's request
		r.Header.Set(trace.Header, id)
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// WriteJSON writes v as a JSON response with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Error writes {"error": code, "message": msg}.
func Error(w http.ResponseWriter, status int, code, msg string) {
	WriteJSON(w, status, map[string]string{"error": code, "message": msg})
}

// DecodeJSON decodes a small JSON request body into v.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(v)
}
