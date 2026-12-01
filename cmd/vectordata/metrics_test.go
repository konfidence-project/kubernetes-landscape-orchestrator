package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// Contract encoded by this file (the implementation must provide exactly these):
//
//	const VectorDataServiceMetricsBindAddressEnv = "VECTOR_DATA_SERVICE_METRICS_BIND_ADDRESS"
//	const DefaultMetricsBindAddress = ":9090"
//	func resolveMetricsBindAddress(flagValue string, getenv func(string) string) string
//	func (v *VectorDataService) metricsHandler() http.Handler
//	func (v *VectorDataService) StartMetrics(addr string, errChan chan error) *http.Server
//	func shutdownServers(ctx context.Context, servers ...*http.Server) error
//
// The metrics listener address "0" disables it. Every VectorDataService owns a
// dedicated registry, so v.routes() is instrumented and v.metricsHandler()
// exposes what v.routes() recorded. The route label is the path part of the
// matched ServeMux pattern, or "unmatched" when no pattern matched.

const (
	requestsTotalMetric    = "vector_data_service_http_requests_total"
	requestDurationMetric  = "vector_data_service_http_request_duration_seconds"
	requestsInFlightMetric = "vector_data_service_http_requests_in_flight"
	metricsPath            = "/metrics"
	codeLabel              = "code"
	methodKey              = "method"
	routeKey               = "route"
	unmatchedRoute         = "unmatched"
	singleFlagRoute        = "/ofrep/v1/evaluate/flags/{key}"
)

func scrape(handler http.Handler) map[string]*dto.MetricFamily {
	GinkgoHelper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, metricsPath, nil))
	Expect(recorder.Code).To(Equal(http.StatusOK))

	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(recorder.Body)
	Expect(err).NotTo(HaveOccurred())
	return families
}

func labelsOf(m *dto.Metric) map[string]string {
	labels := make(map[string]string, len(m.GetLabel()))
	for _, pair := range m.GetLabel() {
		labels[pair.GetName()] = pair.GetValue()
	}
	return labels
}

func findMetric(family *dto.MetricFamily, want map[string]string) *dto.Metric {
	for _, m := range family.GetMetric() {
		labels := labelsOf(m)
		matched := true
		for k, v := range want {
			if labels[k] != v {
				matched = false
				break
			}
		}
		if matched {
			return m
		}
	}
	return nil
}

func freeLocalAddr() string {
	GinkgoHelper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	addr := l.Addr().String()
	Expect(l.Close()).To(Succeed())
	return addr
}

func serve(handler http.Handler, method, target, body string) int {
	GinkgoHelper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		request.Header.Set(ContentTypeHeader, ApplicationJson)
	}
	handler.ServeHTTP(recorder, request)
	return recorder.Code
}

var _ = Describe("Vector Data Service metrics configuration", func() {
	It("defaults the metrics bind address to :9090", func() {
		Expect(DefaultMetricsBindAddress).To(Equal(":9090"))
		Expect(VectorDataServiceMetricsBindAddressEnv).To(Equal("VECTOR_DATA_SERVICE_METRICS_BIND_ADDRESS"))
	})

	DescribeTable("resolves the bind address from flag and environment, environment winning like the data port",
		func(flagValue string, env map[string]string, expected string) {
			getenv := func(key string) string { return env[key] }
			Expect(resolveMetricsBindAddress(flagValue, getenv)).To(Equal(expected))
		},
		Entry("flag default, no env", ":9090", map[string]string{}, ":9090"),
		Entry("flag disables, no env", "0", map[string]string{}, "0"),
		Entry("env overrides flag", ":9090", map[string]string{VectorDataServiceMetricsBindAddressEnv: ":9191"}, ":9191"),
		Entry("env disables", ":9090", map[string]string{VectorDataServiceMetricsBindAddressEnv: "0"}, "0"),
		Entry("empty env keeps flag", ":9292", map[string]string{VectorDataServiceMetricsBindAddressEnv: ""}, ":9292"),
	)
})

var _ = Describe("Vector Data Service HTTP metrics", func() {
	var service *VectorDataService

	BeforeEach(func() {
		service = NewVectorDataService(fake.NewSimpleClientset(), &InMemoryCache{store: make(map[string]string)}, corev1.NamespaceDefault, Port, nil)
	})

	It("does not expose /metrics on the public handler", func() {
		Expect(serve(service.routes(), http.MethodGet, metricsPath, "")).To(Equal(http.StatusNotFound))
	})

	It("counts requests by method, route and code", func() {
		Expect(serve(service.routes(), http.MethodGet, "/healthz", "")).To(Equal(http.StatusOK))
		Expect(serve(service.routes(), http.MethodGet, "/healthz", "")).To(Equal(http.StatusOK))

		families := scrape(service.metricsHandler())
		Expect(families).To(HaveKey(requestsTotalMetric))
		family := families[requestsTotalMetric]
		Expect(family.GetType()).To(Equal(dto.MetricType_COUNTER))

		m := findMetric(family, map[string]string{methodKey: http.MethodGet, routeKey: "/healthz", codeLabel: "200"})
		Expect(m).NotTo(BeNil())
		Expect(labelsOf(m)).To(HaveLen(3))
		Expect(m.GetCounter().GetValue()).To(Equal(2.0))
	})

	It("observes request duration by method and route", func() {
		Expect(serve(service.routes(), http.MethodGet, "/healthz", "")).To(Equal(http.StatusOK))

		families := scrape(service.metricsHandler())
		Expect(families).To(HaveKey(requestDurationMetric))
		family := families[requestDurationMetric]
		Expect(family.GetType()).To(Equal(dto.MetricType_HISTOGRAM))

		m := findMetric(family, map[string]string{methodKey: http.MethodGet, routeKey: "/healthz"})
		Expect(m).NotTo(BeNil())
		Expect(labelsOf(m)).To(HaveLen(2))
		Expect(m.GetHistogram().GetSampleCount()).To(Equal(uint64(1)))
	})

	It("labels a parameterised route with its pattern, never the raw path", func() {
		body := `{"context":{"targetingKey":"vector-without-configmap"}}`
		Expect(serve(service.routes(), http.MethodPost, SingleFlagEndpoint+"raw-flag-key-4711", body)).To(Equal(http.StatusNotFound))

		families := scrape(service.metricsHandler())
		Expect(families).To(HaveKey(requestsTotalMetric))
		Expect(findMetric(families[requestsTotalMetric], map[string]string{methodKey: "POST", routeKey: singleFlagRoute, codeLabel: "404"})).NotTo(BeNil())
		Expect(findMetric(families[requestDurationMetric], map[string]string{methodKey: "POST", routeKey: singleFlagRoute})).NotTo(BeNil())

		for _, name := range []string{requestsTotalMetric, requestDurationMetric} {
			for _, m := range families[name].GetMetric() {
				Expect(labelsOf(m)[routeKey]).NotTo(ContainSubstring("raw-flag-key-4711"))
			}
		}
	})

	It("maps an unknown path to the unmatched placeholder", func() {
		Expect(serve(service.routes(), http.MethodGet, "/does/not/exist/abc123", "")).To(Equal(http.StatusNotFound))

		families := scrape(service.metricsHandler())
		Expect(families).To(HaveKey(requestsTotalMetric))
		Expect(findMetric(families[requestsTotalMetric], map[string]string{methodKey: http.MethodGet, routeKey: unmatchedRoute, codeLabel: "404"})).NotTo(BeNil())

		for _, m := range families[requestsTotalMetric].GetMetric() {
			Expect(labelsOf(m)[routeKey]).NotTo(ContainSubstring("abc123"))
		}
	})

	It("collapses non-standard methods into one label value", func() {
		for i := 0; i < 20; i++ {
			serve(service.routes(), fmt.Sprintf("X%d", i), "/healthz", "")
		}

		families := scrape(service.metricsHandler())
		Expect(families[requestsTotalMetric].GetMetric()).To(HaveLen(1))
		Expect(findMetric(families[requestsTotalMetric], map[string]string{methodKey: otherMethodLabel})).NotTo(BeNil())
		Expect(families[requestDurationMetric].GetMetric()).To(HaveLen(1))
	})

	It("tracks requests in flight", func() {
		entered := make(chan struct{})
		release := make(chan struct{})
		blocking := NewVectorDataService(fake.NewSimpleClientset(), &InMemoryCache{store: make(map[string]string)}, corev1.NamespaceDefault, Port, func() bool {
			close(entered)
			<-release
			return true
		})

		// Unblock the handler even when an assertion below fails, so the goroutine does not leak.
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		DeferCleanup(unblock)

		done := make(chan int, 1)
		go func() {
			defer GinkgoRecover()
			done <- serve(blocking.routes(), http.MethodGet, "/readyz", "")
		}()
		Eventually(entered).Should(BeClosed())

		families := scrape(blocking.metricsHandler())
		Expect(families).To(HaveKey(requestsInFlightMetric))
		Expect(families[requestsInFlightMetric].GetType()).To(Equal(dto.MetricType_GAUGE))
		Expect(families[requestsInFlightMetric].GetMetric()[0].GetGauge().GetValue()).To(Equal(1.0))

		unblock()
		Eventually(done).Should(Receive(Equal(http.StatusOK)))

		families = scrape(blocking.metricsHandler())
		Expect(families[requestsInFlightMetric].GetMetric()[0].GetGauge().GetValue()).To(Equal(0.0))
	})

	It("exposes Go runtime and process collectors", func() {
		families := scrape(service.metricsHandler())
		Expect(families).To(HaveKey("go_goroutines"))
		Expect(families).To(HaveKey("process_start_time_seconds"))
	})

	It("uses a dedicated registry per service, not the global default registry", func() {
		Expect(serve(service.routes(), http.MethodGet, "/healthz", "")).To(Equal(http.StatusOK))

		other := NewVectorDataService(fake.NewSimpleClientset(), &InMemoryCache{store: make(map[string]string)}, corev1.NamespaceDefault, Port, nil)
		Expect(scrape(other.metricsHandler())).NotTo(HaveKey(requestsTotalMetric))

		defaultFamilies, err := prometheus.DefaultGatherer.Gather()
		Expect(err).NotTo(HaveOccurred())
		for _, family := range defaultFamilies {
			Expect(family.GetName()).NotTo(HavePrefix("vector_data_service_"))
		}
	})
})

var _ = Describe("Vector Data Service metrics listener", func() {
	var (
		service *VectorDataService
		errChan chan error
		client  *http.Client
	)

	BeforeEach(func() {
		_, dataPort, err := net.SplitHostPort(freeLocalAddr())
		Expect(err).NotTo(HaveOccurred())
		var port int
		_, err = fmt.Sscan(dataPort, &port)
		Expect(err).NotTo(HaveOccurred())

		service = NewVectorDataService(fake.NewSimpleClientset(), &InMemoryCache{store: make(map[string]string)}, corev1.NamespaceDefault, port, nil)
		errChan = make(chan error, 2)
		client = &http.Client{Timeout: 2 * time.Second}
	})

	get := func(url string) (int, string, error) {
		resp, err := client.Get(url)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), err
	}

	It("serves metrics on a separate address from the data port and shuts both down gracefully", func() {
		metricsAddr := freeLocalAddr()
		dataURL := fmt.Sprintf("http://127.0.0.1:%d", service.Port)
		metricsURL := "http://" + metricsAddr + metricsPath

		dataServer := service.Start(errChan)
		metricsServer := service.StartMetrics(metricsAddr, errChan)
		Expect(metricsServer).NotTo(BeNil())
		Expect(metricsServer.Addr).To(Equal(metricsAddr))
		Expect(metricsServer.Addr).NotTo(Equal(dataServer.Addr))

		Eventually(func() (int, error) {
			code, _, err := get(dataURL + "/healthz")
			return code, err
		}).WithTimeout(5 * time.Second).Should(Equal(http.StatusOK))

		Eventually(func() (string, error) {
			_, body, err := get(metricsURL)
			return body, err
		}).WithTimeout(5 * time.Second).Should(And(
			ContainSubstring(requestsTotalMetric+`{code="200",method="GET",route="/healthz"}`),
			ContainSubstring(requestsInFlightMetric),
		))

		code, _, err := get(dataURL + metricsPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusNotFound))

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		Expect(shutdownServers(ctx, dataServer, metricsServer)).To(Succeed())

		_, _, err = get(metricsURL)
		Expect(err).To(HaveOccurred())
		_, _, err = get(dataURL + "/healthz")
		Expect(err).To(HaveOccurred())
		Consistently(errChan).WithTimeout(200 * time.Millisecond).ShouldNot(Receive())
	})

	It("does not start a metrics listener when the address is \"0\"", func() {
		Expect(service.StartMetrics("0", errChan)).To(BeNil())
		Consistently(errChan).WithTimeout(200 * time.Millisecond).ShouldNot(Receive())
	})

	It("tolerates a disabled (nil) metrics server on shutdown", func() {
		dataServer := service.Start(errChan)
		Eventually(func() error {
			_, _, err := get(fmt.Sprintf("http://127.0.0.1:%d/healthz", service.Port))
			return err
		}).WithTimeout(5 * time.Second).Should(Succeed())

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		Expect(shutdownServers(ctx, dataServer, nil)).To(Succeed())
		Consistently(errChan).WithTimeout(200 * time.Millisecond).ShouldNot(Receive())
	})
})
