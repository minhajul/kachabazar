// Package trace carries a request-scoped trace ID through context and HTTP headers.
package trace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
)

// Header is the HTTP header used to propagate the trace ID between services.
const Header = "X-Trace-Id"

// maxLen bounds client-supplied IDs so a hostile header can't bloat every log line.
const maxLen = 64

type ctxKey struct{}

// NewID returns a random 128-bit ID as 32 lowercase hex characters.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error on supported platforms
	return hex.EncodeToString(b[:])
}

// WithID returns a copy of ctx carrying id.
func WithID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// FromContext returns the trace ID stored in ctx, or "".
func FromContext(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// FromRequest extracts a usable trace ID from the request header.
// It returns "" when the header is missing or not a sane token.
func FromRequest(r *http.Request) string {
	return sanitize(r.Header.Get(Header))
}

// sanitize accepts only short [A-Za-z0-9_-] tokens; anything else is treated as absent.
func sanitize(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > maxLen {
		return ""
	}
	for _, c := range id {
		ok := c == '-' || c == '_' ||
			(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !ok {
			return ""
		}
	}
	return id
}
