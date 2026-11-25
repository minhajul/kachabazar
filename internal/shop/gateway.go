package shop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kachabazar/internal/config"
	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
	"kachabazar/internal/trace"
)

// MaxChaosLines caps POST /chaos?n=...
const MaxChaosLines = 1_000_000

// maxConcurrentBursts bounds how many /chaos bursts one gateway pod runs at once,
// so a loop of POSTs cannot pile up goroutines and fill the node's disk.
const maxConcurrentBursts = 2

// maxUserID: users 1..maxUserID exist; higher IDs return 404.
const maxUserID = 1000

type gateway struct {
	Deps
	bursts chan struct{} // semaphore: one slot per running chaos burst
}

func newGateway(d Deps) *gateway {
	return &gateway{Deps: d, bursts: make(chan struct{}, maxConcurrentBursts)}
}

func (g *gateway) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/orders", g.createOrder)
	mux.HandleFunc("GET /api/users/{id}", g.getUser)
	mux.HandleFunc("POST /chaos", g.chaos)
}

// createOrder proxies the request body to the orders service.
func (g *gateway) createOrder(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	target := g.Cfg.OrdersURL + "/orders"
	g.Log.DebugContext(ctx, "proxying request", "target", "orders", "url", target)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, http.MaxBytesReader(w, r.Body, httpx.MaxBodyBytes))
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.Client.Do(req)
	if err != nil {
		g.Log.ErrorContext(ctx, "upstream unavailable", "target", "orders", "url", target, "error", err.Error())
		httpx.Error(w, http.StatusBadGateway, "upstream_unavailable", "orders service unreachable")
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 1<<20))
}

var firstNames = []string{"Rahim", "Karim", "Fatema", "Nusrat", "Tanvir", "Ayesha", "Sabbir", "Mitu", "Arif", "Shirin"}
var tiers = []string{"bronze", "silver", "gold"}

// getUser is served locally: fake cache lookup, occasional expired tokens.
func (g *gateway) getUser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	raw := r.PathValue("id")
	id, err := strconv.Atoi(raw)
	if err != nil {
		g.Log.WarnContext(ctx, "invalid user id", "user_id_raw", raw)
		httpx.Error(w, http.StatusBadRequest, "invalid_user_id", "user id must be numeric")
		return
	}

	if g.Fault.Fail() {
		g.Log.WarnContext(ctx, "token expired", "user_id", id, "reason", "token_expired",
			"token_age_s", 3600+g.Fault.IntN(7200))
		httpx.Error(w, http.StatusUnauthorized, "token_expired", "session token expired, please log in again")
		return
	}

	g.Fault.Sleep(ctx)
	hit := g.Fault.Chance(0.7)
	g.Log.DebugContext(ctx, "cache lookup", "cache", "users", "key", "user:"+raw, "hit", hit)

	if id <= 0 || id > maxUserID {
		httpx.Error(w, http.StatusNotFound, "user_not_found", "no such user")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"id":   id,
		"name": firstNames[id%len(firstNames)],
		"tier": tiers[id%len(tiers)],
	})
}

// chaos emits n log lines in the background as fast as possible (or at ?rps=).
// Every line carries burst_id and seq so you can count them downstream.
func (g *gateway) chaos(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	n := 10_000
	if raw := r.URL.Query().Get("n"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			httpx.Error(w, http.StatusBadRequest, "invalid_n", "n must be a positive integer")
			return
		}
		n = v
	}
	if n > MaxChaosLines {
		g.Log.WarnContext(ctx, "chaos burst capped", "requested", n, "cap", MaxChaosLines)
		n = MaxChaosLines
	}
	var rps float64 // 0 = as fast as possible
	if raw := r.URL.Query().Get("rps"); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || !config.ValidRPS(v) {
			httpx.Error(w, http.StatusBadRequest, "invalid_rps",
				fmt.Sprintf("rps must be a number between %g and %d", config.MinRPS, config.MaxRPS))
			return
		}
		rps = v
	}

	select {
	case g.bursts <- struct{}{}:
	default:
		g.Log.WarnContext(ctx, "chaos burst rejected", "reason", "too_many_bursts", "limit", maxConcurrentBursts)
		httpx.Error(w, http.StatusTooManyRequests, "too_many_bursts",
			fmt.Sprintf("at most %d bursts may run at once; retry when one finishes", maxConcurrentBursts))
		return
	}

	burstID := "burst-" + trace.NewID()[:12]
	g.Log.InfoContext(ctx, "chaos burst started", "burst_id", burstID, "lines", n, "rps", rps)
	// Detach from the request so the burst outlives it, but keep the trace ID.
	go g.emitBurst(trace.WithID(context.Background(), trace.FromContext(ctx)), burstID, n, rps)
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{"burst_id": burstID, "lines": n})
}

// emitBurst writes the burst and frees its slot in g.bursts. rps must be 0 or
// config.ValidRPS (so the ticker interval is always positive).
func (g *gateway) emitBurst(ctx context.Context, burstID string, n int, rps float64) {
	defer func() { <-g.bursts }()
	start := time.Now()
	var tick *time.Ticker
	if rps > 0 {
		tick = time.NewTicker(time.Duration(float64(time.Second) / rps))
		defer tick.Stop()
	}
	for seq := 1; seq <= n; seq++ {
		if tick != nil {
			<-tick.C
		}
		attrs := []slog.Attr{
			slog.String("burst_id", burstID), slog.Int("seq", seq), slog.Int("of", n),
			slog.String("sku", fault.Pick(g.Fault, skus)), slog.Int("user_id", 1+g.Fault.IntN(maxUserID)),
		}
		// Only INFO/WARN/ERROR so LOG_LEVEL=info never drops burst lines.
		switch p := g.Fault.Float64(); {
		case p < 0.05:
			g.Log.LogAttrs(ctx, slog.LevelError, "chaos event: simulated failure", attrs...)
		case p < 0.20:
			g.Log.LogAttrs(ctx, slog.LevelWarn, "chaos event: degraded", attrs...)
		default:
			g.Log.LogAttrs(ctx, slog.LevelInfo, "chaos event", attrs...)
		}
	}
	g.Log.InfoContext(ctx, "chaos burst finished", "burst_id", burstID, "lines", n,
		"duration_ms", httpx.Millis(time.Since(start)))
}

// --- self-load traffic generator -------------------------------------------

// loadAction is one kind of synthetic request.
type loadAction struct {
	name   string
	weight int
	build  func(f *fault.Injector) (method, path, body string)
}

var loadMix = []loadAction{
	{"order", 55, func(f *fault.Injector) (string, string, string) {
		return http.MethodPost, "/api/orders", fmt.Sprintf(`{"user_id":%d,"sku":%q,"qty":%d}`,
			1+f.IntN(maxUserID), fault.Pick(f, skus), 1+f.IntN(5))
	}},
	{"bad_order", 5, func(f *fault.Injector) (string, string, string) {
		if f.Chance(0.5) {
			return http.MethodPost, "/api/orders", `{"user_id":7,"sku":"sku-durian","qty":1}`
		}
		return http.MethodPost, "/api/orders", `{"user_id":7,"sku":"sku-rice","qty":0}`
	}},
	{"user", 33, func(f *fault.Injector) (string, string, string) {
		return http.MethodGet, fmt.Sprintf("/api/users/%d", 1+f.IntN(maxUserID)), ""
	}},
	{"missing_user", 5, func(f *fault.Injector) (string, string, string) {
		return http.MethodGet, fmt.Sprintf("/api/users/%d", maxUserID+1+f.IntN(5000)), ""
	}},
	{"not_found", 2, func(*fault.Injector) (string, string, string) {
		return http.MethodGet, "/api/cart", ""
	}},
}

// pickWeighted returns the action whose cumulative weight covers roll (0 <= roll < total).
func pickWeighted(mix []loadAction, roll int) loadAction {
	for _, a := range mix {
		if roll < a.weight {
			return a
		}
		roll -= a.weight
	}
	return mix[len(mix)-1]
}

func totalWeight(mix []loadAction) int {
	t := 0
	for _, a := range mix {
		t += a.weight
	}
	return t
}

// RunSelfLoad sends rps requests per second (config.ValidRPS) to baseURL
// (normally this gateway's own port) until ctx is cancelled. Requests carry no X-Trace-Id, so
// the gateway mints a new trace for each one, exactly like external traffic.
func RunSelfLoad(ctx context.Context, d Deps, baseURL string, rps float64) {
	total := totalWeight(loadMix)
	sem := make(chan struct{}, 32)
	tick := time.NewTicker(time.Duration(float64(time.Second) / rps))
	defer tick.Stop()
	d.Log.Info("self-load started", "rps", rps, "target", baseURL)

	var dropped int64
	for {
		select {
		case <-ctx.Done():
			d.Log.Info("self-load stopped", "dropped", dropped)
			return
		case <-tick.C:
		}
		select {
		case sem <- struct{}{}:
		default:
			dropped++
			continue
		}
		a := pickWeighted(loadMix, d.Fault.IntN(total))
		method, path, body := a.build(d.Fault)
		go func() {
			defer func() { <-sem }()
			var rd io.Reader
			if body != "" {
				rd = strings.NewReader(body)
			}
			req, err := http.NewRequestWithContext(ctx, method, baseURL+path, rd)
			if err != nil {
				return
			}
			req.Header.Set("User-Agent", "kachabazar-selfload/1.0")
			if body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := d.Client.Do(req)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					d.Log.Warn("self-load request failed", "action", a.name, "error", err.Error())
				}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}()
	}
}
