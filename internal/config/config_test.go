package config

import (
	"log/slog"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		wantErr   bool
		wantWarns int
		check     func(t *testing.T, c Config)
	}{
		{
			name: "defaults",
			env:  map[string]string{"SERVICE": "gateway"},
			check: func(t *testing.T, c Config) {
				if c.Port != 8080 || c.ErrorRate != 0.05 || c.Latency != 200*time.Millisecond ||
					c.LogLevel != slog.LevelInfo || c.SelfLoadRPS != 5 {
					t.Errorf("bad defaults: %+v", c)
				}
				if c.OrdersURL != "http://orders.kachabazar.svc.cluster.local:8080" {
					t.Errorf("OrdersURL = %s", c.OrdersURL)
				}
			},
		},
		{
			name: "overrides",
			env: map[string]string{"SERVICE": "Payments", "PORT": "9090", "ERROR_RATE": "0.4",
				"LATENCY_MS": "0", "LOG_LEVEL": "debug", "PAYMENTS_URL": "http://localhost:1/"},
			check: func(t *testing.T, c Config) {
				if c.Service != Payments || c.Port != 9090 || c.ErrorRate != 0.4 || c.Latency != 0 ||
					c.LogLevel != slog.LevelDebug || c.PaymentsURL != "http://localhost:1" {
					t.Errorf("bad overrides: %+v", c)
				}
			},
		},
		{name: "missing service", env: map[string]string{}, wantErr: true},
		{name: "unknown service", env: map[string]string{"SERVICE": "billing"}, wantErr: true},
		{
			name:      "bad values fall back with warnings",
			env:       map[string]string{"SERVICE": "orders", "ERROR_RATE": "lots", "LOG_LEVEL": "loud", "PORT": "-1"},
			wantWarns: 3,
			check: func(t *testing.T, c Config) {
				if c.ErrorRate != 0.05 || c.LogLevel != slog.LevelInfo || c.Port != 8080 {
					t.Errorf("fallbacks not applied: %+v", c)
				}
			},
		},
		{
			name: "rates and latency out of range fall back",
			env: map[string]string{"SERVICE": "gateway", "SELF_LOAD_RPS": "2e9", "LATENCY_MS": "1e15",
				"ERROR_RATE": "NaN"},
			wantWarns: 3,
			check: func(t *testing.T, c Config) {
				if c.SelfLoadRPS != 5 || c.Latency != time.Minute || c.ErrorRate != 0.05 {
					t.Errorf("fallbacks not applied: %+v", c)
				}
			},
		},
		{
			name: "self-load off",
			env:  map[string]string{"SERVICE": "gateway", "SELF_LOAD_RPS": "0"},
			check: func(t *testing.T, c Config) {
				if c.SelfLoadRPS != 0 {
					t.Errorf("SelfLoadRPS = %v, want 0", c.SelfLoadRPS)
				}
			},
		},
		{
			name:      "self-load below minimum",
			env:       map[string]string{"SERVICE": "gateway", "SELF_LOAD_RPS": "0.0001"},
			wantWarns: 1,
		},
		{
			name:      "error rate clamped",
			env:       map[string]string{"SERVICE": "orders", "ERROR_RATE": "3"},
			wantWarns: 1,
			check: func(t *testing.T, c Config) {
				if c.ErrorRate != 1 {
					t.Errorf("ErrorRate = %v, want 1", c.ErrorRate)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, warns, err := Load(func(k string) string { return tt.env[k] })
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if len(warns) != tt.wantWarns {
				t.Errorf("warnings = %q, want %d", warns, tt.wantWarns)
			}
			if tt.check != nil && err == nil {
				tt.check(t, c)
			}
		})
	}
}
