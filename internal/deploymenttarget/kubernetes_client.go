package deploymenttarget

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Bound requests to an unresponsive remote API server.
const remoteClientTimeout = 30 * time.Second

// KubernetesClientProvider supplies local and remote clients for selected DeploymentTargets.
type KubernetesClientProvider struct {
	local  client.Client
	reader client.Reader
	scheme *runtime.Scheme
	mu     sync.Mutex
	reads  atomic.Uint64
	cache  map[types.NamespacedName]runtimeClientCacheEntry
}

type runtimeClientCacheEntry struct {
	uid             types.UID
	resourceVersion string
	client          client.Client
	readOrder       uint64
}

// NewKubernetesClientProvider uses the local client's scheme for remote clients.
// Pass an uncached Secret reader, such as the manager's APIReader, so each lookup sees Secret changes.
// A cached remote client is reused only if the Secret's UID and ResourceVersion still match.
func NewKubernetesClientProvider(
	local client.Client,
	reader client.Reader,
) (*KubernetesClientProvider, error) {
	if local == nil {
		return nil, errors.New("deployment target client provider requires a local client")
	}
	if reader == nil {
		return nil, errors.New("deployment target client provider requires an API reader")
	}
	scheme := local.Scheme()
	if scheme == nil {
		return nil, errors.New("deployment target client provider requires a scheme")
	}

	return &KubernetesClientProvider{
		local:  local,
		reader: reader,
		scheme: scheme,
		cache:  make(map[types.NamespacedName]runtimeClientCacheEntry),
	}, nil
}

// ClientForTarget returns the local client if spec.parameters is absent.
// Otherwise, it uses the target's kubeconfig Secret to return a remote client.
// The caller selects the target and checks readiness.
func (p *KubernetesClientProvider) ClientForTarget(
	ctx context.Context,
	target *konfidencev1alpha1.DeploymentTarget,
) (client.Client, error) {
	ref, err := KubeconfigSecretRef(target)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		return p.local, nil
	}
	secretRef := *ref

	// Reading a Secret can block on the API server. Never hold the cache lock
	// while performing network I/O or constructing a client.
	readOrder := p.reads.Add(1)
	secret := &corev1.Secret{}
	if err := p.reader.Get(ctx, secretRef, secret); err != nil {
		return nil, fmt.Errorf("get kubeconfig secret %s: %w", secretRef, err)
	}

	p.mu.Lock()
	if entry, ok := p.cache[secretRef]; ok &&
		entry.uid == secret.UID && entry.resourceVersion == secret.ResourceVersion {
		p.mu.Unlock()
		return entry.client, nil
	}
	// An older read must not replace a client installed by a newer request.
	if entry, ok := p.cache[secretRef]; ok && entry.readOrder > readOrder {
		p.mu.Unlock()
		return entry.client, nil
	}
	p.mu.Unlock()

	config, err := restConfigFromSecret(secret, secretRef)
	if err != nil {
		return nil, err
	}
	remoteClient, err := client.New(config, client.Options{Scheme: p.scheme})
	if err != nil {
		return nil, fmt.Errorf("build runtime client for secret %s: %w", secretRef, err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.cache[secretRef]; ok {
		if entry.readOrder > readOrder ||
			(entry.uid == secret.UID && entry.resourceVersion == secret.ResourceVersion) {
			return entry.client, nil
		}
	}
	p.cache[secretRef] = runtimeClientCacheEntry{
		uid:             secret.UID,
		resourceVersion: secret.ResourceVersion,
		client:          remoteClient,
		readOrder:       readOrder,
	}
	return remoteClient, nil
}

func restConfigFromSecret(secret *corev1.Secret, ref types.NamespacedName) (*rest.Config, error) {
	kubeconfigBytes, err := kubeconfigFromSecret(secret)
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig from secret %s: %w", ref, err)
	}
	config, err := clientcmd.RESTConfigFromKubeConfig(kubeconfigBytes)
	if err != nil {
		// Parse errors may contain kubeconfig data, including credentials.
		return nil, fmt.Errorf("invalid kubeconfig in secret %s", ref)
	}
	config.Timeout = remoteClientTimeout
	return config, nil
}

// KubeconfigSecretRef returns nil for a local target and validates remote target parameters.
func KubeconfigSecretRef(target *konfidencev1alpha1.DeploymentTarget) (*types.NamespacedName, error) {
	if target == nil {
		return nil, errors.New("deployment target is required")
	}
	params := target.Spec.Parameters
	if params == nil {
		return nil, nil
	}
	if params.APIGroup != "" || params.Kind != "Secret" || params.Name == "" {
		return nil, errors.New("parameters must refer to a Kubernetes Secret containing a kubeconfig")
	}
	return &types.NamespacedName{Namespace: target.Namespace, Name: params.Name}, nil
}

// kubeconfigFromSecret reads value, or value.yaml if value is absent, as Flux does.
// It does not validate the kubeconfig.
func kubeconfigFromSecret(secret *corev1.Secret) ([]byte, error) {
	keys := [...]string{"value", "value.yaml"}
	for _, key := range keys {
		if data, ok := secret.Data[key]; ok {
			return data, nil
		}
	}
	return nil, fmt.Errorf("secret %q contains no kubeconfig: expected one of %v", secret.Name, keys)
}
