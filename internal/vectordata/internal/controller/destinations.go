package controller

import (
	"context"
	"fmt"
	"slices"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/deploymenttarget"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// desiredDestinations selects current targets only. Target or Secret changes may
// leave copies on the former cluster; they are not tracked or cleaned up here.
func desiredDestinations(
	ctx context.Context,
	local client.Client,
	vd *konfidencev1alpha1.VectorData,
) (map[konfidencev1alpha1.ArtifactType]*konfidencev1alpha1.DeploymentTarget, error) {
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
	found := make(map[konfidencev1alpha1.ArtifactType]*konfidencev1alpha1.DeploymentTarget, len(wanted))
	for i := range list.Items {
		target := &list.Items[i]
		if !wanted[target.Spec.ArtifactType] ||
			!meta.IsStatusConditionTrue(target.Status.Conditions, konfidencev1alpha1.DeploymentTargetReadyCondition) {
			continue
		}
		if _, duplicate := found[target.Spec.ArtifactType]; duplicate {
			return nil, fmt.Errorf("multiple Ready DeploymentTargets for artifact type %s", target.Spec.ArtifactType)
		}
		if _, err := deploymenttarget.KubeconfigSecretRef(target); err != nil {
			return nil, fmt.Errorf("DeploymentTarget %s: %w", target.Name, err)
		}
		found[target.Spec.ArtifactType] = target
	}
	return found, nil
}

// uniqueDestinations avoids duplicate writes when several artifact types use
// the same local cluster or the same kubeconfig Secret.
func uniqueDestinations(targets map[konfidencev1alpha1.ArtifactType]*konfidencev1alpha1.DeploymentTarget) []*konfidencev1alpha1.DeploymentTarget {
	unique := make(map[string]*konfidencev1alpha1.DeploymentTarget, len(targets))
	for _, target := range targets {
		ref, _ := deploymenttarget.KubeconfigSecretRef(target) // validated during selection
		key := ""
		if ref != nil {
			key = ref.String()
		}
		unique[key] = target
	}
	keys := slices.Sorted(func(yield func(string) bool) {
		for key := range unique {
			if !yield(key) {
				return
			}
		}
	})
	result := make([]*konfidencev1alpha1.DeploymentTarget, 0, len(keys))
	for _, key := range keys {
		result = append(result, unique[key])
	}
	return result
}
