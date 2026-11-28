package shop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"

	"kachabazar/internal/config"
	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
	"kachabazar/internal/logx"
	"kachabazar/internal/trace"
)

type Deps struct {
	Cfg    config.Config
	Log    *slog.Logger
	Client *http.Client
	Fault  *fault.Injector

	Stderr io.Writer
}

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

var skus = slices.Sorted(maps.Keys(catalog))

const currency = "BDT"

func roundMoney(v float64) float64 { return math.Round(v*100) / 100 }

func LogFormat(service string) logx.Format {
	if service == config.Inventory {
		return logx.Text
	}
	return logx.JSON
}

func newID(prefix string) string { return prefix + trace.NewID()[:12] }

func postJSON(ctx context.Context, c *http.Client, url string, in, out any) (int, error) {
	return postJSONKeyed(ctx, c, url, "", in, out)
}

func postJSONKeyed(ctx context.Context, c *http.Client, url, key string, in, out any) (int, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set(idempotencyHeader, key)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(io.LimitReader(resp.Body, httpx.MaxBodyBytes)).Decode(out)
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, httpx.MaxBodyBytes))
	}
	return resp.StatusCode, nil
}
