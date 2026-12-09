package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func recordedRouteTargets(stage *konfidencev1alpha1.Stage) ([]konfidencev1alpha1.ArtifactType, error) {
	raw := stage.Annotations[stageRouteTargetsAnnotation]
	if raw == "" {
		return nil, nil
	}
	var artifactTypes []konfidencev1alpha1.ArtifactType
	if err := json.Unmarshal([]byte(raw), &artifactTypes); err != nil {
		return nil, fmt.Errorf("decode Stage %s route artifact types: %w", stage.Name, err)
	}
	return artifactTypes, nil
}

func setRecordedRouteTargets(stage *konfidencev1alpha1.Stage, artifactTypes []konfidencev1alpha1.ArtifactType) error {
	if stage.Annotations == nil {
		stage.Annotations = make(map[string]string)
	}
	if len(artifactTypes) == 0 {
		delete(stage.Annotations, stageRouteTargetsAnnotation)
		return nil
	}
	artifactTypes = slices.Clone(artifactTypes)
	slices.Sort(artifactTypes)
	artifactTypes = slices.Compact(artifactTypes)
	data, err := json.Marshal(artifactTypes)
	if err != nil {
		return err
	}
	stage.Annotations[stageRouteTargetsAnnotation] = string(data)
	return nil
}

// recordRouteTargets protects new destinations before writing routes to them.
// The annotation and finalizer are patched together so a failed activation
// still leaves the Stage responsible for cleanup.
func recordRouteTargets(
	ctx context.Context, c client.Client, stageKey types.NamespacedName,
	artifactTypes []konfidencev1alpha1.ArtifactType,
) error {
	return patchRouteTargets(ctx, c, stageKey, func(stage *konfidencev1alpha1.Stage, present map[konfidencev1alpha1.ArtifactType]bool) {
		for _, artifactType := range artifactTypes {
			present[artifactType] = true
		}
		controllerutil.AddFinalizer(stage, stageRouteFinalizer)
	})
}

// forgetRouteTargets removes only types whose routes have been cleaned up.
func forgetRouteTargets(
	ctx context.Context, c client.Client, stageKey types.NamespacedName,
	artifactTypes []konfidencev1alpha1.ArtifactType,
) error {
	return patchRouteTargets(ctx, c, stageKey, func(_ *konfidencev1alpha1.Stage, present map[konfidencev1alpha1.ArtifactType]bool) {
		for _, artifactType := range artifactTypes {
			delete(present, artifactType)
		}
	})
}

// patchRouteTargets merges the change with the latest Stage on every retry.
func patchRouteTargets(
	ctx context.Context, c client.Client, stageKey types.NamespacedName,
	mutate func(*konfidencev1alpha1.Stage, map[konfidencev1alpha1.ArtifactType]bool),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		stage := &konfidencev1alpha1.Stage{}
		if err := c.Get(ctx, stageKey, stage); err != nil {
			return err
		}
		artifactTypes, err := recordedRouteTargets(stage)
		if err != nil {
			return err
		}
		original := stage.DeepCopy()
		present := make(map[konfidencev1alpha1.ArtifactType]bool, len(artifactTypes))
		for _, artifactType := range artifactTypes {
			present[artifactType] = true
		}
		mutate(stage, present)
		artifactTypes = artifactTypes[:0]
		for artifactType := range present {
			artifactTypes = append(artifactTypes, artifactType)
		}
		if err := setRecordedRouteTargets(stage, artifactTypes); err != nil {
			return err
		}
		return c.Patch(ctx, stage, client.MergeFrom(original))
	})
}

func deleteStageRoute(ctx context.Context, targetClient client.Client, namespace, stage string) error {
	route := &gwapiv1.HTTPRoute{Name: StageRouteName(stage), Namespace: namespace}
	if err := targetClient.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete HTTPRoute for stage %s: %w", stage, err)
	}
	return nil
}
