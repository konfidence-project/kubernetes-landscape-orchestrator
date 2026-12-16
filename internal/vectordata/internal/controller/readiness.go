package controller

import (
	"context"
	"fmt"
	"reflect"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reportReadiness patches only this deployer's artifact-type entries. Core owns the
// aggregate condition, and other deployers may be writing their own entries at once.
func (r *VectorDataReconciler) reportReadiness(
	ctx context.Context, vd *konfidencev1alpha1.VectorData,
	ready map[konfidencev1alpha1.ArtifactType]bool, reason, message string,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &konfidencev1alpha1.VectorData{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(vd), current); err != nil {
			return err
		}
		original := current.DeepCopy()
		if current.Status.DeployerReports == nil {
			current.Status.DeployerReports = make(map[string]konfidencev1alpha1.DeployerReadinessStatus)
		}
		for _, artifactType := range current.Spec.ArtifactTypes {
			if _, supported := internal.SupportedArtifactTypes[artifactType]; !supported {
				continue
			}
			isReady := ready[artifactType]
			entry := konfidencev1alpha1.DeployerReadinessStatus{Ready: isReady, Reason: reason, Message: message}
			previous, exists := current.Status.DeployerReports[string(artifactType)]
			if exists && previous.Ready == isReady {
				entry.LastTransitionTime = previous.LastTransitionTime
			} else {
				entry.LastTransitionTime = metav1.Now()
			}
			current.Status.DeployerReports[string(artifactType)] = entry
		}
		if reflect.DeepEqual(current.Status, original.Status) {
			return nil
		}
		if err := r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("patch VectorData deployer reports: %w", err)
		}
		return nil
	})
}

func supportedTypes(vd *konfidencev1alpha1.VectorData) []konfidencev1alpha1.ArtifactType {
	var result []konfidencev1alpha1.ArtifactType
	for _, artifactType := range vd.Spec.ArtifactTypes {
		if _, supported := internal.SupportedArtifactTypes[artifactType]; supported {
			result = append(result, artifactType)
		}
	}
	return result
}

func allReady(types []konfidencev1alpha1.ArtifactType) map[konfidencev1alpha1.ArtifactType]bool {
	result := make(map[konfidencev1alpha1.ArtifactType]bool, len(types))
	for _, artifactType := range types {
		result[artifactType] = true
	}
	return result
}

// reportPending leaves all supported types unready until their full snapshot is verified.
func (r *VectorDataReconciler) reportPending(ctx context.Context, vd *konfidencev1alpha1.VectorData, reason string, err error) error {
	return r.reportReadiness(ctx, vd, nil, reason, err.Error())
}
