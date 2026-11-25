package trace

import (
	"context"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestFromRequest(t *testing.T) {
	tests := []struct {
		header string
		want   string
	}{
		{"", ""},
		{"abc123", "abc123"},
		{"  4bf92f3577b34da6a3ce929d0e0e4736  ", "4bf92f3577b34da6a3ce929d0e0e4736"},
		{"with-dash_and_underscore", "with-dash_and_underscore"},
		{"has space", ""},
		{`inject"quote`, ""},
		{"newline\nx", ""},
		{strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{strings.Repeat("a", 65), ""},
	}
	for _, tt := range tests {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set(Header, tt.header)
		if got := FromRequest(r); got != tt.want {
			t.Errorf("FromRequest(%q) = %q, want %q", tt.header, got, tt.want)
		}
	}
}

func TestNewIDAndContext(t *testing.T) {
	a, b := NewID(), NewID()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a) || a == b {
		t.Fatalf("bad ids %q %q", a, b)
	}
	if FromContext(context.Background()) != "" {
		t.Error("empty context should have no trace")
	}
	if got := FromContext(WithID(context.Background(), a)); got != a {
		t.Errorf("round trip = %q, want %q", got, a)
	}
}
