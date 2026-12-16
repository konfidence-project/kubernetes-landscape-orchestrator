package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/deploymenttarget"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const materializedDestinationsAnnotation = "konfidence.cloud/vector-data-destinations"

// A destination is identified by its kubeconfig Secret rather than by artifact type:
// several types can use the same cluster, and targets may disappear during teardown.
// Changing a Secret to point at a different cluster is not a supported migration:
// the original cluster would no longer be reachable through the recorded reference.
// The empty secret denotes the control-plane cluster.
type destination struct {
	Secret string `json:"secret,omitempty"`
}

func desiredDestinations(ctx context.Context, local client.Client, vd *konfidencev1alpha1.VectorData) (map[konfidencev1alpha1.ArtifactType]destination, error) {
	list := &konfidencev1alpha1.DeploymentTargetList{}
	if err := local.List(ctx, list, client.InNamespace(vd.Namespace)); err != nil {
		return nil, fmt.Errorf("list DeploymentTargets: %w", err)
	}
	wanted := make(map[konfidencev1alpha1.ArtifactType]bool, len(vd.Spec.ArtifactTypes))
	for _, artifactType := range vd.Spec.ArtifactTypes {
		if _, supported := internal.SupportedArtifactTypes[artifactType]; supported {
			wanted[artifactType] = true
		}
	}
	found := make(map[konfidencev1alpha1.ArtifactType]destination, len(wanted))
	for i := range list.Items {
		target := &list.Items[i]
		if !wanted[target.Spec.ArtifactType] ||
			!meta.IsStatusConditionTrue(target.Status.Conditions, konfidencev1alpha1.DeploymentTargetReadyCondition) {
			continue
		}
		if _, duplicate := found[target.Spec.ArtifactType]; duplicate {
			return nil, fmt.Errorf("multiple Ready DeploymentTargets for artifact type %s", target.Spec.ArtifactType)
		}
		ref, err := deploymenttarget.KubeconfigSecretRef(target)
		if err != nil {
			return nil, fmt.Errorf("DeploymentTarget %s: %w", target.Name, err)
		}
		d := destination{}
		if ref != nil {
			d.Secret = ref.Name
		}
		found[target.Spec.ArtifactType] = d
	}
	return found, nil
}

func uniqueDestinations(targets map[konfidencev1alpha1.ArtifactType]destination) []destination {
	unique := make(map[destination]bool, len(targets))
	for _, d := range targets {
		unique[d] = true
	}
	result := make([]destination, 0, len(unique))
	for d := range unique {
		result = append(result, d)
	}
	slices.SortFunc(result, func(a, b destination) int {
		if a.Secret < b.Secret {
			return -1
		}
		if a.Secret > b.Secret {
			return 1
		}
		return 0
	})
	return result
}

func recordedDestinations(vd *konfidencev1alpha1.VectorData) ([]destination, error) {
	raw := vd.Annotations[materializedDestinationsAnnotation]
	if raw == "" {
		return nil, nil
	}
	var result []destination
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, fmt.Errorf("decode VectorData destinations: %w", err)
	}
	return result, nil
}

func (r *VectorDataReconciler) clientForDestination(ctx context.Context, namespace string, d destination) (client.Client, error) {
	target := &konfidencev1alpha1.DeploymentTarget{}
	target.Namespace = namespace
	if d.Secret != "" {
		target.Spec.Parameters = &konfidencev1alpha1.Parameters{Kind: "Secret", Name: d.Secret}
	}
	c, err := r.ClientProvider.ClientForTarget(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("get runtime client for destination %s: %w", types.NamespacedName{Namespace: namespace, Name: d.Secret}, err)
	}
	return c, nil
}
