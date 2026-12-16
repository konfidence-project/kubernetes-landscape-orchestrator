package controller

import (
	"context"

	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	controllermocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/controller/mocks"
	fluxmocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd/mocks"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	descruntime "ocm.software/open-component-model/bindings/go/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	Expect(konfidencev1alpha1.AddToScheme(s)).To(Succeed())
	Expect(corev1.AddToScheme(s)).To(Succeed())
	Expect(sourcev1.AddToScheme(s)).To(Succeed())
	Expect(helmv2.AddToScheme(s)).To(Succeed())
	Expect(kustomizev1.AddToScheme(s)).To(Succeed())
	return s
}

func rawHelmOCIAccess() *descruntime.Raw {
	const data = `{"type":"ociArtifact","imageReference":"host.example.com/charts/podinfo:6.9.1"}`
	typ, _ := descruntime.TypeFromString("ociArtifact")
	return &descruntime.Raw{Type: typ, Data: []byte(data)}
}

// setReadyTrue is a DoAndReturn stand-in for the real ReadyConditionStatusUpdater — it flips the Ready condition to True.
func setReadyTrue(_ context.Context, d *konfidencev1alpha1.ArtifactDeployment) error {
	meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
		Type:               konfidencev1alpha1.ArtifactDeploymentReadyCondition,
		Status:             metav1.ConditionTrue,
		Reason:             konfidencev1alpha1.ArtifactDeploymentReadyCondition,
		Message:            "reconciled by test double",
		ObservedGeneration: d.Generation,
		LastTransitionTime: metav1.Now(),
	})
	return nil
}

var _ = Describe("HelmArtifactDeployment Controller", func() { //nolint:dupl
	var (
		mockCtrl    *gomock.Controller
		repoMock    *fluxmocks.MockFluxHelmReconciler
		releaseMock *fluxmocks.MockFluxHelmReconciler
		drMock      *controllermocks.MockStatusUpdater
		readyMock   *controllermocks.MockStatusUpdater
		ctx         context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		mockCtrl = gomock.NewController(GinkgoT())
		repoMock = fluxmocks.NewMockFluxHelmReconciler(mockCtrl)
		releaseMock = fluxmocks.NewMockFluxHelmReconciler(mockCtrl)
		drMock = controllermocks.NewMockStatusUpdater(mockCtrl)
		readyMock = controllermocks.NewMockStatusUpdater(mockCtrl)
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	newFixture := func(name string, resources []descv2.Resource) (*HelmArtifactDeploymentReconciler, client.Client, *konfidencev1alpha1.ArtifactDeployment) { //nolint:lll
		d := &konfidencev1alpha1.ArtifactDeployment{
			Name:       name,
			Namespace:  "default",
			Generation: 3,
			Spec: konfidencev1alpha1.ArtifactDeploymentSpec{
				ArtifactType: internal.ArtifactTypeHelm,
				Component: konfidencev1alpha1.OCMComponent{
					Descriptor: descv2.Descriptor{
						Component: descv2.Component{Resources: resources},
					},
				},
			},
		}
		cl := fake.NewClientBuilder().
			WithScheme(newTestScheme()).
			WithObjects(d, readyTarget("default", "local", internal.ArtifactTypeHelm)).
			WithStatusSubresource(&konfidencev1alpha1.ArtifactDeployment{}).
			Build()
		r := &HelmArtifactDeploymentReconciler{
			Client:                        cl,
			DeploymentResultStatusUpdater: drMock,
			ReadyConditionStatusUpdater:   readyMock,
			HelmRepositoryReconciler:      repoMock,
			HelmReleaseReconciler:         releaseMock,
		}
		return r, cl, d
	}

	Context("When the deployment contains multiple helmChart resources", func() {
		It("patches Ready=False with reason MultipleHelmChartResources, returns an error, and never calls the sub-reconcilers", func() {
			r, cl, d := newFixture("multi-helm", []descv2.Resource{
				{ElementMeta: descv2.ElementMeta{Name: "a"}, Type: ocmResourceTypeHelmChart, Access: rawHelmOCIAccess()},
				{ElementMeta: descv2.ElementMeta{Name: "b"}, Type: ocmResourceTypeHelmChart, Access: rawHelmOCIAccess()},
				{ElementMeta: descv2.ElementMeta{Name: "c"}, Type: "other"}, //nolint:goconst
			})

			_, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: d.Namespace, Name: d.Name},
			})

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`expected exactly one OCM resource of type "helmChart", found 2`))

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

	Context("When the deployment contains exactly one helmChart resource", func() {
		It("invokes both Flux reconcilers and the status updaters, resulting in Ready=True", func() {
			r, cl, d := newFixture("single-helm", []descv2.Resource{
				{ElementMeta: descv2.ElementMeta{Name: "a"}, Type: ocmResourceTypeHelmChart, Access: rawHelmOCIAccess()},
				{ElementMeta: descv2.ElementMeta{Name: "b"}, Type: "other"}, //nolint:goconst
			})

			repoMock.EXPECT().Reconcile(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).Times(1)
			releaseMock.EXPECT().Reconcile(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).Times(1)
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
