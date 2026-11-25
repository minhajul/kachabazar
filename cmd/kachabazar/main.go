// Command kachabazar runs one of the four fake e-commerce services
// (gateway | orders | inventory | payments), selected by the SERVICE env var.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"kachabazar/internal/config"
	"kachabazar/internal/fault"
	"kachabazar/internal/httpx"
	"kachabazar/internal/logx"
	"kachabazar/internal/shop"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "kachabazar:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, warns, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}

	format := logx.JSON
	if cfg.Service == config.Inventory {
		format = logx.Text // inventory logs plain text on purpose
	}
	log := logx.New(os.Stdout, cfg.Service, cfg.LogLevel, format)
	for _, w := range warns {
		log.Warn("config warning", "detail", w)
	}

	deps := shop.Deps{
		Cfg:    cfg,
		Log:    log,
		Client: httpx.NewClient(5 * time.Second),
		Fault:  fault.New(cfg.ErrorRate, cfg.Latency, 0),
	}
	handler, err := shop.Handler(deps)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              ":" + strconv.Itoa(cfg.Port),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("service started", "port", cfg.Port, "error_rate", cfg.ErrorRate,
		"latency_ms", cfg.Latency.Milliseconds(), "log_level", cfg.LogLevel.String())

	if cfg.Service == config.Gateway && cfg.SelfLoadRPS > 0 {
		go shop.RunSelfLoad(ctx, deps, "http://127.0.0.1:"+strconv.Itoa(cfg.Port), cfg.SelfLoadRPS)
	}

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}

	log.Info("shutdown signal received, draining connections")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("graceful shutdown failed", "error", err.Error())
		return err
	}
	log.Info("service stopped")
	return nil
}
