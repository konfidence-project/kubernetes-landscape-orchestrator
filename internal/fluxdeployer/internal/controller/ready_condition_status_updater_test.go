package controller

import (
	"context"
	"testing"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/condition"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newCondition(conditionType string, status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: "from " + reason, LastTransitionTime: metav1.Now()}
}

func TestReadyConditionStatusUpdater(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name: "healthy with results is ready",
			conditions: []metav1.Condition{
				newCondition(condition.ArtifactFetched, metav1.ConditionTrue, "Fetched"),
				newCondition(condition.ArtifactDeployed, metav1.ConditionTrue, "Deployed"),
				newCondition(condition.AppHealthy, metav1.ConditionTrue, "Healthy"),
				newCondition(condition.DeploymentResultCreated, metav1.ConditionTrue, "Created"),
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: konfidencev1alpha1.ArtifactDeploymentReadyCondition,
		},
		{
			name: "a stall does not change Ready",
			conditions: []metav1.Condition{
				newCondition(condition.ArtifactFetched, metav1.ConditionTrue, "Fetched"),
				newCondition(condition.ArtifactDeployed, metav1.ConditionTrue, "Deployed"),
				newCondition(condition.AppHealthy, metav1.ConditionTrue, "Healthy"),
				newCondition(condition.DeploymentResultCreated, metav1.ConditionTrue, "Created"),
				newCondition(konfidencev1alpha1.StalledCondition, metav1.ConditionTrue, "URLInvalid"),
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: konfidencev1alpha1.ArtifactDeploymentReadyCondition,
		},
		{
			name:       "nothing reported yet",
			wantStatus: metav1.ConditionFalse,
			wantReason: reasonPending,
		},
		{
			name: "carries the reason of the first failing step",
			conditions: []metav1.Condition{
				newCondition(condition.ArtifactFetched, metav1.ConditionTrue, "Fetched"),
				newCondition(condition.ArtifactDeployed, metav1.ConditionFalse, "InstallFailed"),
				newCondition(condition.AppHealthy, metav1.ConditionFalse, "Unhealthy"),
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: "InstallFailed",
		},
		{
			name: "stays ready while Flux reconciles",
			conditions: []metav1.Condition{
				newCondition(condition.ArtifactFetched, metav1.ConditionTrue, "Fetched"),
				newCondition(condition.ArtifactDeployed, metav1.ConditionUnknown, "Progressing"),
				newCondition(condition.AppHealthy, metav1.ConditionUnknown, "Progressing"),
				newCondition(condition.DeploymentResultCreated, metav1.ConditionTrue, "Created"),
				newCondition(konfidencev1alpha1.ArtifactDeploymentReadyCondition, metav1.ConditionTrue, "Ready"),
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: "Ready",
		},
		{
			name: "an unknown step is not ready on the first deploy",
			conditions: []metav1.Condition{
				newCondition(condition.ArtifactFetched, metav1.ConditionTrue, "Fetched"),
				newCondition(condition.ArtifactDeployed, metav1.ConditionUnknown, "Progressing"),
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: "Progressing",
		},
		{
			name: "goes false again when the deployment results break",
			conditions: []metav1.Condition{
				newCondition(condition.ArtifactFetched, metav1.ConditionTrue, "Fetched"),
				newCondition(condition.ArtifactDeployed, metav1.ConditionTrue, "Deployed"),
				newCondition(condition.AppHealthy, metav1.ConditionTrue, "Healthy"),
				newCondition(condition.DeploymentResultCreated, metav1.ConditionFalse,
					konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique),
				newCondition(konfidencev1alpha1.ArtifactDeploymentReadyCondition, metav1.ConditionTrue, "Ready"),
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique,
		},
		{
			name: "an invalid exposed port takes Ready down",
			conditions: []metav1.Condition{
				newCondition(condition.ArtifactFetched, metav1.ConditionTrue, "Fetched"),
				newCondition(condition.ArtifactDeployed, metav1.ConditionTrue, "Deployed"),
				newCondition(condition.AppHealthy, metav1.ConditionTrue, "Healthy"),
				newCondition(condition.DeploymentResultCreated, metav1.ConditionFalse,
					artifactDeploymentStalledReasonExposePortNotFound),
				newCondition(konfidencev1alpha1.ArtifactDeploymentReadyCondition, metav1.ConditionTrue, "Ready"),
				newCondition(konfidencev1alpha1.StalledCondition, metav1.ConditionTrue, artifactDeploymentStalledReasonExposePortNotFound),
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: artifactDeploymentStalledReasonExposePortNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deployment := &konfidencev1alpha1.ArtifactDeployment{}
			deployment.Status.Conditions = tt.conditions
			if err := (&ReadyConditionStatusUpdater{}).MutateStatus(context.Background(), deployment); err != nil {
				t.Fatalf("MutateStatus: %v", err)
			}
			ready := meta.FindStatusCondition(deployment.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)
			if ready == nil {
				t.Fatal("Ready not written")
			}
			if ready.Status != tt.wantStatus || ready.Reason != tt.wantReason {
				t.Errorf("Ready: got %s/%s, want %s/%s", ready.Status, ready.Reason, tt.wantStatus, tt.wantReason)
			}
		})
	}
}
