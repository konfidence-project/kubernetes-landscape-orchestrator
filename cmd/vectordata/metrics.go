package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	VectorDataServiceMetricsBindAddressEnv = "VECTOR_DATA_SERVICE_METRICS_BIND_ADDRESS"
	DefaultMetricsBindAddress              = ":9090"
	metricsDisabled                        = "0"
	unmatchedRouteLabel                    = "unmatched"
	otherMethodLabel                       = "other"
)

// httpMetrics holds the instruments of one service instance. They live in a
// dedicated registry so nothing leaks into the process-global default.
type httpMetrics struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	inFlight prometheus.Gauge
}

func newHTTPMetrics() *httpMetrics {
	m := &httpMetrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "vector_data_service_http_requests_total",
			Help: "Total number of HTTP requests by method, matched route and status code.",
		}, []string{"method", "route", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "vector_data_service_http_request_duration_seconds",
			Help:    "HTTP request latency by method and matched route.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method", "route"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "vector_data_service_http_requests_in_flight",
			Help: "Number of HTTP requests currently being served.",
		}),
	}
	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests, m.duration, m.inFlight,
	)
	return m
}

// instrument wraps a mux. The route label comes from the pattern the mux
// matched, never the raw path, to keep label cardinality bounded.
func (m *httpMetrics) instrument(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.inFlight.Inc()
		defer m.inFlight.Dec()

		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		mux.ServeHTTP(rec, r)

		route := routeLabel(mux, r)
		m.requests.WithLabelValues(methodLabel(r.Method), route, fmt.Sprint(rec.status)).Inc()
		m.duration.WithLabelValues(methodLabel(r.Method), route).Observe(time.Since(start).Seconds())
	})
}

// methodLabel bounds the method label: net/http accepts any RFC 7230 token as
// a method, so a client could otherwise mint unlimited series.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	}
	return otherMethodLabel
}

// routeLabel returns the path part of the matched pattern ("GET /x" -> "/x").
func routeLabel(mux *http.ServeMux, r *http.Request) string {
	_, pattern := mux.Handler(r)
	if pattern == "" {
		return unmatchedRouteLabel
	}
	if _, path, ok := strings.Cut(pattern, " "); ok {
		return path
	}
	return pattern
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (v *VectorDataService) metricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(v.metrics.registry, promhttp.HandlerOpts{}))
	return mux
}

// StartMetrics serves /metrics on its own listener so it is never reachable
// through the client-facing data port. "0" disables it and returns nil.
func (v *VectorDataService) StartMetrics(addr string, errChan chan error) *http.Server {
	if addr == metricsDisabled {
		slog.Info("metrics listener disabled")
		return nil
	}
	server := &http.Server{Addr: addr, Handler: v.metricsHandler()}
	go func() {
		slog.Info(fmt.Sprintf("starting metrics server on %s", addr))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errChan <- fmt.Errorf("metrics server failed: %w", err)
		}
	}()
	return server
}

// resolveMetricsBindAddress lets a non-empty environment value override the
// flag, matching how the data port is resolved.
func resolveMetricsBindAddress(flagValue string, getenv func(string) string) string {
	if env := getenv(VectorDataServiceMetricsBindAddressEnv); env != "" {
		return env
	}
	return flagValue
}

// shutdownServers shuts all servers down, skipping nil (disabled) ones.
func shutdownServers(ctx context.Context, servers ...*http.Server) error {
	var errs []error
	for _, s := range servers {
		if s == nil {
			continue
		}
		if err := s.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
