// Command ledgergate runs the API, the worker or the local webhook receiver.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"ledgergate/internal/chain"
	"ledgergate/internal/config"
	"ledgergate/internal/dashboard"
	"ledgergate/internal/httpapi"
	"ledgergate/internal/merchant"
	"ledgergate/internal/obs"
	"ledgergate/internal/payment"
	"ledgergate/internal/receiver"
	"ledgergate/internal/store"
	"ledgergate/internal/webhook"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
)

const usage = "usage: ledgergate api|worker|all|migrate|receiver|health"

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := run(ctx, os.Args[1]); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func run(ctx context.Context, command string) error {
	switch command {
	case "receiver":
		secret := os.Getenv("LG_DEMO_WEBHOOK_SECRET")
		if secret == "" {
			return errors.New("LG_DEMO_WEBHOOK_SECRET is required")
		}
		return serve(ctx, env("LG_RECEIVER_ADDR", "127.0.0.1:8081"), (&receiver.Receiver{Secret: secret}).Handler())
	case "health": // container health check, so the image needs no shell or curl
		_, port, err := net.SplitHostPort(env("LG_ADDR", "127.0.0.1:8080"))
		if err != nil {
			return err
		}
		client := http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get("http://127.0.0.1:" + port + "/readyz")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("not ready: %d", resp.StatusCode)
		}
		return nil
	case "api", "worker", "all", "migrate":
	default:
		return errors.New(usage)
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := store.Migrate(ctx, db); err != nil {
		return err
	}
	if command == "migrate" {
		return nil
	}
	shutdownTracing, err := obs.Tracing(ctx)
	if err != nil {
		return err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownTracing(c)
	}()

	payments := payment.Service{FeeBPS: cfg.FeeBPS, PendingDelay: cfg.PendingDelay, Confirmations: cfg.Confirmations,
		Chains: map[string]chain.Client{chain.RailSim: chain.Sim{DB: db, BlockTime: cfg.SimBlockTime}}}
	for rail, e := range cfg.Chains {
		client, err := chain.Dial(ctx, rail, e.RPCURL, e.Contract)
		if err != nil {
			return err
		}
		payments.Chains[rail] = client
	}
	aead, err := webhook.NewCipher(cfg.SecretKey)
	if err != nil {
		return err
	}
	hooks := webhook.Service{DB: db, Cipher: aead, AllowPrivate: cfg.AllowPrivateHooks}
	metrics := obs.NewMetrics(db)

	admin := http.NewServeMux()
	admin.Handle("GET /metrics", metrics.Handler())

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	failures := make(chan error, 2)
	start := func(fn func() error) {
		wg.Go(func() {
			if err := fn(); err != nil {
				failures <- err
				cancel()
			}
		})
	}
	start(func() error { return serve(ctx, cfg.MetricsAddr, admin) })

	if command == "api" || command == "all" {
		api := &httpapi.Server{DB: db, Merchants: merchant.Service{DB: db}, Payments: payments, Webhooks: hooks,
			Metrics: metrics, RateLimit: cfg.RateLimit, TrustProxy: cfg.TrustProxy}
		dash := dashboard.Dashboard{API: api, CookieSecure: cfg.CookieSecure,
			DemoWebhookURL: cfg.DemoWebhookURL, DemoWebhookSecret: cfg.DemoWebhookSecret}
		handler := otelhttp.NewHandler(api.Handler(dash.Handler()), "http")
		start(func() error { return serve(ctx, cfg.Addr, handler) })
	}
	if command == "worker" || command == "all" {
		dispatcher := webhook.Dispatcher{Service: hooks, Client: webhook.NewClient(cfg.AllowPrivateHooks),
			BaseDelay: cfg.WebhookBaseDelay, MaxAttempts: cfg.WebhookMaxAttempts, Observe: metrics.Webhook}
		work(ctx, &wg, db, payments, dispatcher)
	}
	wg.Wait()
	select {
	case err := <-failures:
		return err
	default:
		return nil
	}
}

// work starts the background loops. Every loop is safe to run in several processes.
func work(ctx context.Context, wg *sync.WaitGroup, db *pgxpool.Pool, payments payment.Service, dispatcher webhook.Dispatcher) {
	every := func(interval time.Duration, name string, fn func(context.Context) error) {
		wg.Go(func() {
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				c, span := otel.Tracer("worker").Start(ctx, name)
				if err := fn(c); err != nil && ctx.Err() == nil {
					span.RecordError(err)
					slog.ErrorContext(c, "worker task failed", "task", name, "error", err)
				}
				span.End()
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		})
	}
	every(5*time.Second, "heartbeat", func(ctx context.Context) error {
		_, err := db.Exec(ctx, `INSERT INTO worker_heartbeat (seen_at) VALUES (now())
			ON CONFLICT (id) DO UPDATE SET seen_at = excluded.seen_at`)
		return err
	})
	every(time.Second, "resolve_payments", func(ctx context.Context) error {
		_, err := payments.ResolveDue(ctx, db)
		return err
	})
	every(2*time.Second, "watch_chains", func(ctx context.Context) error { return payments.WatchChains(ctx, db) })
	for range 4 {
		every(500*time.Millisecond, "deliver_webhooks", func(ctx context.Context) error {
			for {
				sent, err := dispatcher.DeliverOne(ctx)
				if err != nil || !sent {
					return err
				}
			}
		})
	}
}

// serve runs an HTTP server until the context ends, then drains it.
func serve(ctx context.Context, addr string, handler http.Handler) error {
	server := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	errs := make(chan error, 1)
	go func() { errs <- server.ListenAndServe() }()
	slog.Info("listening", "addr", addr)
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(c)
	}
}
