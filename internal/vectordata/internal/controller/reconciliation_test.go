package controller

import (
	"context"
	"testing"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestVectorDataSelectionRepairAndReports(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vd := newVectorData("selected", `{"enabled":true}`, `null`, nil)
	vd.UID = "vector-uid"
	vd.Status.DeployerReports = map[string]konfidencev1alpha1.DeployerReadinessStatus{
		"other.example.com": {Ready: true, Reason: "OtherDeployer"},
	}
	vd.Status.Conditions = []metav1.Condition{{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: "Core", Message: "aggregated",
		LastTransitionTime: metav1.Now(),
	}}
	local := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(vd).WithObjects(vd,
		testTarget("helm", internal.ArtifactTypeHelm, "selected-cluster", true),
		testTarget("unrelated", internal.ArtifactTypeKustomize, "other-cluster", true),
	).Build()
	remote := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &VectorDataReconciler{
		Client: local, ClientProvider: &destinationClients{local: local, remote: remote},
		Recorder: events.NewFakeRecorder(10),
	}
	key := types.NamespacedName{Namespace: vd.Namespace, Name: vd.Name}
	req := ctrl.Request{NamespacedName: key}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	cmKey := types.NamespacedName{Namespace: vd.Namespace, Name: ConfigMapPrefix + vd.Name}
	cm := &corev1.ConfigMap{}
	if err := remote.Get(ctx, cmKey, cm); err != nil {
		t.Fatal(err)
	}
	if err := local.Get(ctx, cmKey, &corev1.ConfigMap{}); err == nil {
		t.Fatal("materialized on unrelated local cluster")
	}
	got := &konfidencev1alpha1.VectorData{}
	if err := local.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if !got.Status.DeployerReports[string(internal.ArtifactTypeHelm)].Ready ||
		got.Status.DeployerReports["other.example.com"].Reason != "OtherDeployer" ||
		got.Status.Conditions[0].Reason != "Core" {
		t.Fatalf("readiness reports or core condition lost: %+v", got.Status)
	}
	transition := got.Status.DeployerReports[string(internal.ArtifactTypeHelm)].LastTransitionTime
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := local.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if !got.Status.DeployerReports[string(internal.ArtifactTypeHelm)].LastTransitionTime.Time.Equal(transition.Time) {
		t.Fatal("unchanged readiness reset transition time")
	}

	// A same-UID copy with altered data is not ready; delete it and rebuild
	// from the immutable VectorData on the next reconciliation.
	cm.Data[FeaturesConfigKey] = `{"wrong":true}`
	if err := remote.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := local.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.DeployerReports[string(internal.ArtifactTypeHelm)].Ready {
		t.Fatal("reported ready for mismatched ConfigMap")
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := remote.Get(ctx, cmKey, cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data[FeaturesConfigKey] != `{"enabled":true}` {
		t.Fatalf("snapshot was not repaired: %q", cm.Data[FeaturesConfigKey])
	}
	if err := local.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if !got.Status.DeployerReports[string(internal.ArtifactTypeHelm)].Ready {
		t.Fatal("readiness not restored")
	}
}

func TestVectorDataDoesNotReplaceForeignConfigMap(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vd := newVectorData("foreign", `{}`, `{}`, nil)
	vd.UID = "owned"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: ConfigMapPrefix + vd.Name, Namespace: vd.Namespace,
			Labels: map[string]string{labelVectorDataUID: "someone-else"},
		},
	}
	local := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(vd).WithObjects(vd,
		testTarget("helm", internal.ArtifactTypeHelm, "", true), cm).Build()
	r := &VectorDataReconciler{
		Client: local, ClientProvider: &destinationClients{local: local},
		Recorder: events.NewFakeRecorder(10),
	}
	key := types.NamespacedName{Namespace: vd.Namespace, Name: vd.Name}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
		t.Fatal("expected ownership conflict")
	}
	preserved := &corev1.ConfigMap{}
	if err := local.Get(ctx, types.NamespacedName{Namespace: cm.Namespace, Name: cm.Name}, preserved); err != nil ||
		preserved.Labels[labelVectorDataUID] != "someone-else" {
		t.Fatalf("foreign ConfigMap changed: %v, %v", preserved, err)
	}
	got := &konfidencev1alpha1.VectorData{}
	if err := local.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.DeployerReports[string(internal.ArtifactTypeHelm)].Ready {
		t.Fatal("reported ready despite ownership conflict")
	}
}

func TestVectorDataDoesNotProvisionForUnrelatedArtifactTypes(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vd := newVectorData("unrelated", `{}`, `{}`, nil)
	vd.Spec.ArtifactTypes = []konfidencev1alpha1.ArtifactType{"other.example.com"}
	local := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(vd).WithObjects(vd,
		testTarget("helm", internal.ArtifactTypeHelm, "", true)).Build()
	r := &VectorDataReconciler{
		Client: local, ClientProvider: &destinationClients{local: local},
		Recorder: events.NewFakeRecorder(10),
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: vd.Namespace, Name: vd.Name}}); err != nil {
		t.Fatal(err)
	}
	got := &konfidencev1alpha1.VectorData{}
	if err := local.Get(ctx, client.ObjectKeyFromObject(vd), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Finalizers) != 0 || len(got.Status.DeployerReports) != 0 {
		t.Fatalf("unrelated VectorData was claimed: %+v", got)
	}
	if err := local.Get(ctx, types.NamespacedName{Namespace: vd.Namespace, Name: ConfigMapPrefix + vd.Name}, &corev1.ConfigMap{}); err == nil {
		t.Fatal("materialized unrelated VectorData")
	}
}
