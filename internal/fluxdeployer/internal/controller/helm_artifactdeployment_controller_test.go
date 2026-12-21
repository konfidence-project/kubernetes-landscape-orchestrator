package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/konfidence/pkg/ocm/descriptor"
	controllermocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/controller/mocks"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd"
	fluxmocks "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd/mocks"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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

const (
	testComponentName    = "example.com/podinfo"
	testComponentVersion = "1.0.0"

	helmOCIAccess   = `{"type":"ociArtifact","imageReference":"host.example.com/charts/podinfo:6.9.1"}`
	localBlobAccess = `{"type":"localBlob/v1","localReference":"sha256:aaaa","mediaType":"application/yaml"}`
)

// ocmResource is a resource of a test component descriptor. Access is its access specification as JSON.
type ocmResource struct {
	Name, Type, Access string
}

// konfidenceManifests are the resources an artifact carries for core. No deployer deploys them.
var konfidenceManifests = []ocmResource{
	{Name: "konfidence-manifest", Type: "cloud.konfidence.artifact.manifest", Access: localBlobAccess},
	{Name: "migrate", Type: "cloud.konfidence.artifact.task.manifest", Access: localBlobAccess},
}

// componentWith returns the OCM component of an ArtifactDeployment. Its descriptor lists the given resources in the
// encoding core writes.
func componentWith(resources ...ocmResource) konfidencev1alpha1.OCMComponent {
	GinkgoHelper()
	entries := make([]string, len(resources))
	for i, resource := range resources {
		entries[i] = fmt.Sprintf(`{"name":%q,"version":%q,"type":%q,"relation":"external","access":%s}`,
			resource.Name, testComponentVersion, resource.Type, resource.Access)
	}
	desc, err := descriptor.Decode(fmt.Appendf(nil,
		`{"meta":{"schemaVersion":"v2"},"component":{"name":%q,"version":%q,"provider":"example","resources":[%s]}}`,
		testComponentName, testComponentVersion, strings.Join(entries, ",")))
	Expect(err).NotTo(HaveOccurred())
	encoded, err := descriptor.Encode(desc)
	Expect(err).NotTo(HaveOccurred())
	return konfidencev1alpha1.OCMComponent{
		Name:       testComponentName,
		Version:    testComponentVersion,
		Descriptor: runtime.RawExtension{Raw: encoded},
	}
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

	newFixture := func(name string, component konfidencev1alpha1.OCMComponent) (*HelmArtifactDeploymentReconciler, client.Client, *konfidencev1alpha1.ArtifactDeployment) { //nolint:lll
		d := &konfidencev1alpha1.ArtifactDeployment{
			Name:       name,
			Namespace:  "default",
			Generation: 3,
			Spec: konfidencev1alpha1.ArtifactDeploymentSpec{
				ArtifactType: internal.ArtifactTypeHelm,
				Component:    component,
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
		It("patches Stalled and Ready=False with reason ResourceInvalid, returns an error, and never calls the sub-reconcilers", func() {
			r, cl, d := newFixture("multi-helm", componentWith(
				ocmResource{Name: "a", Type: ocmResourceTypeHelmChart, Access: helmOCIAccess},
				ocmResource{Name: "b", Type: ocmResourceTypeHelmChart, Access: helmOCIAccess},
				ocmResource{Name: "c", Type: "other", Access: localBlobAccess}, //nolint:goconst
			))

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
			r, cl, d := newFixture("single-helm", componentWith(
				ocmResource{Name: "a", Type: ocmResourceTypeHelmChart, Access: helmOCIAccess},
				ocmResource{Name: "b", Type: "other", Access: localBlobAccess}, //nolint:goconst
			))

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

	Context("When the descriptor also lists the Konfidence manifests", func() {
		It("deploys the helmChart resource and ignores the manifests", func() {
			r, _, d := newFixture("helm-among-manifests", componentWith(append(slices.Clone(konfidenceManifests),
				ocmResource{Name: "chart", Type: ocmResourceTypeHelmChart, Access: helmOCIAccess})...))

			chart := &fluxcd.HelmChartResource{Repository: "oci://host.example.com/charts", ChartName: "podinfo", Version: "6.9.1"}
			repoMock.EXPECT().Reconcile(gomock.Any(), gomock.Any(), chart).Return(true, nil).Times(1)
			releaseMock.EXPECT().Reconcile(gomock.Any(), gomock.Any(), chart).Return(true, nil).Times(1)
			drMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			readyMock.EXPECT().MutateStatus(gomock.Any(), gomock.Any()).DoAndReturn(setReadyTrue).Times(1)

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(d)})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	DescribeTable("When the component descriptor cannot be used, it stalls with reason ResourceInvalid, deploys nothing and "+
		"does not retry with an error",
		func(breakDescriptor func(*konfidencev1alpha1.OCMComponent), message string) {
			component := componentWith(ocmResource{Name: "a", Type: ocmResourceTypeHelmChart, Access: helmOCIAccess})
			breakDescriptor(&component)
			r, cl, d := newFixture("helm-bad-descriptor", component)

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
