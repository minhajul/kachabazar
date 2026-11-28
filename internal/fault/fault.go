package fault

import (
	"context"
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

const tailChance = 0.02

type Injector struct {
	rate    float64
	latency time.Duration

	mu  sync.Mutex
	rnd *rand.Rand
}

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

func (i *Injector) Rate() float64 { return i.rate }

func (i *Injector) Fail() bool { return i.Chance(i.rate) }

func (i *Injector) Chance(p float64) bool { return i.Float64() < p }

func (i *Injector) Float64() float64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.rnd.Float64()
}

func Pick[T any](i *Injector, xs []T) T { return xs[i.IntN(len(xs))] }

func (i *Injector) IntN(n int) int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.rnd.IntN(n)
}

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
