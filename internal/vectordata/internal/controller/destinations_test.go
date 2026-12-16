package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type destinationClients struct {
	local  client.Client
	remote client.Client
	other  client.Client
	fail   bool
}

const (
	vectorDataTestNamespace = "default"
	httpK8sServiceType      = "http-k8s-service"
)

func (p *destinationClients) ClientForTarget(_ context.Context, target *konfidencev1alpha1.DeploymentTarget) (client.Client, error) {
	if target.Spec.Parameters == nil {
		return p.local, nil
	}
	if p.fail {
		return nil, errors.New("remote unavailable")
	}
	if p.other != nil && target.Spec.Parameters.Name == "other" {
		return p.other, nil
	}
	return p.remote, nil
}

func testTarget(name string, artifactType konfidencev1alpha1.ArtifactType, secret string, ready bool) *konfidencev1alpha1.DeploymentTarget {
	target := &konfidencev1alpha1.DeploymentTarget{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: vectorDataTestNamespace},
		Spec:       konfidencev1alpha1.DeploymentTargetSpec{ArtifactType: artifactType},
	}
	if secret != "" {
		target.Spec.Parameters = &konfidencev1alpha1.Parameters{Kind: "Secret", Name: secret}
	}
	if ready {
		target.Status.Conditions = []metav1.Condition{{Type: konfidencev1alpha1.DeploymentTargetReadyCondition, Status: metav1.ConditionTrue}}
	}
	return target
}

func TestVectorDataMultipleTargetsAndCleanup(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vd := newVectorData("multi-target", `{"enabled":true}`, `null`, nil)
	vd.Spec.ArtifactTypes = []konfidencev1alpha1.ArtifactType{internal.ArtifactTypeHelm, internal.ArtifactTypeKustomize}
	local := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(vd).WithObjects(vd,
		testTarget("helm", internal.ArtifactTypeHelm, "runtime", true),
		testTarget("kustomize", internal.ArtifactTypeKustomize, "runtime", true),
	).Build()
	remote := fake.NewClientBuilder().WithScheme(scheme).Build()
	provider := &destinationClients{local: local, remote: remote}
	r := &VectorDataReconciler{Client: local, ClientProvider: provider, Recorder: events.NewFakeRecorder(10)}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: vd.Namespace, Name: vd.Name}}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	cmKey := types.NamespacedName{Namespace: vd.Namespace, Name: ConfigMapPrefix + vd.Name}
	cm := &corev1.ConfigMap{}
	if err := remote.Get(ctx, cmKey, cm); err != nil {
		t.Fatalf("remote ConfigMap: %v", err)
	}
	if cm.Data[FeaturesConfigKey] != `{"enabled":true}` {
		t.Errorf("remote features: %q", cm.Data[FeaturesConfigKey])
	}
	if !apierrors.IsNotFound(local.Get(ctx, cmKey, &corev1.ConfigMap{})) {
		t.Error("unexpected local ConfigMap")
	}
	got := &konfidencev1alpha1.VectorData{}
	if err := local.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Annotations) != 0 {
		t.Fatalf("unexpected destination tracking: %v", got.Annotations)
	}
	if !got.Status.DeployerReports[string(internal.ArtifactTypeHelm)].Ready ||
		!got.Status.DeployerReports[string(internal.ArtifactTypeKustomize)].Ready {
		t.Fatalf("missing per-type readiness: %+v", got.Status.DeployerReports)
	}
	// An unavailable current destination keeps deletion pending.
	if err := local.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := local.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	provider.fail = true
	if _, err := r.handleDeletion(ctx, got, logr.Discard()); err == nil {
		t.Fatal("expected teardown to retain the finalizer while remote is unavailable")
	}
	if err := local.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(got, VectorDataFinalizer) {
		t.Fatal("finalizer removed before remote cleanup")
	}
	provider.fail = false
	if _, err := r.handleDeletion(ctx, got, logr.Discard()); err != nil {
		t.Fatal(err)
	}
	if !apierrors.IsNotFound(remote.Get(ctx, cmKey, &corev1.ConfigMap{})) {
		t.Error("remote ConfigMap survived deletion")
	}
}

func TestVectorDataAppliesUnfilteredResultsToLocalAndRemote(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vd := newVectorData("both-clusters", `{"enabled":true}`, `null`,
		map[string]konfidencev1alpha1.ComponentDeploymentResults{
			"example/helm":      {{Name: "helm", Type: httpK8sServiceType, Spec: runtime.RawExtension{Raw: []byte(`{}`)}}},
			"example/kustomize": {{Name: "kustomize", Type: httpK8sServiceType, Spec: runtime.RawExtension{Raw: []byte(`{}`)}}},
		})
	vd.Spec.ArtifactTypes = []konfidencev1alpha1.ArtifactType{internal.ArtifactTypeHelm, internal.ArtifactTypeKustomize}
	local := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(vd).WithObjects(vd,
		testTarget("helm-local", internal.ArtifactTypeHelm, "", true),
		testTarget("kustomize-remote", internal.ArtifactTypeKustomize, "remote", true),
		testTarget("not-ready", internal.ArtifactTypeHelm, "ignored", false),
	).Build()
	remote := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &VectorDataReconciler{
		Client: local, ClientProvider: &destinationClients{local: local, remote: remote},
		Recorder: events.NewFakeRecorder(10),
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: vd.Namespace, Name: vd.Name}}); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: vd.Namespace, Name: ConfigMapPrefix + vd.Name}
	for _, c := range []client.Client{local, remote} {
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, key, cm); err != nil {
			t.Fatal(err)
		}
		for _, component := range []string{"helm", "kustomize"} {
			if _, ok := cm.Data[DeploymentResultsPrefix+component+JSONSuffix]; !ok {
				t.Errorf("missing %s result in ConfigMap", component)
			}
		}
	}
	got := &konfidencev1alpha1.VectorData{}
	if err := local.Get(ctx, types.NamespacedName{Namespace: vd.Namespace, Name: vd.Name}, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Annotations) != 0 {
		t.Fatalf("unexpected destination tracking: %v", got.Annotations)
	}
}

func TestVectorDataUsesCurrentTargetAndKeepsDeletionPendingWithoutIt(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vd := newVectorData("changed-target", `{"enabled":true}`, `null`, nil)
	target := testTarget("helm", internal.ArtifactTypeHelm, "runtime", true)
	local := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(vd).WithObjects(vd, target).Build()
	first := fake.NewClientBuilder().WithScheme(scheme).Build()
	second := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &VectorDataReconciler{
		Client: local, ClientProvider: &destinationClients{local: local, remote: first, other: second},
		Recorder: events.NewFakeRecorder(10),
	}
	key := client.ObjectKeyFromObject(vd)
	req := ctrl.Request{NamespacedName: key}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	cmKey := types.NamespacedName{Namespace: vd.Namespace, Name: ConfigMapPrefix + vd.Name}
	if err := first.Get(ctx, cmKey, &corev1.ConfigMap{}); err != nil {
		t.Fatal(err)
	}
	if err := local.Get(ctx, client.ObjectKeyFromObject(target), target); err != nil {
		t.Fatal(err)
	}
	target.Spec.Parameters.Name = "other"
	if err := local.Update(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := second.Get(ctx, cmKey, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("new destination was not reconciled: %v", err)
	}
	if err := first.Get(ctx, cmKey, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("old destination should be left alone: %v", err)
	}
	got := &konfidencev1alpha1.VectorData{}
	if err := local.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Annotations) != 0 {
		t.Fatalf("recorded former destination: %v", got.Annotations)
	}
	if err := local.Delete(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := local.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := local.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.handleDeletion(ctx, got, logr.Discard()); err == nil {
		t.Fatal("expected missing target to block deletion")
	}
	if err := local.Get(ctx, key, got); err != nil || !controllerutil.ContainsFinalizer(got, VectorDataFinalizer) {
		t.Fatalf("finalizer removed without a current target: %v", err)
	}
	restored := testTarget("helm", internal.ArtifactTypeHelm, "other", true)
	if err := local.Create(ctx, restored); err != nil {
		t.Fatal(err)
	}
	if _, err := r.handleDeletion(ctx, got, logr.Discard()); err != nil {
		t.Fatal(err)
	}
	if !apierrors.IsNotFound(second.Get(ctx, cmKey, &corev1.ConfigMap{})) {
		t.Fatal("current destination was not cleaned up")
	}
	if err := first.Get(ctx, cmKey, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("former destination should not be cleaned up: %v", err)
	}
}
