package controller

import (
	"context"
	"fmt"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	pkgctrl "github.com/konfidence-project/konfidence/pkg/controller"
	targethelpers "github.com/konfidence-project/konfidence/pkg/deployer/deploymenttarget"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const StageRouteCleanupControllerName = "kubernetes-stage-route-cleanup-controller"

// StageRouteCleanupReconciler deletes a stage's HTTPRoute when the Stage is deleted.
type StageRouteCleanupReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	ClientProvider RuntimeClientProvider
}

// +kubebuilder:rbac:groups=konfidence.cloud,resources=stages,verbs=get;list;watch;update;patch

func (r *StageRouteCleanupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	stage := &konfidencev1alpha1.Stage{}
	if err := r.Get(ctx, req.NamespacedName, stage); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if stage.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(stage, stageRouteFinalizer) {
		return ctrl.Result{}, nil
	}

	artifactTypes, err := recordedRouteTargets(stage)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, artifactType := range artifactTypes {
		target, err := targethelpers.FindReady(ctx, r.Client, req.Namespace, artifactType)
		if apierrors.IsNotFound(err) {
			continue // An unready or removed target is treated as absent.
		}
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("find DeploymentTarget for %s: %w", artifactType, err)
		}
		targetClient, err := r.ClientProvider.ClientForTarget(ctx, target)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("get client for DeploymentTarget %s: %w", target.Name, err)
		}
		if err := deleteStageRoute(ctx, targetClient, req.Namespace, stage.Name); err != nil {
			return ctrl.Result{}, err
		}
	}

	patch := client.MergeFrom(stage.DeepCopy())
	controllerutil.RemoveFinalizer(stage, stageRouteFinalizer)
	if err := r.Patch(ctx, stage, patch); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove route finalizer from Stage %s: %w", stage.Name, err)
	}

	log.Info("cleaned up stage route", "stage", stage.Name)
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *StageRouteCleanupReconciler) SetupWithManager(mgr ctrl.Manager, excludedNamespaces pkgctrl.NamespaceExclusions) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&konfidencev1alpha1.Stage{}).
		Named("stageRouteCleanup").
		Complete(excludedNamespaces.Wrap(r))
}
