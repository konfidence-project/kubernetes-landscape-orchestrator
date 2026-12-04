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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	requestsTotalMetric    = "konfidence_vector_data_service_http_requests_total"
	requestDurationMetric  = "konfidence_vector_data_service_http_request_duration_seconds"
	requestsInFlightMetric = "konfidence_vector_data_service_http_requests_in_flight"
	singleFlagRoute        = "/ofrep/v1/evaluate/flags/{key}"
)

func newTestService(ready func() bool) *VectorDataService {
	return NewVectorDataService(fake.NewSimpleClientset(), &InMemoryCache{store: make(map[string]string)}, corev1.NamespaceDefault, Port, ready)
}

func gather() map[string]*dto.MetricFamily {
	GinkgoHelper()
	families, err := metricsRegistry.Gather()
	Expect(err).NotTo(HaveOccurred())

	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, family := range families {
		byName[family.GetName()] = family
	}
	return byName
}

func labelsOf(m *dto.Metric) map[string]string {
	labels := make(map[string]string, len(m.GetLabel()))
	for _, pair := range m.GetLabel() {
		labels[pair.GetName()] = pair.GetValue()
	}
	return labels
}

// series returns the label sets of every series in a family, so assertions can match them with Gomega.
func series(families map[string]*dto.MetricFamily, name string) []map[string]string {
	all := make([]map[string]string, 0, len(families[name].GetMetric()))
	for _, m := range families[name].GetMetric() {
		all = append(all, labelsOf(m))
	}
	return all
}

func requestLabels(method, route, code string) map[string]string {
	return map[string]string{"method": method, "route": route, "code": code}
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

var _ = Describe("Vector Data Service HTTP metrics", func() {
	const sampleRoute = "/sample/{id}"

	BeforeEach(func() {
		// The metrics are process-wide, so every spec starts from empty series.
		httpRequestsTotal.Reset()
		httpRequestDuration.Reset()
	})

	Describe("instrument", func() {
		var sample *http.ServeMux

		BeforeEach(func() {
			sample = http.NewServeMux()
			sample.HandleFunc("GET "+sampleRoute, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
		})

		It("counts requests and observes latency by method and route pattern, never the raw path", func() {
			Expect(serve(instrument(sample), http.MethodGet, "/sample/raw-4711", "")).To(Equal(http.StatusOK))
			Expect(serve(instrument(sample), http.MethodGet, "/sample/raw-4712", "")).To(Equal(http.StatusOK))

			families := gather()
			Expect(series(families, requestsTotalMetric)).To(ConsistOf(requestLabels("get", sampleRoute, "200")))
			Expect(families[requestsTotalMetric].GetMetric()[0].GetCounter().GetValue()).To(Equal(2.0))

			Expect(series(families, requestDurationMetric)).To(ConsistOf(
				map[string]string{"method": "get", "route": sampleRoute},
			))
			Expect(families[requestDurationMetric].GetMetric()[0].GetHistogram().GetSampleCount()).To(Equal(uint64(2)))
		})

		It("labels requests no route matched as unmatched and keeps the mux's status codes", func() {
			Expect(serve(instrument(sample), http.MethodGet, "/does/not/exist/abc123", "")).To(Equal(http.StatusNotFound))
			Expect(serve(instrument(sample), http.MethodPost, "/sample/1", "")).To(Equal(http.StatusMethodNotAllowed))

			Expect(series(gather(), requestsTotalMetric)).To(ConsistOf(
				requestLabels("get", unmatchedRoute, "404"),
				requestLabels("post", unmatchedRoute, "405"),
			))
		})

		It("collapses non-standard methods into one label value", func() {
			for i := range 20 {
				serve(instrument(sample), fmt.Sprintf("X%d", i), "/sample/1", "")
			}

			families := gather()
			Expect(families[requestsTotalMetric].GetMetric()).To(HaveLen(1))
			Expect(labelsOf(families[requestsTotalMetric].GetMetric()[0])).To(HaveKeyWithValue("method", "unknown"))
		})

		It("tracks requests in flight", func() {
			entered := make(chan struct{})
			release := make(chan struct{})
			blocking := http.NewServeMux()
			blocking.HandleFunc("GET /block", func(w http.ResponseWriter, _ *http.Request) {
				close(entered)
				<-release
				w.WriteHeader(http.StatusOK)
			})

			// Unblock the handler even when an assertion below fails, so the goroutine does not leak.
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			DeferCleanup(unblock)

			done := make(chan int, 1)
			go func() {
				defer GinkgoRecover()
				done <- serve(instrument(blocking), http.MethodGet, "/block", "")
			}()
			Eventually(entered).Should(BeClosed())

			inFlight := func() float64 {
				return gather()[requestsInFlightMetric].GetMetric()[0].GetGauge().GetValue()
			}
			Expect(inFlight()).To(Equal(1.0))

			unblock()
			Eventually(done).Should(Receive(Equal(http.StatusOK)))
			Expect(inFlight()).To(Equal(0.0))
		})
	})

	Describe("data port routes", func() {
		var service *VectorDataService

		BeforeEach(func() {
			service = newTestService(nil)
		})

		It("leaves kubelet probes out of the request metrics", func() {
			Expect(serve(service.routes(), http.MethodGet, "/healthz", "")).To(Equal(http.StatusOK))
			Expect(serve(service.routes(), http.MethodGet, "/readyz", "")).To(Equal(http.StatusOK))

			Expect(series(gather(), requestsTotalMetric)).To(BeEmpty())
		})

		It("labels flag evaluations with their route pattern", func() {
			body := `{"context":{"targetingKey":"vector-without-configmap"}}`
			Expect(serve(service.routes(), http.MethodPost, SingleFlagEndpoint+"raw-flag-key-4711", body)).To(Equal(http.StatusNotFound))

			Expect(series(gather(), requestsTotalMetric)).To(ConsistOf(requestLabels("post", singleFlagRoute, "404")))
		})

		It("does not expose /metrics and counts it as unmatched", func() {
			Expect(serve(service.routes(), http.MethodGet, "/metrics", "")).To(Equal(http.StatusNotFound))

			Expect(series(gather(), requestsTotalMetric)).To(ConsistOf(requestLabels("get", unmatchedRoute, "404")))
		})
	})

	It("registers Go runtime and process collectors", func() {
		families := gather()
		Expect(families).To(HaveKey("go_goroutines"))
		Expect(families).To(HaveKey("process_start_time_seconds"))
	})

	It("keeps its metrics out of the global default registry", func() {
		defaultFamilies, err := prometheus.DefaultGatherer.Gather()
		Expect(err).NotTo(HaveOccurred())
		for _, family := range defaultFamilies {
			Expect(family.GetName()).NotTo(HavePrefix("konfidence_vector_data_service_"))
		}
	})
})

var _ = Describe("Vector Data Service metrics listener", func() {
	freeLocalAddr := func() string {
		GinkgoHelper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		addr := l.Addr().String()
		Expect(l.Close()).To(Succeed())
		return addr
	}

	get := func(client *http.Client, url string) (int, string, error) {
		resp, err := client.Get(url)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), err
	}

	It("serves metrics on its own address, apart from the data port", func() {
		dataAddr := freeLocalAddr()
		var dataPort int
		_, err := fmt.Sscanf(dataAddr, "127.0.0.1:%d", &dataPort)
		Expect(err).NotTo(HaveOccurred())

		service := NewVectorDataService(fake.NewSimpleClientset(), &InMemoryCache{store: make(map[string]string)}, corev1.NamespaceDefault, dataPort, nil)
		errChan := make(chan error, 2)
		client := &http.Client{Timeout: 2 * time.Second}

		metricsAddr := freeLocalAddr()
		dataURL := "http://" + dataAddr
		metricsURL := "http://" + metricsAddr + "/metrics"

		servers := []*http.Server{service.Start(errChan), StartMetrics(metricsAddr, errChan)}
		DeferCleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, server := range servers {
				Expect(server.Shutdown(ctx)).To(Succeed())
			}
			Consistently(errChan).WithTimeout(200 * time.Millisecond).ShouldNot(Receive())
		})

		Eventually(func() (int, error) {
			code, _, err := get(client, dataURL+"/healthz")
			return code, err
		}).WithTimeout(5 * time.Second).Should(Equal(http.StatusOK))

		code, _, err := get(client, dataURL+"/metrics")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusNotFound))

		Eventually(func() (string, error) {
			_, body, err := get(client, metricsURL)
			return body, err
		}).WithTimeout(5 * time.Second).Should(ContainSubstring(requestsTotalMetric + `{code="404",method="get",route="unmatched"}`))
	})
})
