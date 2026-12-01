package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	VectorDataServiceMetricsBindAddressEnv = "VECTOR_DATA_SERVICE_METRICS_BIND_ADDRESS"
	DefaultMetricsBindAddress              = ":9090"
	metricsDisabled                        = "0"

	// unmatchedRoute labels requests no route matched (404 and 405 from the mux), so clients probing random
	// paths on the public data port cannot create new series.
	unmatchedRoute = "unmatched"
)

// httpMetrics instruments the data port. It owns a dedicated registry so the metrics listener exposes exactly
// this service's metrics and nothing registered globally by dependencies.
type httpMetrics struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	inFlight prometheus.Gauge
}

func newHTTPMetrics() *httpMetrics {
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	factory := promauto.With(registry)

	return &httpMetrics{
		registry: registry,
		requests: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "vector_data_service_http_requests_total",
			Help: "HTTP requests served on the data port, by method, route and status code.",
		}, []string{"method", "route", "code"}),
		duration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "vector_data_service_http_request_duration_seconds",
			Help:    "Latency of HTTP requests served on the data port, by method and route.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method", "route"}),
		inFlight: factory.NewGauge(prometheus.GaugeOpts{
			Name: "vector_data_service_http_requests_in_flight",
			Help: "HTTP requests currently being served on the data port.",
		}),
	}
}

// routeHolder carries the matched route from the mux back out to the instrumentation, which reads its labels
// from the request context after the handler returned.
type routeHolder struct{ route string }

type routeHolderKey struct{}

// instrument wraps mux with request, latency and in-flight metrics. promhttp normalises the method and status
// code. The route label is the pattern the mux matched, never the raw path, which keeps label values bounded.
func (m *httpMetrics) instrument(mux *http.ServeMux) http.Handler {
	routeLabel := promhttp.WithLabelFromCtx("route", func(ctx context.Context) string {
		if holder, ok := ctx.Value(routeHolderKey{}).(*routeHolder); ok && holder.route != "" {
			return holder.route
		}
		return unmatchedRoute
	})

	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)
		// ServeMux stores the matched pattern on the request it dispatched, e.g. "POST /ofrep/v1/evaluate/flags/{key}".
		if holder, ok := r.Context().Value(routeHolderKey{}).(*routeHolder); ok {
			holder.route = patternPath(r.Pattern)
		}
	})

	instrumented := promhttp.InstrumentHandlerInFlight(m.inFlight,
		promhttp.InstrumentHandlerDuration(m.duration,
			promhttp.InstrumentHandlerCounter(m.requests, dispatch, routeLabel),
			routeLabel,
		),
	)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), routeHolderKey{}, &routeHolder{})
		instrumented.ServeHTTP(w, r.WithContext(ctx))
	})
}

// patternPath drops the method from a ServeMux pattern, so "GET /healthz" becomes "/healthz".
func patternPath(pattern string) string {
	if _, path, found := strings.Cut(pattern, " "); found {
		return path
	}
	return pattern
}

// StartMetrics serves /metrics on its own listener, so the metrics are never reachable through the
// client-facing data port.
func (v *VectorDataService) StartMetrics(addr string, errChan chan<- error) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(v.metrics.registry, promhttp.HandlerOpts{}))
	server := &http.Server{Addr: addr, Handler: mux}

	go func() {
		slog.Info("starting metrics server", "addr", addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errChan <- fmt.Errorf("metrics server failed: %w", err)
		}
	}()

	return server
}
