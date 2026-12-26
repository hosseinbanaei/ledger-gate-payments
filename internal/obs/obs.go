// Package obs provides metrics and tracing.
package obs

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type Metrics struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	latency  *prometheus.HistogramVec
	webhooks *prometheus.HistogramVec
}

func NewMetrics(db *pgxpool.Pool) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "lg_http_requests_total",
			Help: "HTTP requests."}, []string{"route", "status"}),
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "lg_http_request_duration_seconds",
			Help: "HTTP request latency."}, []string{"route"}),
		webhooks: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "lg_webhook_attempt_duration_seconds",
			Help: "Webhook delivery attempts by outcome."}, []string{"outcome"}),
	}
	m.registry.MustRegister(m.requests, m.latency, m.webhooks, &state{db},
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Request records one served request. route is the mux pattern, which keeps cardinality bounded.
func (m *Metrics) Request(route string, status int, d time.Duration) {
	m.requests.WithLabelValues(route, strconv.Itoa(status)).Inc()
	m.latency.WithLabelValues(route).Observe(d.Seconds())
}

func (m *Metrics) Webhook(outcome string, d time.Duration) {
	m.webhooks.WithLabelValues(outcome).Observe(d.Seconds())
}

var (
	dbUp       = prometheus.NewDesc("lg_db_up", "Whether the database answers.", nil, nil)
	dbConns    = prometheus.NewDesc("lg_db_connections", "Pool connections.", []string{"state"}, nil)
	payments   = prometheus.NewDesc("lg_payments", "Payments by status and rail.", []string{"status", "rail"}, nil)
	deliveries = prometheus.NewDesc("lg_webhook_deliveries", "Deliveries by status.", []string{"status"}, nil)
	heartbeat  = prometheus.NewDesc("lg_worker_heartbeat_age_seconds", "Time since the worker last ran.", nil, nil)
)

// state reads business metrics from the database, so they cover every process.
type state struct{ db *pgxpool.Pool }

func (s *state) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{dbUp, dbConns, payments, deliveries, heartbeat} {
		ch <- d
	}
}

func (s *state) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stat := s.db.Stat()
	ch <- prometheus.MustNewConstMetric(dbConns, prometheus.GaugeValue, float64(stat.AcquiredConns()), "acquired")
	ch <- prometheus.MustNewConstMetric(dbConns, prometheus.GaugeValue, float64(stat.IdleConns()), "idle")
	up := 1.0
	if s.db.Ping(ctx) != nil {
		up = 0
	}
	ch <- prometheus.MustNewConstMetric(dbUp, prometheus.GaugeValue, up)
	if up == 0 {
		return
	}
	var age float64
	if s.db.QueryRow(ctx, `SELECT extract(epoch FROM now() - seen_at)::float8 FROM worker_heartbeat`).Scan(&age) == nil {
		ch <- prometheus.MustNewConstMetric(heartbeat, prometheus.GaugeValue, age)
	}
	var a, b string
	var n float64
	// shortcut: full counts on every scrape; maintain counters when the tables grow large.
	rows, err := s.db.Query(ctx, `SELECT status, rail, count(*)::float8 FROM payments GROUP BY 1, 2`)
	if err == nil {
		for rows.Next() {
			if rows.Scan(&a, &b, &n) == nil {
				ch <- prometheus.MustNewConstMetric(payments, prometheus.GaugeValue, n, a, b)
			}
		}
		rows.Close()
	}
	rows, err = s.db.Query(ctx, `SELECT status, count(*)::float8 FROM webhook_deliveries GROUP BY 1`)
	if err == nil {
		for rows.Next() {
			if rows.Scan(&a, &n) == nil {
				ch <- prometheus.MustNewConstMetric(deliveries, prometheus.GaugeValue, n, a)
			}
		}
		rows.Close()
	}
}

// Tracing exports spans over OTLP/HTTP when an endpoint is configured.
func Tracing(ctx context.Context) (shutdown func(context.Context) error, err error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return func(context.Context) error { return nil }, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter))
	otel.SetTracerProvider(provider)
	return provider.Shutdown, nil
}
