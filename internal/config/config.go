// Package config reads service configuration from environment variables.
package config

import (
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"kachabazar/internal/logx"
)

// Service names accepted in SERVICE.
const (
	Gateway   = "gateway"
	Orders    = "orders"
	Inventory = "inventory"
	Payments  = "payments"
)

// Bounds for request rates (SELF_LOAD_RPS, /chaos?rps=). They keep the derived
// ticker interval between 1µs and 100s: time.NewTicker panics on intervals <= 0,
// and a huge or tiny rate would round to, or overflow into, exactly that.
const (
	MinRPS = 0.01
	MaxRPS = 1_000_000
)

// ValidRPS reports whether r is a usable positive request rate.
func ValidRPS(r float64) bool { return r >= MinRPS && r <= MaxRPS }

// Config is the fully-resolved runtime configuration.
type Config struct {
	Service      string
	Port         int
	ErrorRate    float64
	Latency      time.Duration
	LogLevel     slog.Level
	OrdersURL    string
	InventoryURL string
	PaymentsURL  string
	SelfLoadRPS  float64
}

// Load reads configuration via getenv (os.Getenv in production).
// Bad optional values fall back to defaults and are reported as warnings;
// a missing or unknown SERVICE is a hard error.
func Load(getenv func(string) string) (Config, []string, error) {
	var warns []string
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	num := func(k string, def float64) float64 {
		raw := get(k, "")
		if raw == "" {
			return def
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			warns = append(warns, fmt.Sprintf("invalid %s=%q, using %v", k, raw, def))
			return def
		}
		return v
	}

	c := Config{
		Service:      strings.ToLower(get("SERVICE", "")),
		OrdersURL:    strings.TrimRight(get("ORDERS_URL", "http://orders.kachabazar.svc.cluster.local:8080"), "/"),
		InventoryURL: strings.TrimRight(get("INVENTORY_URL", "http://inventory.kachabazar.svc.cluster.local:8080"), "/"),
		PaymentsURL:  strings.TrimRight(get("PAYMENTS_URL", "http://payments.kachabazar.svc.cluster.local:8080"), "/"),
	}
	switch c.Service {
	case Gateway, Orders, Inventory, Payments:
	default:
		return c, warns, fmt.Errorf("SERVICE must be one of gateway|orders|inventory|payments, got %q", c.Service)
	}

	c.Port = int(num("PORT", 8080))
	if c.Port <= 0 || c.Port > 65535 {
		warns = append(warns, fmt.Sprintf("invalid PORT %d, using 8080", c.Port))
		c.Port = 8080
	}
	c.ErrorRate = num("ERROR_RATE", 0.05)
	if c.ErrorRate > 1 {
		warns = append(warns, fmt.Sprintf("ERROR_RATE %v > 1, clamping to 1", c.ErrorRate))
		c.ErrorRate = 1
	}
	latMS := num("LATENCY_MS", 200)
	if latMS > 60_000 {
		warns = append(warns, fmt.Sprintf("LATENCY_MS %v > 60000, clamping to 60000", latMS))
		latMS = 60_000
	}
	c.Latency = time.Duration(latMS * float64(time.Millisecond))
	c.SelfLoadRPS = num("SELF_LOAD_RPS", 5)
	if c.SelfLoadRPS != 0 && !ValidRPS(c.SelfLoadRPS) {
		warns = append(warns, fmt.Sprintf("SELF_LOAD_RPS %v outside [%g, %d] (or 0 = off), using 5",
			c.SelfLoadRPS, MinRPS, MaxRPS))
		c.SelfLoadRPS = 5
	}

	lvl, err := logx.ParseLevel(getenv("LOG_LEVEL"))
	if err != nil {
		warns = append(warns, err.Error()+", using info")
	}
	c.LogLevel = lvl
	return c, warns, nil
}
