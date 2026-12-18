package controller

import (
	"context"
	"fmt"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/deploymenttarget"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

var _ = Describe("Stage route lifecycle across artifact types", func() {
	const (
		namespace        = "default"
		remoteContext    = "remote"
		helmArtifactType = "helm.konfidence.cloud"
	)

	remoteSecret := func(name string) *corev1.Secret {
		data, err := clientcmd.Write(clientcmdapi.Config{
			Clusters: map[string]*clientcmdapi.Cluster{remoteContext: {
				Server: cfg.Host, CertificateAuthorityData: cfg.CAData,
			}},
			AuthInfos: map[string]*clientcmdapi.AuthInfo{remoteContext: {
				ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData,
			}},
			Contexts:       map[string]*clientcmdapi.Context{remoteContext: {Cluster: remoteContext, AuthInfo: remoteContext}},
			CurrentContext: remoteContext,
		})
		Expect(err).NotTo(HaveOccurred())
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: map[string][]byte{"value": data}}
	}

	target := func(name, artifactType, secret string) *konfidencev1alpha1.DeploymentTarget {
		t := &konfidencev1alpha1.DeploymentTarget{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       konfidencev1alpha1.DeploymentTargetSpec{ArtifactType: konfidencev1alpha1.ArtifactType(artifactType)},
		}
		if secret != "" {
			t.Spec.Parameters = &konfidencev1alpha1.Parameters{Kind: "Secret", Name: secret}
		}
		meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
			Type: konfidencev1alpha1.DeploymentTargetReadyCondition, Status: metav1.ConditionTrue, Reason: "Ready",
		})
		return t
	}

	routeResult := func(name string) konfidencev1alpha1.DeploymentResult {
		return konfidencev1alpha1.DeploymentResult{
			Name: name, Type: "http-k8s-service",
			Spec: runtime.RawExtension{Raw: []byte(fmt.Sprintf(
				`{"Namespace":"default","K8sName":%q,"ServicePorts":[{"name":"http","port":80,"protocol":"TCP"}],"IngressExposedPortName":"http"}`, name,
			))},
		}
	}

	It("applies complete rules through different Secrets for the same cluster, then cleans up on an empty flip", func() {
		ctx := context.Background()
		const stageName = "multi-target-stage"
		routeKey := types.NamespacedName{Name: StageRouteName(stageName), Namespace: namespace}
		DeferCleanup(func() {
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &gwapiv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: routeKey.Name, Namespace: routeKey.Namespace},
			}))
		})
		stage := &konfidencev1alpha1.Stage{ObjectMeta: metav1.ObjectMeta{Name: stageName, Namespace: namespace}}
		vd := &konfidencev1alpha1.VectorDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "full-vector", Namespace: namespace},
			Status:     konfidencev1alpha1.VectorDeploymentStatus{ResultingVectorData: &konfidencev1alpha1.LocalObjectReference{Name: "full-vector-data"}},
		}
		vectorData := &konfidencev1alpha1.VectorData{
			ObjectMeta: metav1.ObjectMeta{Name: "full-vector-data", Namespace: namespace},
			Spec: konfidencev1alpha1.VectorDataSpec{DeploymentResults: map[string]konfidencev1alpha1.ComponentDeploymentResults{
				"helm": {routeResult("helm-service")}, "kustomize": {routeResult("kustomize-service")},
			}},
		}
		activation := &konfidencev1alpha1.VectorActivation{
			ObjectMeta: metav1.ObjectMeta{Name: "full-activation", Namespace: namespace},
			Spec: konfidencev1alpha1.VectorActivationSpec{
				Stage: stageName, VectorDeployment: vd.Name,
				ArtifactTypes: []konfidencev1alpha1.ArtifactType{helmArtifactType, "kustomize.konfidence.cloud"},
			},
		}
		execution := &konfidencev1alpha1.ActivationTaskExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "full-execution", Namespace: namespace},
			Spec:       konfidencev1alpha1.ActivationTaskExecutionSpec{VectorActivation: activation.Name},
		}
		local := fake.NewClientBuilder().WithScheme(reconcileScheme).WithObjects(stage, vd, vectorData, activation, execution,
			target("helm-target", helmArtifactType, "secret-helm"),
			target("kustomize-target", "kustomize.konfidence.cloud", "secret-kustomize"),
			remoteSecret("secret-helm"), remoteSecret("secret-kustomize")).
			WithStatusSubresource(execution).Build()
		provider, err := deploymenttarget.NewKubernetesClientProvider(local, local)
		Expect(err).NotTo(HaveOccurred())
		reconciler := &ActivationTaskExecutionReconciler{
			Client: local, Scheme: reconcileScheme, Recorder: events.NewFakeRecorder(10), ClientProvider: provider,
		}
		_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(execution)})
		Expect(err).NotTo(HaveOccurred())
		route := &gwapiv1.HTTPRoute{}
		Expect(k8sClient.Get(ctx, routeKey, route)).To(Succeed())
		Expect(route.Spec.Rules).To(HaveLen(2))
		Expect(route.Spec.Rules[0].Matches[0].Headers[1].Value).To(Equal("helm-service"))
		Expect(route.Spec.Rules[1].Matches[0].Headers[1].Value).To(Equal("kustomize-service"))
		Expect(route.Spec.Rules[0].Filters[0].RequestHeaderModifier.Set[0].Value).To(Equal(vectorData.Name))
		Expect(local.Get(ctx, client.ObjectKeyFromObject(stage), stage)).To(Succeed())
		names, err := recordedRouteTargets(stage)
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(ConsistOf(konfidencev1alpha1.ArtifactType(helmArtifactType), konfidencev1alpha1.ArtifactType("kustomize.konfidence.cloud")))
		Expect(controllerutil.ContainsFinalizer(stage, stageRouteFinalizer)).To(BeTrue())

		// A later vector only uses a local target. The two previously recorded
		// artifact types must be cleaned up before this new route is applied.
		Expect(local.Delete(ctx, target("helm-target", helmArtifactType, "secret-helm"))).To(Succeed())
		localTarget := target("local-target", helmArtifactType, "")
		Expect(local.Create(ctx, localTarget)).To(Succeed())
		localVector := &konfidencev1alpha1.VectorDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "local-vector", Namespace: namespace},
			Status:     konfidencev1alpha1.VectorDeploymentStatus{ResultingVectorData: &konfidencev1alpha1.LocalObjectReference{Name: "local-vector-data"}},
		}
		localData := &konfidencev1alpha1.VectorData{
			ObjectMeta: metav1.ObjectMeta{Name: "local-vector-data", Namespace: namespace},
			Spec: konfidencev1alpha1.VectorDataSpec{DeploymentResults: map[string]konfidencev1alpha1.ComponentDeploymentResults{
				"local": {routeResult("local-service")},
			}},
		}
		localActivation := &konfidencev1alpha1.VectorActivation{
			ObjectMeta: metav1.ObjectMeta{Name: "local-activation", Namespace: namespace},
			Spec: konfidencev1alpha1.VectorActivationSpec{
				Stage: stageName, VectorDeployment: localVector.Name,
				ArtifactTypes: []konfidencev1alpha1.ArtifactType{helmArtifactType},
			},
		}
		localExecution := &konfidencev1alpha1.ActivationTaskExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "local-execution", Namespace: namespace},
			Spec:       konfidencev1alpha1.ActivationTaskExecutionSpec{VectorActivation: localActivation.Name},
		}
		Expect(local.Create(ctx, localVector)).To(Succeed())
		Expect(local.Create(ctx, localData)).To(Succeed())
		Expect(local.Create(ctx, localActivation)).To(Succeed())
		Expect(local.Create(ctx, localExecution)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(localExecution)})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, routeKey, route))).To(BeTrue())
		Expect(local.Get(ctx, routeKey, route)).To(Succeed())
		Expect(route.Spec.Rules).To(HaveLen(1))
		Expect(route.Spec.Rules[0].Matches[0].Headers[1].Value).To(Equal("local-service"))
		Expect(route.Spec.Rules[0].Filters[0].RequestHeaderModifier.Set[0].Value).To(Equal(localData.Name))
		Expect(local.Get(ctx, client.ObjectKeyFromObject(stage), stage)).To(Succeed())
		names, err = recordedRouteTargets(stage)
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(Equal([]konfidencev1alpha1.ArtifactType{helmArtifactType}))

		empty := &konfidencev1alpha1.VectorDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-vector", Namespace: namespace},
			Status:     konfidencev1alpha1.VectorDeploymentStatus{ResultingVectorData: &konfidencev1alpha1.LocalObjectReference{Name: "empty-vector-data"}},
		}
		emptyData := &konfidencev1alpha1.VectorData{ObjectMeta: metav1.ObjectMeta{Name: "empty-vector-data", Namespace: namespace}}
		next := &konfidencev1alpha1.VectorActivation{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-activation", Namespace: namespace},
			Spec:       konfidencev1alpha1.VectorActivationSpec{Stage: stageName, VectorDeployment: empty.Name},
		}
		nextExecution := &konfidencev1alpha1.ActivationTaskExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-execution", Namespace: namespace},
			Spec:       konfidencev1alpha1.ActivationTaskExecutionSpec{VectorActivation: next.Name},
		}
		Expect(local.Create(ctx, empty)).To(Succeed())
		Expect(local.Create(ctx, emptyData)).To(Succeed())
		Expect(local.Create(ctx, next)).To(Succeed())
		Expect(local.Create(ctx, nextExecution)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nextExecution)})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, routeKey, route))).To(BeTrue())
		Expect(apierrors.IsNotFound(local.Get(ctx, routeKey, route))).To(BeTrue())
		Expect(local.Get(ctx, client.ObjectKeyFromObject(stage), stage)).To(Succeed())
		names, err = recordedRouteTargets(stage)
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(BeEmpty())
	})

	DescribeTable("releases the finalizer on Stage deletion", func(ready bool) {
		ctx := context.Background()
		name := "deleting-unready-stage"
		if ready {
			name = "deleting-ready-stage"
		}
		stage := &konfidencev1alpha1.Stage{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
		controllerutil.AddFinalizer(stage, stageRouteFinalizer)
		Expect(setRecordedRouteTargets(stage, []konfidencev1alpha1.ArtifactType{helmArtifactType})).To(Succeed())
		remoteTarget := target("remote-target", helmArtifactType, "remote-secret")
		if !ready {
			remoteTarget.Status.Conditions = nil // Unready targets are treated as absent.
		}
		local := fake.NewClientBuilder().WithScheme(reconcileScheme).WithObjects(stage,
			remoteTarget, remoteSecret("remote-secret")).Build()
		route := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: StageRouteName(stage.Name), Namespace: namespace}}
		Expect(k8sClient.Create(ctx, route)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, route)) })
		Expect(local.Delete(ctx, stage)).To(Succeed())
		provider, err := deploymenttarget.NewKubernetesClientProvider(local, local)
		Expect(err).NotTo(HaveOccurred())
		cleanup := &StageRouteCleanupReconciler{Client: local, Scheme: reconcileScheme, ClientProvider: provider}
		_, err = cleanup.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stage)})
		Expect(err).NotTo(HaveOccurred())
		err = k8sClient.Get(ctx, client.ObjectKeyFromObject(route), route)
		if ready {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(apierrors.IsNotFound(local.Get(ctx, client.ObjectKeyFromObject(stage), stage))).To(BeTrue())
	},
		Entry("after deleting the route through a ready target", true),
		Entry("without deleting through an unready target", false),
	)

	It("releases the finalizer if a recorded DeploymentTarget was removed", func() {
		ctx := context.Background()
		stage := &konfidencev1alpha1.Stage{ObjectMeta: metav1.ObjectMeta{Name: "missing-target-stage", Namespace: namespace}}
		controllerutil.AddFinalizer(stage, stageRouteFinalizer)
		Expect(setRecordedRouteTargets(stage, []konfidencev1alpha1.ArtifactType{"removed.konfidence.cloud"})).To(Succeed())
		local := fake.NewClientBuilder().WithScheme(reconcileScheme).WithObjects(stage).Build()
		Expect(local.Delete(ctx, stage)).To(Succeed())
		provider, err := deploymenttarget.NewKubernetesClientProvider(local, local)
		Expect(err).NotTo(HaveOccurred())
		cleanup := &StageRouteCleanupReconciler{Client: local, Scheme: reconcileScheme, ClientProvider: provider}
		_, err = cleanup.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stage)})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(local.Get(ctx, client.ObjectKeyFromObject(stage), stage))).To(BeTrue())
	})

	It("retries cleanup when a recorded target still exists but credentials are missing", func() {
		ctx := context.Background()
		stage := &konfidencev1alpha1.Stage{ObjectMeta: metav1.ObjectMeta{Name: "retry-cleanup-stage", Namespace: namespace}}
		controllerutil.AddFinalizer(stage, stageRouteFinalizer)
		Expect(setRecordedRouteTargets(stage, []konfidencev1alpha1.ArtifactType{helmArtifactType})).To(Succeed())
		local := fake.NewClientBuilder().WithScheme(reconcileScheme).WithObjects(stage,
			target("retry-target", helmArtifactType, "retry-secret")).Build()
		Expect(local.Delete(ctx, stage)).To(Succeed())
		provider, err := deploymenttarget.NewKubernetesClientProvider(local, local)
		Expect(err).NotTo(HaveOccurred())
		cleanup := &StageRouteCleanupReconciler{Client: local, Scheme: reconcileScheme, ClientProvider: provider}
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stage)}
		_, err = cleanup.Reconcile(ctx, request)
		Expect(err).To(HaveOccurred())
		Expect(local.Get(ctx, client.ObjectKeyFromObject(stage), stage)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(stage, stageRouteFinalizer)).To(BeTrue())

		Expect(local.Create(ctx, remoteSecret("retry-secret"))).To(Succeed())
		_, err = cleanup.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(local.Get(ctx, client.ObjectKeyFromObject(stage), stage))).To(BeTrue())
	})
})
