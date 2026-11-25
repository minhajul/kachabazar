package fault

import (
	"math"
	"testing"
	"time"
)

func TestErrorRate(t *testing.T) {
	const n = 200_000
	tests := []struct {
		name     string
		rate     float64
		wantRate float64 // after clamping
		tol      float64
	}{
		{"zero never fails", 0, 0, 0},
		{"one always fails", 1, 1, 0},
		{"default 5%", 0.05, 0.05, 0.005},
		{"quarter", 0.25, 0.25, 0.01},
		{"negative clamps to 0", -0.3, 0, 0},
		{"above one clamps to 1", 7, 1, 0},
		{"NaN clamps to 0", math.NaN(), 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inj := New(tt.rate, 0, 42)
			if inj.Rate() != tt.wantRate {
				t.Fatalf("Rate() = %v, want %v", inj.Rate(), tt.wantRate)
			}
			fails := 0
			for range n {
				if inj.Fail() {
					fails++
				}
			}
			got := float64(fails) / n
			if math.Abs(got-tt.wantRate) > tt.tol {
				t.Errorf("observed failure rate %.4f, want %.4f ± %.4f", got, tt.wantRate, tt.tol)
			}
		})
	}
}

func TestLatencyBounds(t *testing.T) {
	tests := []struct {
		base     time.Duration
		min, max time.Duration
	}{
		{0, 0, 0},
		{-5 * time.Millisecond, 0, 0},
		{200 * time.Millisecond, 50 * time.Millisecond, 1000 * time.Millisecond},
	}
	for _, tt := range tests {
		inj := New(0, tt.base, 7)
		for range 5000 {
			if d := inj.Latency(); d < tt.min || d > tt.max {
				t.Fatalf("base %v: latency %v outside [%v, %v]", tt.base, d, tt.min, tt.max)
			}
		}
	}
}
