package fluxcd

//go:generate go run go.uber.org/mock/mockgen -destination=./mocks/mock_flux_helm_reconciler.go -package=mocks github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd FluxHelmReconciler

import (
	"context"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
)

// FluxHelmReconciler defines the interface for reconciling helm related types of Flux resources
// based on ArtifactDeployment specifications.
type FluxHelmReconciler interface {

	// Reconcile creates or updates the appropriate Flux resources (HelmRelease, etc.)
	// based on the provided ArtifactDeployment and descv2.Resource.
	Reconcile(ctx context.Context, deployment *konfidencev1alpha1.ArtifactDeployment, helmChartResource *HelmChartResource) (isReady bool, err error)
}

type HelmChartResource struct {
	Resource   descv2.Resource
	Repository string
	ChartName  string
	Version    string
	Insecure   bool
}
