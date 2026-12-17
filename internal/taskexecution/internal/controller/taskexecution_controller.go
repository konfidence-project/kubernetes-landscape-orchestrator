package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	pkgctrl "github.com/konfidence-project/konfidence/pkg/controller"
	targethelpers "github.com/konfidence-project/konfidence/pkg/deployer/deploymenttarget"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/deploymenttarget"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	TaskExecutionControllerName = "task-execution-controller"
	taskJobFinalizer            = "taskexecution.kubernetes-landscape-orchestrator.konfidence.cloud/job"
	taskJobDestination          = "taskexecution.kubernetes-landscape-orchestrator.konfidence.cloud/destination"
	taskJobUID                  = "taskexecution.kubernetes-landscape-orchestrator.konfidence.cloud/uid"
	taskPollInterval            = 5 * time.Second
)

type deploymentTargetClientProvider interface {
	ClientForTarget(context.Context, *konfidencev1alpha1.DeploymentTarget) (client.Client, error)
}

// TaskExecutionReconciler reconciles a TaskExecution object
type TaskExecutionReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	Recorder       events.EventRecorder
	ClientProvider deploymentTargetClientProvider
}

// +kubebuilder:rbac:groups=konfidence.cloud,resources=taskexecutions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=konfidence.cloud,resources=taskexecutions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=konfidence.cloud,resources=taskexecutions/finalizers,verbs=update
// +kubebuilder:rbac:groups=konfidence.cloud,resources=deploymenttargets,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs/status,verbs=get

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// the TaskExecution object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/reconcile
func (r *TaskExecutionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	taskExecution := &konfidencev1alpha1.TaskExecution{}
	if err := r.Get(ctx, req.NamespacedName, taskExecution); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !taskExecution.DeletionTimestamp.IsZero() {
		return r.cleanupJob(ctx, taskExecution)
	}

	if !containsFinalizer(taskExecution) {
		before := taskExecution.DeepCopy()
		taskExecution.Finalizers = append(taskExecution.Finalizers, taskJobFinalizer)
		if err := r.Patch(ctx, taskExecution, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, fmt.Errorf("add TaskExecution finalizer: %w", err)
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, nil
	}

	jobClient, err := r.clientForTask(ctx, taskExecution)
	if err != nil {
		return ctrl.Result{}, r.reportFailure(ctx, taskExecution, err)
	}
	job, err := r.createOrGetJob(ctx, jobClient, taskExecution)
	if err != nil {
		return ctrl.Result{}, r.reportFailure(ctx, taskExecution, err)
	}
	finished, jobResult := r.isJobFinished(job)
	if !finished {
		return ctrl.Result{RequeueAfter: taskPollInterval}, nil
	}

	originalTaskExecution := taskExecution.DeepCopy()
	patch := client.MergeFrom(originalTaskExecution)
	switch jobResult {
	case batchv1.JobFailed:
		meta.SetStatusCondition(&taskExecution.Status.Conditions, metav1.Condition{
			Type:               konfidencev1alpha1.TaskFailed,
			Status:             metav1.ConditionTrue,
			Reason:             konfidencev1alpha1.TaskFailed,
			Message:            fmt.Sprintf("Reconciling TaskExecution %s failed", taskExecution.Name),
			ObservedGeneration: taskExecution.Generation,
			LastTransitionTime: metav1.Now(),
		})
	case batchv1.JobComplete:
		meta.SetStatusCondition(&taskExecution.Status.Conditions, metav1.Condition{
			Type:               konfidencev1alpha1.TaskSucceeded,
			Status:             metav1.ConditionTrue,
			Reason:             konfidencev1alpha1.TaskSucceeded,
			Message:            fmt.Sprintf("TaskExecution %s reconciled successfully", taskExecution.Name),
			ObservedGeneration: taskExecution.Generation,
			LastTransitionTime: metav1.Now(),
		})
	}

	if !reflect.DeepEqual(taskExecution.Status, originalTaskExecution.Status) {
		if err := r.Client.Status().Patch(ctx, taskExecution, patch); err != nil {
			return ctrl.Result{}, fmt.Errorf("unable to update taskExecution status: %w", err)
		}
	}

	return ctrl.Result{}, nil
}

func containsFinalizer(task *konfidencev1alpha1.TaskExecution) bool {
	for _, finalizer := range task.Finalizers {
		if finalizer == taskJobFinalizer {
			return true
		}
	}
	return false
}

// Pin the destination before creating a Job, so deletion cannot accidentally
// target a new cluster if the DeploymentTarget changes while the Job is running.
func (r *TaskExecutionReconciler) clientForTask(
	ctx context.Context, task *konfidencev1alpha1.TaskExecution,
) (client.Client, error) {
	destination := task.Annotations[taskJobDestination]
	if destination == "" {
		if task.Spec.ArtifactType == "" {
			return nil, errors.New("TaskExecution has no artifactType; cannot select a DeploymentTarget")
		}
		target, err := targethelpers.FindReady(ctx, r.Client, task.Namespace, task.Spec.ArtifactType)
		if err != nil {
			return nil, fmt.Errorf("find Ready DeploymentTarget for %s: %w", task.Spec.ArtifactType, err)
		}
		ref, err := deploymenttarget.KubeconfigSecretRef(target)
		if err != nil {
			return nil, fmt.Errorf("DeploymentTarget %s: %w", target.Name, err)
		}
		destination = "local"
		if ref != nil {
			destination = "secret:" + ref.String()
		}
		// Check credentials before committing the destination. On error there
		// is no remote Job to clean up yet.
		if _, err := r.ClientProvider.ClientForTarget(ctx, target); err != nil {
			return nil, fmt.Errorf("connect to DeploymentTarget %s: %w", target.Name, err)
		}
		before := task.DeepCopy()
		if task.Annotations == nil {
			task.Annotations = make(map[string]string)
		}
		task.Annotations[taskJobDestination] = destination
		if err := r.Patch(ctx, task, client.MergeFrom(before)); err != nil {
			return nil, fmt.Errorf("record Job destination: %w", err)
		}
	}
	return r.clientForDestination(ctx, destination)
}

func (r *TaskExecutionReconciler) clientForDestination(ctx context.Context, destination string) (client.Client, error) {
	target := &konfidencev1alpha1.DeploymentTarget{}
	switch {
	case destination == "local":
	case strings.HasPrefix(destination, "secret:"):
		key := strings.TrimPrefix(destination, "secret:")
		namespace, name, ok := strings.Cut(key, "/")
		if !ok || namespace == "" || name == "" {
			return nil, fmt.Errorf("invalid Job destination %q", destination)
		}
		target.Namespace = namespace
		target.Spec.Parameters = &konfidencev1alpha1.Parameters{Kind: "Secret", Name: name}
	default:
		return nil, fmt.Errorf("invalid Job destination %q", destination)
	}
	return r.ClientProvider.ClientForTarget(ctx, target)
}

func jobKey(task *konfidencev1alpha1.TaskExecution) types.NamespacedName {
	digest := sha256.Sum256([]byte(task.UID))
	return types.NamespacedName{Namespace: task.Namespace, Name: boundedJobName(task.Name, fmt.Sprintf("%x", digest[:8]))}
}

func (r *TaskExecutionReconciler) createOrGetJob(
	ctx context.Context, jobClient client.Client, task *konfidencev1alpha1.TaskExecution,
) (*batchv1.Job, error) {
	key := jobKey(task)
	job := &batchv1.Job{}
	err := jobClient.Get(ctx, key, job)
	if err == nil {
		if job.Annotations[taskJobUID] != string(task.UID) {
			return nil, fmt.Errorf("job %s exists but does not belong to TaskExecution UID %s", key, task.UID)
		}
		return job, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get Job %s: %w", key, err)
	}
	job, err = r.constructJob(task)
	if err != nil {
		return nil, err
	}
	if err := jobClient.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("job %s was created concurrently: %w", key, err)
		}
		return nil, fmt.Errorf("create Job %s: %w", key, err)
	}
	r.Recorder.Eventf(task, nil, corev1.EventTypeNormal, "JobCreated", "JobCreated", "Created Job %s", key)
	return job, nil
}

func (r *TaskExecutionReconciler) reportFailure(
	ctx context.Context, task *konfidencev1alpha1.TaskExecution, cause error,
) error {
	before := task.DeepCopy()
	meta.SetStatusCondition(&task.Status.Conditions, metav1.Condition{
		Type: konfidencev1alpha1.TaskPending, Status: metav1.ConditionFalse,
		Reason: "JobUnavailable", Message: cause.Error(), ObservedGeneration: task.Generation,
	})
	if err := r.Status().Patch(ctx, task, client.MergeFrom(before)); err != nil {
		return errors.Join(cause, fmt.Errorf("report TaskExecution failure: %w", err))
	}
	return cause
}

func (r *TaskExecutionReconciler) cleanupJob(
	ctx context.Context, task *konfidencev1alpha1.TaskExecution,
) (ctrl.Result, error) {
	if !containsFinalizer(task) {
		return ctrl.Result{}, nil
	}
	if destination := task.Annotations[taskJobDestination]; destination != "" {
		jobClient, err := r.clientForDestination(ctx, destination)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("connect to Job destination for cleanup: %w", err)
		}
		key := jobKey(task)
		job := &batchv1.Job{}
		err = jobClient.Get(ctx, key, job)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("check remote Job deletion: %w", err)
		}
		if err == nil {
			if job.Annotations[taskJobUID] != string(task.UID) {
				return ctrl.Result{}, fmt.Errorf("job %s has a different TaskExecution UID; cleanup blocked", key)
			}
			if job.DeletionTimestamp.IsZero() {
				if err := jobClient.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil && !apierrors.IsNotFound(err) {
					return ctrl.Result{}, fmt.Errorf("delete Job %s: %w", key, err)
				}
			}
			return ctrl.Result{RequeueAfter: taskPollInterval}, nil
		}
	}
	before := task.DeepCopy()
	task.Finalizers = removeFinalizer(task.Finalizers, taskJobFinalizer)
	if err := r.Patch(ctx, task, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, fmt.Errorf("release TaskExecution finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

func removeFinalizer(finalizers []string, name string) []string {
	result := make([]string, 0, len(finalizers))
	for _, finalizer := range finalizers {
		if finalizer != name {
			result = append(result, finalizer)
		}
	}
	return result
}

func (r *TaskExecutionReconciler) constructJob(taskExecution *konfidencev1alpha1.TaskExecution) (*batchv1.Job, error) {
	jobSpec := batchv1.JobSpec{}
	if err := json.Unmarshal(taskExecution.Spec.Spec.Raw, &jobSpec); err != nil {
		return nil, fmt.Errorf("unable to unmarshal taskExecution spec: %w", err)
	}

	// Job names feed the auto-generated job-name pod label, which is capped at
	// 63 chars. taskExecution.Name can already be that long, so bound the prefix
	// before appending the random suffix.
	name := jobKey(taskExecution).Name
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   taskExecution.Namespace,
			Annotations: map[string]string{taskJobUID: string(taskExecution.UID)},
		},
		Spec: jobSpec,
	}

	return job, nil
}

// boundedJobName joins base and suffix with "-" while keeping the result within
// the 63-char limit that applies to the auto-generated job-name pod label.
func boundedJobName(base, suffix string) string {
	const maxJobNameLen = 63
	full := "-" + suffix
	if len(base) > maxJobNameLen-len(full) {
		base = strings.TrimRight(base[:maxJobNameLen-len(full)], "-")
	}
	return base + full
}

func (r *TaskExecutionReconciler) isJobFinished(job *batchv1.Job) (bool, batchv1.JobConditionType) {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return true, c.Type
		}
	}

	return false, ""
}

// SetupWithManager sets up the controller with the Manager.
func (r *TaskExecutionReconciler) SetupWithManager(mgr ctrl.Manager, excludedNamespaces pkgctrl.NamespaceExclusions) error {
	taskExecutionFilter := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		task, ok := obj.(*konfidencev1alpha1.TaskExecution)
		return ok && (task.Spec.Type == "k8s-job" || containsFinalizer(task))
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&konfidencev1alpha1.TaskExecution{}).WithEventFilter(taskExecutionFilter).
		Named("taskExecution").
		Complete(excludedNamespaces.Wrap(r))
}
