// Package shop implements the four kachabazar services. One binary, one image:
// SERVICE selects which routes are mounted.
package shop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"

	"kachabazar/internal/config"
	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
)

// Deps are the collaborators every service gets.
type Deps struct {
	Cfg    config.Config
	Log    *slog.Logger
	Client *http.Client
	Fault  *fault.Injector
	// Stderr receives payments' panic-style stack traces. Defaults to os.Stderr.
	Stderr io.Writer
}

// Handler builds the full HTTP handler (routes + middleware) for d.Cfg.Service.
func Handler(d Deps) (http.Handler, error) {
	if d.Stderr == nil {
		d.Stderr = os.Stderr
	}
	mux := http.NewServeMux()
	switch d.Cfg.Service {
	case config.Gateway:
		newGateway(d).routes(mux)
	case config.Orders:
		newOrders(d).routes(mux)
	case config.Inventory:
		newInventory(d).routes(mux)
	case config.Payments:
		newPayments(d).routes(mux)
	default:
		return nil, fmt.Errorf("unknown service %q", d.Cfg.Service)
	}
	return httpx.Wrap(d.Log, mux), nil
}

// Catalog: a tiny Dhaka "kacha bazar" (fresh market). Prices in BDT.
var catalog = map[string]float64{
	"sku-rice":    85,
	"sku-lentils": 140,
	"sku-hilsa":   1450,
	"sku-mango":   180,
	"sku-coffee":  650,
	"sku-tea":     320,
	"sku-chili":   60,
	"sku-onion":   95,
}

// skus is the catalog keys in a fixed order (for deterministic random picks).
var skus = []string{"sku-rice", "sku-lentils", "sku-hilsa", "sku-mango", "sku-coffee", "sku-tea", "sku-chili", "sku-onion"}

const currency = "BDT"

func roundMoney(v float64) float64 { return math.Round(v*100) / 100 }

// errNetwork marks a downstream failure below HTTP (DNS, refused, timeout).
type errNetwork struct {
	target string
	err    error
}

func (e *errNetwork) Error() string { return e.target + ": " + e.err.Error() }
func (e *errNetwork) Unwrap() error { return e.err }

// postJSON sends in as JSON to url and decodes a JSON response into out (if non-nil).
// It returns the HTTP status; err is *errNetwork when no response was received.
func postJSON(ctx context.Context, c *http.Client, target, url string, in, out any) (int, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return 0, &errNetwork{target: target, err: err}
	}
	defer resp.Body.Close()
	if out != nil {
		// Error bodies are {"error":..} which decode harmlessly into most structs.
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out)
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	}
	return resp.StatusCode, nil
}
