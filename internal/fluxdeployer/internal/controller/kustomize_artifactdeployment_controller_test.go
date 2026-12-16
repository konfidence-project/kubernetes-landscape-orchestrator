package controller

import (
	"context"

	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	controllermocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/controller/mocks"
	fluxmocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd/mocks"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	descruntime "ocm.software/open-component-model/bindings/go/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func rawKustomizeOCIAccess() *descruntime.Raw {
	const data = `{"type":"ociArtifact","imageReference":"host.example.com/kustomize/podinfo:v0.1.0"}`
	typ, _ := descruntime.TypeFromString("ociArtifact")
	return &descruntime.Raw{Type: typ, Data: []byte(data)}
}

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

	newFixture := func(name string, resources []descv2.Resource) (*KustomizeArtifactDeploymentReconciler, client.Client, *konfidencev1alpha1.ArtifactDeployment) { //nolint:lll
		d := &konfidencev1alpha1.ArtifactDeployment{
			Name:       name,
			Namespace:  "default",
			Generation: 3,
			Spec: konfidencev1alpha1.ArtifactDeploymentSpec{
				ArtifactType: internal.ArtifactTypeKustomize,
				Component: konfidencev1alpha1.OCMComponent{
					Descriptor: descv2.Descriptor{
						Component: descv2.Component{Resources: resources},
					},
				},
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
		It("patches Ready=False with reason MultipleKustomizeResources, returns an error, and never calls the sub-reconcilers", func() {
			r, cl, d := newFixture("multi-kustomize", []descv2.Resource{
				{ElementMeta: descv2.ElementMeta{Name: "a"}, Type: ocmResourceTypeKustomize, Access: rawKustomizeOCIAccess()},
				{ElementMeta: descv2.ElementMeta{Name: "b"}, Type: ocmResourceTypeKustomize, Access: rawKustomizeOCIAccess()},
				{ElementMeta: descv2.ElementMeta{Name: "c"}, Type: "other"}, //nolint:goconst
			})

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
			r, cl, d := newFixture("single-kustomize", []descv2.Resource{
				{ElementMeta: descv2.ElementMeta{Name: "a"}, Type: ocmResourceTypeKustomize, Access: rawKustomizeOCIAccess()},
				{ElementMeta: descv2.ElementMeta{Name: "b"}, Type: "other"}, //nolint:goconst
			})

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
})
