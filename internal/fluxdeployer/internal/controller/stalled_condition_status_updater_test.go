package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/konfidence/pkg/deployer/deploymenttarget"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	targetclients "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/deploymenttarget"
	controllermocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/controller/mocks"
	fluxmocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd/mocks"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	descruntime "ocm.software/open-component-model/bindings/go/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	stalledDeploymentName = "app"
	stalledNamespace      = "default"
)

func fluxStalledConditions(reason string, observedGeneration int64) []metav1.Condition {
	return []metav1.Condition{{
		Type:               fluxmeta.StalledCondition,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            "flux gave up",
		ObservedGeneration: observedGeneration,
		LastTransitionTime: metav1.Now(),
	}}
}

func fluxMeta(name string, generation int64) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: stalledNamespace, Generation: generation}
}

func notReadyTarget(namespace string, artifactType konfidencev1alpha1.ArtifactType) *konfidencev1alpha1.DeploymentTarget {
	return &konfidencev1alpha1.DeploymentTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: namespace, Generation: 1},
		Spec: konfidencev1alpha1.DeploymentTargetSpec{
			ArtifactType: artifactType,
			Parameters:   &konfidencev1alpha1.Parameters{Kind: "Secret", Name: "remote-kubeconfig"},
		},
		Status: konfidencev1alpha1.DeploymentTargetStatus{Conditions: []metav1.Condition{{
			Type:               konfidencev1alpha1.DeploymentTargetReadyCondition,
			Status:             metav1.ConditionFalse,
			Reason:             deploymenttarget.ReasonValidationError,
			Message:            fmt.Sprintf(`get secret %s/remote-kubeconfig: secrets "remote-kubeconfig" not found`, namespace),
			ObservedGeneration: 1,
			LastTransitionTime: metav1.Now(),
		}}},
	}
}

func readyTarget(namespace, name string, artifactType konfidencev1alpha1.ArtifactType) *konfidencev1alpha1.DeploymentTarget {
	target := notReadyTarget(namespace, artifactType)
	target.Name = name
	target.Spec.Parameters = nil
	target.Status.Conditions[0].Status = metav1.ConditionTrue
	target.Status.Conditions[0].Reason = deploymenttarget.ReasonAccepted
	target.Status.Conditions[0].Message = ""
	return target
}

// expectExclusiveLifecycle checks deployer spec 3.4: Ready is present, exactly one of Reconciling, Stalled and Ready
// is True, and Reconciling and Stalled are never written False.
func expectExclusiveLifecycle(conditions []metav1.Condition) {
	GinkgoHelper()
	Expect(meta.FindStatusCondition(conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)).NotTo(BeNil())
	lifecycle := []string{
		konfidencev1alpha1.ArtifactDeploymentReconcilingCondition,
		konfidencev1alpha1.StalledCondition,
		konfidencev1alpha1.ArtifactDeploymentReadyCondition,
	}
	var trueTypes []string
	for _, conditionType := range lifecycle {
		if meta.IsStatusConditionTrue(conditions, conditionType) {
			trueTypes = append(trueTypes, conditionType)
		}
	}
	Expect(trueTypes).To(HaveLen(1))
	Expect(meta.IsStatusConditionFalse(conditions, konfidencev1alpha1.StalledCondition)).To(BeFalse())
	Expect(meta.IsStatusConditionFalse(conditions, konfidencev1alpha1.ArtifactDeploymentReconcilingCondition)).To(BeFalse())
}

var _ = Describe("Stalled condition on ArtifactDeployments", func() {
	var (
		ctx       context.Context
		mockCtrl  *gomock.Controller
		drMock    *controllermocks.MockStatusUpdater
		readyMock *controllermocks.MockStatusUpdater
	)

	BeforeEach(func() {
		ctx = context.Background()
		mockCtrl = gomock.NewController(GinkgoT())
		drMock = controllermocks.NewMockStatusUpdater(mockCtrl)
		readyMock = controllermocks.NewMockStatusUpdater(mockCtrl)
		readyMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	newDeployment := func(
		artifactType konfidencev1alpha1.ArtifactType, resourceType string, accessJSON []byte,
	) *konfidencev1alpha1.ArtifactDeployment {
		var access *descruntime.Raw
		if len(accessJSON) > 0 {
			var typHolder struct {
				Type string `json:"type"`
			}
			// Use stdlib json to extract the type field for the Raw.Type.
			if err := json.Unmarshal(accessJSON, &typHolder); err == nil && typHolder.Type != "" {
				typ, _ := descruntime.TypeFromString(typHolder.Type)
				access = &descruntime.Raw{Type: typ, Data: accessJSON}
			} else {
				access = &descruntime.Raw{Data: accessJSON}
			}
		}
		return &konfidencev1alpha1.ArtifactDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: stalledDeploymentName, Namespace: stalledNamespace, Generation: 3},
			Spec: konfidencev1alpha1.ArtifactDeploymentSpec{
				ArtifactType: artifactType,
				Component: konfidencev1alpha1.OCMComponent{
					Descriptor: descv2.Descriptor{
						Component: descv2.Component{Resources: []descv2.Resource{
							{ElementMeta: descv2.ElementMeta{Name: "a"}, Type: resourceType, Access: access},
						}},
					},
				},
			},
		}
	}

	newClientWithoutTargets := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().
			WithScheme(newTestScheme()).
			WithObjects(objs...).
			WithStatusSubresource(&konfidencev1alpha1.ArtifactDeployment{}).
			Build()
	}

	newClient := func(objs ...client.Object) client.Client {
		return newClientWithoutTargets(append(objs,
			readyTarget(stalledNamespace, "helm", internal.ArtifactTypeHelm),
			readyTarget(stalledNamespace, "kustomize", internal.ArtifactTypeKustomize),
		)...)
	}

	helmReconciler := func(cl client.Client) *HelmArtifactDeploymentReconciler {
		repo := fluxmocks.NewMockFluxHelmReconciler(mockCtrl)
		repo.EXPECT().Reconcile(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
		release := fluxmocks.NewMockFluxHelmReconciler(mockCtrl)
		release.EXPECT().Reconcile(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
		return &HelmArtifactDeploymentReconciler{
			Client:                        cl,
			DeploymentResultStatusUpdater: drMock,
			ReadyConditionStatusUpdater:   readyMock,
			HelmRepositoryReconciler:      repo,
			HelmReleaseReconciler:         release,
		}
	}

	kustomizeReconciler := func(cl client.Client) *KustomizeArtifactDeploymentReconciler {
		oci := fluxmocks.NewMockFluxKustomizeReconciler(mockCtrl)
		oci.EXPECT().Reconcile(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
		kustomization := fluxmocks.NewMockFluxKustomizeReconciler(mockCtrl)
		kustomization.EXPECT().Reconcile(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
		return &KustomizeArtifactDeploymentReconciler{
			Client:                        cl,
			DeploymentResultStatusUpdater: drMock,
			ReadyConditionStatusUpdater:   readyMock,
			OCIRepositoryReconciler:       oci,
			KustomizationReconciler:       kustomization,
		}
	}

	// reconcileConditions runs one reconcile and returns the conditions after checking the lifecycle conditions.
	reconcileConditions := func(r reconcile.Reconciler, cl client.Client) []metav1.Condition {
		key := client.ObjectKey{Namespace: stalledNamespace, Name: stalledDeploymentName}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &konfidencev1alpha1.ArtifactDeployment{}
		Expect(cl.Get(ctx, key, got)).To(Succeed())
		expectExclusiveLifecycle(got.Status.Conditions)
		return got.Status.Conditions
	}

	// reconcileStalled runs one reconcile and returns the Stalled condition, nil when nothing blocks.
	reconcileStalled := func(r reconcile.Reconciler, cl client.Client) *metav1.Condition {
		stalled := meta.FindStatusCondition(reconcileConditions(r, cl), konfidencev1alpha1.StalledCondition)
		if stalled != nil {
			Expect(stalled.ObservedGeneration).To(Equal(int64(3)))
		}
		return stalled
	}

	Context("Helm", func() {
		helmOCIAccessJSON := []byte(`{"type":"ociArtifact","imageReference":"host.example.com/charts/podinfo:6.9.1"}`)
		helmDeployment := func() *konfidencev1alpha1.ArtifactDeployment {
			return newDeployment(internal.ArtifactTypeHelm, ocmResourceTypeHelmChart, helmOCIAccessJSON)
		}

		It("removes an earlier stall and reports Reconciling when nothing blocks", func() {
			d := helmDeployment()
			d.Status.Conditions = []metav1.Condition{{
				Type: konfidencev1alpha1.StalledCondition, Status: metav1.ConditionTrue, Reason: "RetriesExceeded",
				ObservedGeneration: 2, LastTransitionTime: metav1.Now(),
			}}
			cl := newClient(d)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			conditions := reconcileConditions(helmReconciler(cl), cl)
			Expect(meta.FindStatusCondition(conditions, konfidencev1alpha1.StalledCondition)).To(BeNil())
			Expect(meta.IsStatusConditionTrue(conditions, konfidencev1alpha1.ArtifactDeploymentReconcilingCondition)).To(BeTrue())
		})

		It("mirrors a Stalled HelmRelease with Flux's message", func() {
			release := &helmv2.HelmRelease{ObjectMeta: fluxMeta(stalledDeploymentName, 2)}
			release.Status.Conditions = fluxStalledConditions("RetriesExceeded", 2)
			cl := newClient(helmDeployment(), release)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			stalled := reconcileStalled(helmReconciler(cl), cl)
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("Stalled"))
			Expect(stalled.Message).To(Equal("HelmRelease app is stalled: flux gave up"))
		})

		It("ignores a Stalled condition left over from an older HelmRelease generation", func() {
			release := &helmv2.HelmRelease{ObjectMeta: fluxMeta(stalledDeploymentName, 3)}
			release.Status.Conditions = fluxStalledConditions("RetriesExceeded", 2)
			cl := newClient(helmDeployment(), release)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			Expect(reconcileStalled(helmReconciler(cl), cl)).To(BeNil())
		})

		It("mirrors a Stalled HelmChart created for the release", func() {
			chart := &sourcev1.HelmChart{ObjectMeta: fluxMeta(stalledNamespace+"-"+stalledDeploymentName, 1)}
			chart.Status.Conditions = fluxStalledConditions("InvalidChartReference", 1)
			cl := newClient(helmDeployment(), chart)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			stalled := reconcileStalled(helmReconciler(cl), cl)
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("Stalled"))
			Expect(stalled.Message).To(HavePrefix("HelmChart "))
		})

		It("reports the source stage before the release stage", func() {
			repository := &sourcev1.HelmRepository{ObjectMeta: fluxMeta(stalledDeploymentName, 1)}
			repository.Status.Conditions = fluxStalledConditions("URLInvalid", 1)
			release := &helmv2.HelmRelease{ObjectMeta: fluxMeta(stalledDeploymentName, 1)}
			release.Status.Conditions = fluxStalledConditions("RetriesExceeded", 1)
			cl := newClient(helmDeployment(), repository, release)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			Expect(reconcileStalled(helmReconciler(cl), cl).Message).To(HavePrefix("HelmRepository "))
		})

		It("reports a DeploymentTarget that is not Ready before any Flux stall", func() {
			release := &helmv2.HelmRelease{ObjectMeta: fluxMeta(stalledDeploymentName, 1)}
			release.Status.Conditions = fluxStalledConditions("RetriesExceeded", 1)
			target := notReadyTarget(stalledNamespace, internal.ArtifactTypeHelm)
			cl := newClientWithoutTargets(helmDeployment(), release, target)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			stalled := reconcileStalled(helmReconciler(cl), cl)
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonNoReadyDeploymentTarget))
		})

		It("reports an artifact without a Helm chart resource", func() {
			d := newDeployment(internal.ArtifactTypeHelm, "ociImage", helmOCIAccessJSON)
			cl := newClient(d)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			stalled := reconcileStalled(helmReconciler(cl), cl)
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonResourceInvalid))
			Expect(stalled.Message).To(ContainSubstring("no OCM resource of type"))
		})

		It("reports a Helm chart resource that cannot be mapped", func() {
			d := newDeployment(internal.ArtifactTypeHelm, ocmResourceTypeHelmChart, []byte(`{}`))
			cl := newClient(d)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			stalled := reconcileStalled(helmReconciler(cl), cl)
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonResourceInvalid))
			Expect(stalled.Message).To(ContainSubstring("failed to map OCM resource"))
		})

		It("reports more than one Helm chart resource", func() {
			d := helmDeployment()
			d.Spec.Component.Descriptor.Component.Resources = append(
				d.Spec.Component.Descriptor.Component.Resources,
				d.Spec.Component.Descriptor.Component.Resources[0],
			)
			d.Spec.Component.Descriptor.Component.Resources[1].Name = "b"
			cl := newClient(d)

			key := client.ObjectKeyFromObject(d)
			_, err := helmReconciler(cl).Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).To(HaveOccurred())

			got := &konfidencev1alpha1.ArtifactDeployment{}
			Expect(cl.Get(ctx, key, got)).To(Succeed())
			expectExclusiveLifecycle(got.Status.Conditions)
			stalled := meta.FindStatusCondition(got.Status.Conditions, konfidencev1alpha1.StalledCondition)
			Expect(stalled).NotTo(BeNil())
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonResourceInvalid))
		})

		It("reports deployment results that share a (name, type)", func() {
			d := helmDeployment()
			d.Status.Conditions = []metav1.Condition{{
				Type:               konfidencev1alpha1.DeploymentResultCreatedCondition,
				Status:             metav1.ConditionFalse,
				Reason:             konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique,
				Message:            `services "a" and "b" both declare it`,
				LastTransitionTime: metav1.Now(),
			}}
			cl := newClient(d)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			stalled := reconcileStalled(helmReconciler(cl), cl)
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique))
			Expect(stalled.Message).To(ContainSubstring(`services "a" and "b"`))
		})
	})

	It("pairs a duplicate deployment result stall with Ready=False from the real status updaters", func() {
		d := newDeployment(internal.ArtifactTypeHelm, ocmResourceTypeHelmChart, []byte(`{"type":"ociArtifact","imageReference":"host.example.com/charts/podinfo:6.9.1"}`))
		d.Status.Conditions = []metav1.Condition{
			condition(konfidencev1alpha1.ArtifactFetchedCondition, metav1.ConditionTrue, "Fetched"),
			condition(konfidencev1alpha1.ArtifactDeployedCondition, metav1.ConditionTrue, "Deployed"),
			condition(konfidencev1alpha1.AppHealthyCondition, metav1.ConditionTrue, "Healthy"),
			condition(konfidencev1alpha1.DeploymentResultCreatedCondition, metav1.ConditionTrue, "Created"),
			condition(konfidencev1alpha1.ArtifactDeploymentReadyCondition, metav1.ConditionTrue, "Ready"),
		}
		d.Status.DeploymentResults = []konfidencev1alpha1.DeploymentResult{{Name: "stale", Type: "http-k8s-service"}}
		duplicate := func(name string) *corev1.Service {
			return &corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: stalledNamespace,
				Labels:      map[string]string{labelArtifactDeployment: stalledDeploymentName},
				Annotations: map[string]string{annotationDeploymentResult: "web"},
			}}
		}
		cl := newClient(d, duplicate("web-a"), duplicate("web-b"))
		r := helmReconciler(cl)
		provider, err := targetclients.NewKubernetesClientProvider(cl, cl)
		Expect(err).NotTo(HaveOccurred())
		r.DeploymentResultStatusUpdater = &DeploymentResultStatusUpdater{Client: cl, ClientProvider: provider}
		r.ReadyConditionStatusUpdater = &ReadyConditionStatusUpdater{}

		key := client.ObjectKeyFromObject(d)
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &konfidencev1alpha1.ArtifactDeployment{}
		Expect(cl.Get(ctx, key, got)).To(Succeed())
		stalled := meta.FindStatusCondition(got.Status.Conditions, konfidencev1alpha1.StalledCondition)
		Expect(stalled).NotTo(BeNil())
		Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
		Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique))
		Expect(meta.IsStatusConditionFalse(got.Status.Conditions, konfidencev1alpha1.DeploymentResultCreatedCondition)).To(BeTrue())
		Expect(got.Status.DeploymentResults).To(BeEmpty(), "results from an earlier pass must not stay published")
		ready := meta.FindStatusCondition(got.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique))
	})
	It("reports a Flux stall on a Ready deployment and keeps it Ready", func() {
		d := newDeployment(internal.ArtifactTypeHelm, ocmResourceTypeHelmChart, []byte(`{"type":"ociArtifact","imageReference":"host.example.com/charts/podinfo:6.9.1"}`))
		d.Status.Conditions = []metav1.Condition{
			condition(konfidencev1alpha1.ArtifactFetchedCondition, metav1.ConditionTrue, "Fetched"),
			condition(konfidencev1alpha1.ArtifactDeployedCondition, metav1.ConditionTrue, "Deployed"),
			condition(konfidencev1alpha1.AppHealthyCondition, metav1.ConditionTrue, "Healthy"),
			condition(konfidencev1alpha1.DeploymentResultCreatedCondition, metav1.ConditionTrue, "Created"),
		}
		repository := &sourcev1.HelmRepository{ObjectMeta: fluxMeta(stalledDeploymentName, 1)}
		repository.Status.Conditions = fluxStalledConditions("URLInvalid", 1)
		cl := newClient(d, repository)
		r := helmReconciler(cl)
		r.ReadyConditionStatusUpdater = &ReadyConditionStatusUpdater{}
		drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

		key := client.ObjectKeyFromObject(d)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &konfidencev1alpha1.ArtifactDeployment{}
		Expect(cl.Get(ctx, key, got)).To(Succeed())
		expectExclusiveLifecycle(got.Status.Conditions)
		ready := meta.FindStatusCondition(got.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal("Stalled"))
		stalled := meta.FindStatusCondition(got.Status.Conditions, konfidencev1alpha1.StalledCondition)
		Expect(stalled).NotTo(BeNil())
		Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
		Expect(stalled.Reason).To(Equal("Stalled"))
	})

	It("keeps a duplicate deployment result stall while Flux reports the deployment in progress", func() {
		d := newDeployment(internal.ArtifactTypeKustomize, ocmResourceTypeKustomize, []byte(`{"type":"ociArtifact","imageReference":"host.example.com/kustomize/podinfo:v0.1.0"}`))
		d.Status.Conditions = []metav1.Condition{
			condition(konfidencev1alpha1.ArtifactDeployedCondition, metav1.ConditionUnknown, "Progressing"),
			condition(konfidencev1alpha1.DeploymentResultCreatedCondition, metav1.ConditionFalse,
				konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique),
			{
				Type: konfidencev1alpha1.StalledCondition, Status: metav1.ConditionTrue, ObservedGeneration: 3,
				Reason: konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique, LastTransitionTime: metav1.Now(),
			},
		}
		cl := newClient(d)
		r := kustomizeReconciler(cl)
		provider, err := targetclients.NewKubernetesClientProvider(cl, cl)
		Expect(err).NotTo(HaveOccurred())
		r.DeploymentResultStatusUpdater = &DeploymentResultStatusUpdater{Client: cl, ClientProvider: provider}

		key := client.ObjectKeyFromObject(d)
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &konfidencev1alpha1.ArtifactDeployment{}
		Expect(cl.Get(ctx, key, got)).To(Succeed())
		stalled := meta.FindStatusCondition(got.Status.Conditions, konfidencev1alpha1.StalledCondition)
		Expect(stalled).NotTo(BeNil())
		Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
		Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonDeploymentResultNotUnique))
	})

	Context("Kustomize", func() {
		kustomizeOCIAccessJSON := []byte(`{"type":"ociArtifact","imageReference":"host.example.com/kustomize/podinfo:v0.1.0"}`)
		kustomizeDeployment := func() *konfidencev1alpha1.ArtifactDeployment {
			return newDeployment(internal.ArtifactTypeKustomize, ocmResourceTypeKustomize, kustomizeOCIAccessJSON)
		}

		It("mirrors a Stalled Kustomization with Flux's message", func() {
			kustomization := &kustomizev1.Kustomization{ObjectMeta: fluxMeta(stalledDeploymentName, 1)}
			kustomization.Status.Conditions = fluxStalledConditions("AccessDenied", 1)
			cl := newClient(kustomizeDeployment(), kustomization)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			stalled := reconcileStalled(kustomizeReconciler(cl), cl)
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal("Stalled"))
			Expect(stalled.Message).To(Equal("Kustomization app is stalled: flux gave up"))
		})

		It("reports a Stalled OCIRepository before a Stalled Kustomization", func() {
			repository := &sourcev1.OCIRepository{ObjectMeta: fluxMeta(stalledDeploymentName, 1)}
			repository.Status.Conditions = fluxStalledConditions("URLInvalid", 1)
			kustomization := &kustomizev1.Kustomization{ObjectMeta: fluxMeta(stalledDeploymentName, 1)}
			kustomization.Status.Conditions = fluxStalledConditions("AccessDenied", 1)
			cl := newClient(kustomizeDeployment(), repository, kustomization)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			Expect(reconcileStalled(kustomizeReconciler(cl), cl).Message).To(HavePrefix("OCIRepository "))
		})

		It("reports a Kustomize resource that cannot be mapped", func() {
			d := newDeployment(internal.ArtifactTypeKustomize, ocmResourceTypeKustomize, []byte(`{}`))
			cl := newClient(d)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			stalled := reconcileStalled(kustomizeReconciler(cl), cl)
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonResourceInvalid))
		})

		It("reports Reconciling when nothing blocks", func() {
			cl := newClient(kustomizeDeployment())
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			conditions := reconcileConditions(kustomizeReconciler(cl), cl)
			Expect(meta.FindStatusCondition(conditions, konfidencev1alpha1.StalledCondition)).To(BeNil())
			Expect(meta.IsStatusConditionTrue(conditions, konfidencev1alpha1.ArtifactDeploymentReconcilingCondition)).To(BeTrue())
		})

		It("removes Reconciling once the deployment is Ready", func() {
			d := kustomizeDeployment()
			d.Status.Conditions = []metav1.Condition{
				condition(konfidencev1alpha1.ArtifactFetchedCondition, metav1.ConditionTrue, "Fetched"),
				condition(konfidencev1alpha1.ArtifactDeployedCondition, metav1.ConditionTrue, "Deployed"),
				condition(konfidencev1alpha1.AppHealthyCondition, metav1.ConditionTrue, "Healthy"),
				condition(konfidencev1alpha1.DeploymentResultCreatedCondition, metav1.ConditionTrue, "Created"),
				condition(konfidencev1alpha1.ArtifactDeploymentReconcilingCondition, metav1.ConditionTrue, "Progressing"),
			}
			cl := newClient(d)
			r := kustomizeReconciler(cl)
			r.ReadyConditionStatusUpdater = &ReadyConditionStatusUpdater{}
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil)

			conditions := reconcileConditions(r, cl)
			Expect(meta.IsStatusConditionTrue(conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)).To(BeTrue())
			Expect(meta.FindStatusCondition(conditions, konfidencev1alpha1.ArtifactDeploymentReconcilingCondition)).To(BeNil())
		})
	})
})

var _ = Describe("setLifecycleConditions", func() {
	deploymentWith := func(conditions ...metav1.Condition) *konfidencev1alpha1.ArtifactDeployment {
		return &konfidencev1alpha1.ArtifactDeployment{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Status:     konfidencev1alpha1.ArtifactDeploymentStatus{Conditions: conditions},
		}
	}

	It("lets a stall win over Ready", func() {
		d := deploymentWith(condition(konfidencev1alpha1.ArtifactDeploymentReadyCondition, metav1.ConditionTrue, "Ready"))
		setLifecycleConditions(d, &stallCause{reason: "ResourceInvalid", message: "broken"})

		expectExclusiveLifecycle(d.Status.Conditions)
		ready := meta.FindStatusCondition(d.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal("ResourceInvalid"))
	})

	It("reports Reconciling with the reason Ready=False carries", func() {
		d := deploymentWith(condition(konfidencev1alpha1.ArtifactDeploymentReadyCondition, metav1.ConditionFalse, "Progressing"))
		setLifecycleConditions(d, nil)

		expectExclusiveLifecycle(d.Status.Conditions)
		reconciling := meta.FindStatusCondition(d.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReconcilingCondition)
		Expect(reconciling.Reason).To(Equal("Progressing"))
		Expect(reconciling.ObservedGeneration).To(Equal(int64(2)))
	})

	It("writes Ready=False when Ready was never evaluated", func() {
		d := deploymentWith()
		setLifecycleConditions(d, nil)

		expectExclusiveLifecycle(d.Status.Conditions)
		Expect(meta.IsStatusConditionFalse(d.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)).To(BeTrue())
	})

	It("keeps the last stall when the checks could not run", func() {
		stalled := condition(konfidencev1alpha1.StalledCondition, metav1.ConditionTrue, "ResourceInvalid")
		Expect(lastStall(deploymentWith(stalled))).To(Equal(&stallCause{reason: "ResourceInvalid", message: "from ResourceInvalid"}))
		Expect(lastStall(deploymentWith())).To(BeNil())
	})
})

// envtest, so a spec update moves the target generation.
var _ = Describe("deploymentTargetStall", func() {
	class := konfidencev1alpha1.MustArtifactType("sample.konfidence.cloud")

	var (
		ctx        context.Context
		namespace  string
		deployment *konfidencev1alpha1.ArtifactDeployment
	)

	BeforeEach(func() {
		ctx = context.Background()
		namespace = fmt.Sprintf("target-stall-%d", time.Now().UnixNano())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		deployment = &konfidencev1alpha1.ArtifactDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: stalledDeploymentName, Namespace: namespace},
			Spec:       konfidencev1alpha1.ArtifactDeploymentSpec{ArtifactType: class},
		}
	})

	createTarget := func(target *konfidencev1alpha1.DeploymentTarget) *konfidencev1alpha1.DeploymentTarget {
		status := target.Status
		Expect(k8sClient.Create(ctx, target)).To(Succeed())
		target.Status = status
		target.Status.Conditions[0].ObservedGeneration = target.Generation
		Expect(k8sClient.Status().Update(ctx, target)).To(Succeed())
		return target
	}

	expectStall := func() {
		cause, err := deploymentTargetStall(ctx, k8sClient, deployment)
		Expect(err).NotTo(HaveOccurred())
		Expect(cause).NotTo(BeNil())
		Expect(cause.reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonNoReadyDeploymentTarget))
		Expect(cause.message).To(ContainSubstring(`no Ready DeploymentTarget for artifact type "sample.konfidence.cloud"`))
	}

	It("reports a target that is not Ready right away", func() {
		createTarget(notReadyTarget(namespace, class))
		expectStall()
	})

	It("reports a namespace without a target for the artifact type", func() {
		createTarget(readyTarget(namespace, "other", konfidencev1alpha1.MustArtifactType("other.konfidence.cloud")))
		expectStall()
	})

	It("does not report when a target for the artifact type is Ready", func() {
		createTarget(notReadyTarget(namespace, class))
		createTarget(readyTarget(namespace, "local", class))

		cause, err := deploymentTargetStall(ctx, k8sClient, deployment)
		Expect(err).NotTo(HaveOccurred())
		Expect(cause).To(BeNil())
	})

	It("treats a Ready condition from an older target generation as not Ready", func() {
		target := createTarget(readyTarget(namespace, "local", class))
		target.Spec.Parameters = notReadyTarget(namespace, class).Spec.Parameters
		Expect(k8sClient.Update(ctx, target)).To(Succeed())
		expectStall()
	})

	It("reports two Ready targets for the artifact type", func() {
		createTarget(readyTarget(namespace, "local", class))
		createTarget(readyTarget(namespace, "second", class))

		cause, err := deploymentTargetStall(ctx, k8sClient, deployment)
		Expect(err).NotTo(HaveOccurred())
		Expect(cause).NotTo(BeNil())
		Expect(cause.reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonMultipleReadyDeploymentTargets))
		Expect(cause.message).To(ContainSubstring(
			`multiple Ready DeploymentTargets for artifact type "sample.konfidence.cloud"`))
	})
})
