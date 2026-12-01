package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	VectorDataServicePortEnv      = "VECTOR_DATA_SERVICE_PORT"
	VectorDataServiceNamespaceEnv = "VECTOR_DATA_SERVICE_NAMESPACE"
	DefaultPort                   = 4000
)

func main() {
	port, metricsAddr := initServerConfig()
	namespace := os.Getenv(VectorDataServiceNamespaceEnv)
	if namespace == "" {
		slog.Info(fmt.Sprintf("No namespace configured in environment variable %s, using default namespace", VectorDataServiceNamespaceEnv))
		namespace = "default"
	}

	slog.Info(fmt.Sprintf("Using namespace %s", namespace))
	slog.Info("Get k8s configuration...")
	config := getK8sConfig()

	slog.Info("Initializing k8s api client...")
	k8sClient := createClientSet(config)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errChan := make(chan error, 2)

	cache := &InMemoryCache{store: make(map[string]string)}
	informer := NewInformer(cache, namespace)
	configMapInformer := informer.setupAndStart(ctx, k8sClient, errChan)

	service := NewVectorDataService(k8sClient, cache, namespace, port, func() bool {
		return configMapInformer.HasSynced()
	})
	servers := []*http.Server{service.Start(errChan)}
	if metricsAddr == metricsDisabled {
		slog.Info("metrics server disabled")
	} else {
		servers = append(servers, service.StartMetrics(metricsAddr, errChan))
	}

	select {
	case <-ctx.Done():
		slog.Info("System interrupt signal intercepted.")
	case backgroundErr := <-errChan:
		slog.Error(fmt.Sprintf("application error occurred: %v", backgroundErr))
	}

	slog.Info("Stopping processes and cleaning connections...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, server := range servers {
		if err := server.Shutdown(shutdownCtx); err != nil {
			slog.Error("error shutting down server", "addr", server.Addr, "error", err)
		}
	}

	slog.Info("Application completely exited.")

	// if we exited due to a background error, ensure we exit with status 1 so k8s restarts the pod
	if len(errChan) > 0 {
		os.Exit(1)
	}
}

func initServerConfig() (int, string) {
	var portFlag int
	flag.IntVar(&portFlag, "port", DefaultPort, "Server port")
	var metricsFlag string
	flag.StringVar(&metricsFlag, "metrics-bind-address", DefaultMetricsBindAddress, `Metrics listener address, "0" disables it`)
	flag.Parse()

	port := portFlag
	if envPort := os.Getenv(VectorDataServicePortEnv); envPort != "" {
		if p, err := strconv.Atoi(envPort); err == nil {
			port = p
		}
	}

	slog.Info(fmt.Sprintf("Using port: %d", port))

	metricsAddr := metricsFlag
	if env := os.Getenv(VectorDataServiceMetricsBindAddressEnv); env != "" {
		metricsAddr = env
	}
	slog.Info("using metrics bind address", "addr", metricsAddr)

	return port, metricsAddr
}

func getK8sConfig() *rest.Config {
	var config *rest.Config
	var err error
	slog.Info("Loading In-Cluster config...")

	// try In-Cluster config (if app runs in pod)
	config, err = rest.InClusterConfig()
	if err != nil {
		// fallback: local kubeconfig
		slog.Info("In-Cluster config not available. Trying to use local config as fallback...")
		kubeconfig := clientcmd.NewDefaultClientConfigLoadingRules().GetDefaultFilename()
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			slog.Error(fmt.Sprintf("could not load kubernetes config: %v", err))
			os.Exit(1)
		}
	}

	return config
}

func createClientSet(config *rest.Config) *kubernetes.Clientset {
	slog.Info("Successfully loaded kubernetes configuration")
	k8sClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		slog.Error(fmt.Sprintf("could not create k8s client: %v", err))
		os.Exit(1)
	}

	slog.Info("Successfully created k8s client")
	return k8sClient
}
