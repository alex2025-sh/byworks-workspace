// Command mock-external runs the in-memory ITSM and VIP OPS stand-ins from
// package mockext, for local and test environments only.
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

	"bywork.internal/plugins/request-gift/internal/devstub"
	"bywork.internal/plugins/request-gift/internal/mockext"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("mock-external stopped", "err", err)
		os.Exit(1)
	}
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func duration(k string) (time.Duration, error) {
	v := os.Getenv(k)
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return d, nil
}

func run(log *slog.Logger) error {
	auto, err := duration("MOCK_ITSM_AUTO_APPROVE")
	if err != nil {
		return err
	}
	delay, err := duration("MOCK_VIPOPS_CALLBACK_DELAY")
	if err != nil {
		return err
	}
	pending := 0
	if v := os.Getenv("MOCK_VIPOPS_PENDING_QUERIES"); v != "" {
		if pending, err = strconv.Atoi(v); err != nil || pending < 0 {
			return errors.New("MOCK_VIPOPS_PENDING_QUERIES must be a non-negative integer")
		}
	}
	m := mockext.New(mockext.Config{
		ITSMToken:           env("ITSM_API_TOKEN", "test-itsm-api"),
		VIPOpsToken:         env("VIPOPS_API_TOKEN", "test-vipops-api"),
		PluginURL:           env("PLUGIN_BASE_URL", "http://127.0.0.1:8080"),
		ITSMCallbackToken:   env("ITSM_CALLBACK_TOKEN", "test-itsm-callback"),
		VIPOpsCallbackToken: env("VIPOPS_CALLBACK_TOKEN", "test-vipops-callback"),
		AutoApprove:         auto,
		PendingQueries:      pending,
		CallbackDelay:       delay,
		Schema:              devstub.Schema,
		Log:                 log,
	})
	defer m.Close()

	srv := &http.Server{
		Addr:              env("MOCK_LISTEN_ADDR", ":9090"),
		Handler:           m.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("mock-external listening", "addr", srv.Addr, "auto_approve", auto.String(), "pending_queries", pending, "callback_delay", delay.String())
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shut)
}
