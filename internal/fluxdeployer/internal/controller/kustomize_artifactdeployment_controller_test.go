package controller

import (
	"context"
	"slices"

	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/konfidence/pkg/ocm/descriptor"
	controllermocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/controller/mocks"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd"
	fluxmocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd/mocks"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const kustomizeOCIAccess = `{"type":"ociArtifact","imageReference":"host.example.com/kustomize/podinfo:v0.1.0"}`

var _ = Describe("KustomizeArtifactDeployment Controller", func() { //nolint:dupl
	var (
		mockCtrl          *gomock.Controller
		ociMock           *fluxmocks.MockFluxKustomizeReconciler
		kustomizationMock *fluxmocks.MockFluxKustomizeReconciler
		drMock            *controllermocks.MockStatusUpdater
		readyMock         *controllermocks.MockStatusUpdater
		ctx               context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		mockCtrl = gomock.NewController(GinkgoT())
		ociMock = fluxmocks.NewMockFluxKustomizeReconciler(mockCtrl)
		kustomizationMock = fluxmocks.NewMockFluxKustomizeReconciler(mockCtrl)
		drMock = controllermocks.NewMockStatusUpdater(mockCtrl)
		readyMock = controllermocks.NewMockStatusUpdater(mockCtrl)
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	newFixture := func(name string, component konfidencev1alpha1.OCMComponent) (*KustomizeArtifactDeploymentReconciler, client.Client, *konfidencev1alpha1.ArtifactDeployment) { //nolint:lll
		d := &konfidencev1alpha1.ArtifactDeployment{
			Name:       name,
			Namespace:  "default",
			Generation: 3,
			Spec: konfidencev1alpha1.ArtifactDeploymentSpec{
				ArtifactType: internal.ArtifactTypeKustomize,
				Component:    component,
			},
		}
		cl := fake.NewClientBuilder().
			WithScheme(newTestScheme()).
			WithObjects(d, readyTarget("default", "local", internal.ArtifactTypeKustomize)).
			WithStatusSubresource(&konfidencev1alpha1.ArtifactDeployment{}).
			Build()
		r := &KustomizeArtifactDeploymentReconciler{
			Client:                        cl,
			DeploymentResultStatusUpdater: drMock,
			ReadyConditionStatusUpdater:   readyMock,
			OCIRepositoryReconciler:       ociMock,
			KustomizationReconciler:       kustomizationMock,
		}
		return r, cl, d
	}

	Context("When the deployment contains multiple kustomize resources", func() {
		It("patches Stalled and Ready=False with reason ResourceInvalid, returns an error, and never calls the sub-reconcilers", func() {
			r, cl, d := newFixture("multi-kustomize", componentWith(
				ocmResource{Name: "a", Type: ocmResourceTypeKustomize, Access: kustomizeOCIAccess},
				ocmResource{Name: "b", Type: ocmResourceTypeKustomize, Access: kustomizeOCIAccess},
				ocmResource{Name: "c", Type: "other", Access: localBlobAccess}, //nolint:goconst
			))

			_, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: d.Namespace, Name: d.Name},
			})

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`expected exactly one OCM resource of type "kustomize", found 2`))

			got := &konfidencev1alpha1.ArtifactDeployment{}
			Expect(cl.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: d.Name}, got)).To(Succeed())

			ready := meta.FindStatusCondition(got.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)
			Expect(ready).NotTo(BeNil(), "Ready condition should be set")
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonResourceInvalid))
			Expect(ready.Message).To(ContainSubstring("found 2"))
			Expect(ready.ObservedGeneration).To(Equal(d.Generation))
		})
	})

	Context("When the deployment contains exactly one kustomize resource", func() {
		It("invokes OCIRepository, Kustomization, and status updaters, resulting in Ready=True", func() {
			r, cl, d := newFixture("single-kustomize", componentWith(
				ocmResource{Name: "a", Type: ocmResourceTypeKustomize, Access: kustomizeOCIAccess},
				ocmResource{Name: "b", Type: "other", Access: localBlobAccess}, //nolint:goconst
			))

			ociMock.EXPECT().Reconcile(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).Times(1)
			kustomizationMock.EXPECT().Reconcile(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).Times(1)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			readyMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).DoAndReturn(setReadyTrue).Times(1)

			_, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: d.Namespace, Name: d.Name},
			})
			Expect(err).NotTo(HaveOccurred())

			got := &konfidencev1alpha1.ArtifactDeployment{}
			Expect(cl.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: d.Name}, got)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(got.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)).To(BeTrue())
		})
	})

	Context("When the descriptor also lists the Konfidence manifests", func() {
		It("deploys the kustomize resource and ignores the manifests", func() {
			r, _, d := newFixture("kustomize-among-manifests", componentWith(append(slices.Clone(konfidenceManifests),
				ocmResource{Name: "overlay", Type: ocmResourceTypeKustomize, Access: kustomizeOCIAccess})...))

			overlay := &fluxcd.KustomizeResource{Repository: "oci://host.example.com/kustomize/podinfo", Path: "./", Tag: "v0.1.0"}
			ociMock.EXPECT().Reconcile(gomock.Any(), gomock.Any(), overlay).Return(true, nil).Times(1)
			kustomizationMock.EXPECT().Reconcile(gomock.Any(), gomock.Any(), overlay).Return(true, nil).Times(1)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			readyMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).DoAndReturn(setReadyTrue).Times(1)

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(d)})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	DescribeTable("When the component descriptor cannot be used, it stalls with reason ResourceInvalid, deploys nothing and "+
		"does not retry with an error",
		func(breakDescriptor func(*konfidencev1alpha1.OCMComponent), message string) {
			component := componentWith(ocmResource{Name: "a", Type: ocmResourceTypeKustomize, Access: kustomizeOCIAccess})
			breakDescriptor(&component)
			r, cl, d := newFixture("kustomize-bad-descriptor", component)

			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			readyMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil).Times(1)

			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(d)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(artifactDeploymentRequeueInterval))

			got := &konfidencev1alpha1.ArtifactDeployment{}
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(d), got)).To(Succeed())
			expectExclusiveLifecycle(got.Status.Conditions)
			stalled := meta.FindStatusCondition(got.Status.Conditions, konfidencev1alpha1.StalledCondition)
			Expect(stalled).NotTo(BeNil())
			Expect(stalled.Reason).To(Equal(konfidencev1alpha1.ArtifactDeploymentStalledReasonResourceInvalid))
			Expect(stalled.Message).To(ContainSubstring(message))
		},
		Entry("no descriptor",
			func(c *konfidencev1alpha1.OCMComponent) { c.Descriptor.Raw = nil },
			"component descriptor is missing"),
		Entry("the descriptor of another component version",
			func(c *konfidencev1alpha1.OCMComponent) { c.Version = "2.0.0" },
			descriptor.ErrIdentityMismatch.Error()),
		Entry("JSON that is not a component descriptor",
			func(c *konfidencev1alpha1.OCMComponent) { c.Descriptor.Raw = []byte(`{"meta":{"schemaVersion":"v2"}}`) },
			"no component name or version"),
	)
})
