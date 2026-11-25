// Package fault injects random failures and latency, driven by ERROR_RATE and LATENCY_MS.
package fault

import (
	"context"
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

// tailChance is the probability that a call gets "tail" latency (3–5× the base).
const tailChance = 0.02

// Injector is safe for concurrent use.
type Injector struct {
	rate    float64
	latency time.Duration

	mu  sync.Mutex
	rnd *rand.Rand
}

// New returns an Injector. rate is clamped to [0, 1]; latency < 0 is treated as 0.
// A zero seed picks a random one; a fixed seed makes tests deterministic.
func New(rate float64, latency time.Duration, seed uint64) *Injector {
	if seed == 0 {
		seed = rand.Uint64()
	}
	return &Injector{
		rate:    clampRate(rate),
		latency: max(latency, 0),
		rnd:     rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
	}
}

// clampRate keeps a probability inside [0, 1].
func clampRate(r float64) float64 {
	switch {
	case math.IsNaN(r) || r < 0:
		return 0
	case r > 1:
		return 1
	default:
		return r
	}
}

// Rate returns the configured error rate.
func (i *Injector) Rate() float64 { return i.rate }

// Fail reports whether this operation should fail, with probability Rate().
func (i *Injector) Fail() bool { return i.Chance(i.rate) }

// Chance reports true with probability p (p <= 0 never, p >= 1 always).
func (i *Injector) Chance(p float64) bool { return i.Float64() < p }

// Float64 returns a pseudo-random number in [0, 1).
func (i *Injector) Float64() float64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.rnd.Float64()
}

// Pick returns a random element of xs (which must be non-empty).
// A function rather than a method: Go methods cannot have type parameters.
func Pick[T any](i *Injector, xs []T) T { return xs[i.IntN(len(xs))] }

// IntN returns a pseudo-random number in [0, n). n must be > 0.
func (i *Injector) IntN(n int) int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.rnd.IntN(n)
}

// Latency draws a simulated processing time: uniform in [L/4, L], with an
// occasional slow outlier of 3–5×L so latency graphs have a visible tail.
func (i *Injector) Latency() time.Duration {
	if i.latency <= 0 {
		return 0
	}
	l := float64(i.latency)
	if i.Float64() < tailChance {
		return time.Duration(l * (3 + 2*i.Float64()))
	}
	return time.Duration(l/4 + 0.75*l*i.Float64())
}

// Sleep waits for Latency() or until ctx is done, and returns the time it waited.
func (i *Injector) Sleep(ctx context.Context) time.Duration {
	d := i.Latency()
	if d <= 0 {
		return 0
	}
	start := time.Now()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
	return time.Since(start)
}
