package controller

import (
	"context"
	"errors"
	"testing"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type testClusterProvider struct {
	local, remote client.Client
	remoteError   error
}

func (p *testClusterProvider) ClientForTarget(
	_ context.Context, target *konfidencev1alpha1.DeploymentTarget,
) (client.Client, error) {
	if target.Spec.Parameters == nil {
		return p.local, nil
	}
	if p.remoteError != nil {
		return nil, p.remoteError
	}
	return p.remote, nil
}

const jobTemplate = `{"template":{"spec":{"containers":[{"name":"migration","image":"busybox"}],"restartPolicy":"Never"}}}`
const taskNamespace = "landscape"

func testTask(name string) *konfidencev1alpha1.TaskExecution {
	return &konfidencev1alpha1.TaskExecution{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: taskNamespace, UID: types.UID("unique-" + name)},
		Spec: konfidencev1alpha1.TaskExecutionSpec{
			Name: name, Type: "k8s-job", ArtifactType: konfidencev1alpha1.MustArtifactType("cloud.konfidence.flux.helm"),
			Spec: runtime.RawExtension{Raw: []byte(jobTemplate)},
		},
	}
}

func testTarget(remote bool) *konfidencev1alpha1.DeploymentTarget {
	target := &konfidencev1alpha1.DeploymentTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "helm", Namespace: taskNamespace},
		Spec: konfidencev1alpha1.DeploymentTargetSpec{
			ArtifactType: konfidencev1alpha1.MustArtifactType("cloud.konfidence.flux.helm"),
		},
		Status: konfidencev1alpha1.DeploymentTargetStatus{Conditions: []metav1.Condition{{
			Type: konfidencev1alpha1.DeploymentTargetReadyCondition, Status: metav1.ConditionTrue, Reason: "Ready",
		}}},
	}
	if remote {
		target.Spec.Parameters = &konfidencev1alpha1.Parameters{Kind: "Secret", Name: "remote-credentials"}
	}
	return target
}

func testReconciler(t *testing.T, remote bool, tasks ...*konfidencev1alpha1.TaskExecution) (
	*TaskExecutionReconciler, *testClusterProvider, client.Client, client.Client,
) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, konfidencev1alpha1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	objects := make([]client.Object, 0, 1+len(tasks))
	objects = append(objects, testTarget(remote))
	for _, task := range tasks {
		objects = append(objects, task)
	}
	local := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&konfidencev1alpha1.TaskExecution{}).
		WithObjects(objects...).Build()
	remoteClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	provider := &testClusterProvider{local: local, remote: remoteClient}
	return &TaskExecutionReconciler{
		Client: local, Scheme: scheme, ClientProvider: provider, Recorder: events.NewFakeRecorder(20),
	}, provider, local, remoteClient
}

func reconcileTask(t *testing.T, r *TaskExecutionReconciler, name string) (ctrl.Result, error) {
	t.Helper()
	return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: taskNamespace, Name: name}})
}

func fetchTask(t *testing.T, c client.Client, name string) *konfidencev1alpha1.TaskExecution {
	t.Helper()
	task := &konfidencev1alpha1.TaskExecution{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: taskNamespace, Name: name}, task))
	return task
}

func TestTaskExecutionUsesSelectedClusterAndObservesOnRestart(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "remote"}[remote], func(t *testing.T) {
			task := testTask("migrate")
			r, provider, local, remoteClient := testReconciler(t, remote, task)
			for i := 0; i < 3; i++ {
				_, err := reconcileTask(t, r, task.Name)
				require.NoError(t, err)
			}
			destination := local
			other := remoteClient
			if remote {
				destination, other = remoteClient, local
			}
			job := &batchv1.Job{}
			require.NoError(t, destination.Get(t.Context(), jobKey(task), job))
			require.Error(t, other.Get(t.Context(), jobKey(task), &batchv1.Job{}))
			require.Empty(t, job.OwnerReferences, "cross-cluster owner references must not be used")
			jobs := &batchv1.JobList{}
			require.NoError(t, destination.List(t.Context(), jobs))
			require.Len(t, jobs.Items, 1, "reconciliation must not create duplicate Jobs")
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			require.NoError(t, destination.Status().Update(t.Context(), job))
			// A new reconciler has no event history or in-memory job state.
			restarted := &TaskExecutionReconciler{
				Client: local, Scheme: r.Scheme, ClientProvider: provider, Recorder: events.NewFakeRecorder(20),
			}
			_, err := reconcileTask(t, restarted, task.Name)
			require.NoError(t, err)
			require.True(t, meta.IsStatusConditionTrue(fetchTask(t, local, task.Name).Status.Conditions, konfidencev1alpha1.TaskSucceeded))
		})
	}
}

func TestTaskExecutionFailureAndMissingTargetAreVisible(t *testing.T) {
	task := testTask("failed")
	r, _, local, remoteClient := testReconciler(t, true, task)
	require.NoError(t, local.Delete(t.Context(), testTarget(true)))
	_, err := reconcileTask(t, r, task.Name)
	require.NoError(t, err) // first reconcile installs finalizer
	_, err = reconcileTask(t, r, task.Name)
	require.Error(t, err)
	require.False(t, meta.IsStatusConditionTrue(fetchTask(t, local, task.Name).Status.Conditions, konfidencev1alpha1.TaskPending))
	require.Error(t, remoteClient.Get(t.Context(), jobKey(task), &batchv1.Job{}))
	require.NoError(t, local.Create(t.Context(), testTarget(true)))
	for i := 0; i < 2; i++ {
		_, err = reconcileTask(t, r, task.Name)
		require.NoError(t, err)
	}
	job := &batchv1.Job{}
	require.NoError(t, remoteClient.Get(t.Context(), jobKey(task), job))
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, remoteClient.Status().Update(t.Context(), job))
	_, err = reconcileTask(t, r, task.Name)
	require.NoError(t, err)
	require.True(t, meta.IsStatusConditionTrue(fetchTask(t, local, task.Name).Status.Conditions, konfidencev1alpha1.TaskFailed))
}

func TestTaskExecutionCleanupWaitsForRemoteAccessAndDeletion(t *testing.T) {
	task := testTask("cleanup")
	r, provider, local, remoteClient := testReconciler(t, true, task)
	for i := 0; i < 2; i++ {
		_, err := reconcileTask(t, r, task.Name)
		require.NoError(t, err)
	}
	require.NoError(t, local.Delete(t.Context(), fetchTask(t, local, task.Name)))
	provider.remoteError = errors.New("credentials revoked")
	_, err := reconcileTask(t, r, task.Name)
	require.ErrorContains(t, err, "credentials revoked")
	require.True(t, containsFinalizer(fetchTask(t, local, task.Name)))
	provider.remoteError = nil // rotated credentials become usable again
	result, err := reconcileTask(t, r, task.Name)
	require.NoError(t, err)
	require.NotZero(t, result.RequeueAfter)
	require.True(t, containsFinalizer(fetchTask(t, local, task.Name)))
	require.Error(t, remoteClient.Get(t.Context(), jobKey(task), &batchv1.Job{}))
	_, err = reconcileTask(t, r, task.Name)
	require.NoError(t, err)
	require.Error(t, local.Get(t.Context(), client.ObjectKeyFromObject(task), &konfidencev1alpha1.TaskExecution{}))
}

func TestTaskExecutionRecoversAfterCredentialsRotate(t *testing.T) {
	task := testTask("rotate")
	r, provider, local, remoteClient := testReconciler(t, true, task)
	for i := 0; i < 2; i++ {
		_, err := reconcileTask(t, r, task.Name)
		require.NoError(t, err)
	}
	provider.remoteError = errors.New("credentials revoked")
	_, err := reconcileTask(t, r, task.Name)
	require.ErrorContains(t, err, "credentials revoked")
	require.False(t, meta.IsStatusConditionTrue(fetchTask(t, local, task.Name).Status.Conditions, konfidencev1alpha1.TaskPending))
	provider.remoteError = nil
	job := &batchv1.Job{}
	require.NoError(t, remoteClient.Get(t.Context(), jobKey(task), job))
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, remoteClient.Status().Update(t.Context(), job))
	_, err = reconcileTask(t, r, task.Name)
	require.NoError(t, err)
	require.True(t, meta.IsStatusConditionTrue(fetchTask(t, local, task.Name).Status.Conditions, konfidencev1alpha1.TaskSucceeded))
	jobs := &batchv1.JobList{}
	require.NoError(t, remoteClient.List(t.Context(), jobs))
	require.Len(t, jobs.Items, 1)
}

func TestTaskExecutionDistinctTasksAndAmbiguousTargets(t *testing.T) {
	first, second := testTask("one"), testTask("two")
	r, _, local, remoteClient := testReconciler(t, true, first, second)
	require.NoError(t, local.Create(t.Context(), &konfidencev1alpha1.DeploymentTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: taskNamespace},
		Spec: konfidencev1alpha1.DeploymentTargetSpec{
			ArtifactType: first.Spec.ArtifactType,
		},
		Status: testTarget(false).Status,
	}))
	_, err := reconcileTask(t, r, first.Name)
	require.NoError(t, err)
	_, err = reconcileTask(t, r, first.Name)
	require.ErrorContains(t, err, "multiple Ready")
	require.Error(t, remoteClient.Get(t.Context(), jobKey(first), &batchv1.Job{}))
	require.NoError(t, local.Delete(t.Context(), &konfidencev1alpha1.DeploymentTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: taskNamespace},
	}))
	for _, task := range []*konfidencev1alpha1.TaskExecution{first, second} {
		for i := 0; i < 2; i++ {
			_, err = reconcileTask(t, r, task.Name)
			require.NoError(t, err)
		}
		require.NoError(t, remoteClient.Get(t.Context(), jobKey(task), &batchv1.Job{}))
	}
	require.NotEqual(t, jobKey(first), jobKey(second))
}
