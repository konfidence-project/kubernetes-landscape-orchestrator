package controller

import (
	"context"
	"fmt"
	"time"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	testutil "github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/activationexecution/internal/utils"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/deploymenttarget"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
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

var _ = Describe("ActivationTaskExecution Controller", func() {
	const (
		ActivationTaskExecution = "activation-execution-001"
		ActivationTaskExecSpec  = "{}"
		ServiceName1            = "candidates"
		ServicePort1            = 80
		ServiceName2            = "interviews"
		ServicePort2            = 81
		Namespace               = "default"
		Stage                   = "stage-dev"
		StageVersion            = "stage-version-stage-dev-068945876"
		Vector001               = "https://registry.kdenv.lab/ocm/vector//common.konfidence.cloud/example/vector:0.0.1"
		VectorDeployment        = "vector-deployment-001"
		compA                   = "comp-a"
		compB                   = "comp-b"
		helmArtifactType        = "helm.konfidence.cloud"
		timeout                 = time.Second * 10
		interval                = time.Millisecond * 250
	)

	cleanup := func() {
		testutil.CleanupActivationTaskExecution(k8sClient, ActivationTaskExecution, Namespace)
		testutil.CleanupHttpRoutes(k8sClient)
		testutil.CleanupGateways(k8sClient)
		testutil.CleanupVectorActivations(k8sClient)
		testutil.CleanupVectorDeployments(k8sClient)
		testutil.CleanupStages(k8sClient)
		testutil.CleanupStageVersions(k8sClient)
		testutil.CleanupDeploymentTargets(k8sClient)
		Expect(k8sClient.DeleteAllOf(context.Background(), &konfidencev1alpha1.ArtifactDeployment{}, client.InNamespace(Namespace))).To(Succeed())
	}

	BeforeEach(cleanup)
	AfterEach(cleanup)

	deploymentResult := func(name, k8sName string, port int32, ingressExposedPortName string) konfidencev1alpha1.DeploymentResult {
		return konfidencev1alpha1.DeploymentResult{
			Name: name,
			Type: "http-k8s-service",
			Spec: runtime.RawExtension{
				Raw: []byte(fmt.Sprintf(
					`{"Namespace":"%s","K8sName":"%s",`+
						`"ServicePorts":[{"name":"http","port":%d,"targetPort":"http","protocol":"TCP"}],`+
						`"IngressExposedPortName":%q}`,
					Namespace, k8sName, port, ingressExposedPortName,
				)),
			},
		}
	}

	createVectorDeploymentWithResults := func(ctx context.Context, name string, results map[string]konfidencev1alpha1.ComponentDeploymentResults) {
		testutil.CreateVectorDeployment(ctx, k8sClient, name, Namespace, Vector001)
		vd := &konfidencev1alpha1.VectorDeployment{}
		key := types.NamespacedName{Name: name, Namespace: Namespace}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, vd)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		vd.Status.DeploymentResults = results
		vd.Status.ArtifactTypes = []konfidencev1alpha1.ArtifactType{helmArtifactType}
		vd.Status.ResultingArtifactDeployments = make(map[string]konfidencev1alpha1.LocalArtifactDeploymentReference)
		for component := range results {
			artifact := &konfidencev1alpha1.ArtifactDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-" + component, Namespace: Namespace},
				Spec: konfidencev1alpha1.ArtifactDeploymentSpec{
					ArtifactType: helmArtifactType, TaskManifests: []konfidencev1alpha1.TaskManifest{},
				},
			}
			Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
			vd.Status.ResultingArtifactDeployments[component] = konfidencev1alpha1.LocalArtifactDeploymentReference{Name: artifact.Name}
		}
		testutil.UpdateVectorDeploymentStatus(ctx, k8sClient, vd)
	}

	Context("When reconciling a gateway-route activation", func() {
		DescribeTable("routes each artifact type to its target client", func(remoteHelm, remoteKustomize bool) {
			const remoteContext = "remote"
			ctx := context.Background()
			artifactTypes := []konfidencev1alpha1.ArtifactType{helmArtifactType, "kustomize.konfidence.cloud"}
			vd := &konfidencev1alpha1.VectorDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: VectorDeployment, Namespace: Namespace},
				Status: konfidencev1alpha1.VectorDeploymentStatus{
					ArtifactTypes:                artifactTypes,
					DeploymentResults:            map[string]konfidencev1alpha1.ComponentDeploymentResults{},
					ResultingArtifactDeployments: map[string]konfidencev1alpha1.LocalArtifactDeploymentReference{},
				},
			}
			va := &konfidencev1alpha1.VectorActivation{
				ObjectMeta: metav1.ObjectMeta{Name: "activation", Namespace: Namespace},
				Spec: konfidencev1alpha1.VectorActivationSpec{
					Stage: Stage, VectorDeployment: VectorDeployment, ArtifactTypes: artifactTypes,
				},
			}
			execution := &konfidencev1alpha1.ActivationTaskExecution{
				ObjectMeta: metav1.ObjectMeta{Name: ActivationTaskExecution, Namespace: Namespace},
				Spec:       konfidencev1alpha1.ActivationTaskExecutionSpec{VectorActivation: va.Name},
			}
			objects := make([]client.Object, 0, 10)
			objects = append(objects, vd, va, execution,
				&konfidencev1alpha1.Stage{ObjectMeta: metav1.ObjectMeta{Name: Stage, Namespace: Namespace}})
			kubeconfig, err := clientcmd.Write(clientcmdapi.Config{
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
			objects = append(objects, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "remote-kubeconfig", Namespace: Namespace},
				Data:       map[string][]byte{"value": kubeconfig},
			})
			for i, artifactType := range artifactTypes {
				target := &konfidencev1alpha1.DeploymentTarget{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("target-%d", i), Namespace: Namespace},
					Spec:       konfidencev1alpha1.DeploymentTargetSpec{ArtifactType: artifactType},
				}
				if []bool{remoteHelm, remoteKustomize}[i] {
					target.Spec.Parameters = &konfidencev1alpha1.Parameters{Kind: "Secret", Name: "remote-kubeconfig"}
				}
				meta.SetStatusCondition(&target.Status.Conditions, metav1.Condition{
					Type: konfidencev1alpha1.DeploymentTargetReadyCondition, Status: metav1.ConditionTrue, Reason: "Accepted",
				})
				objects = append(objects, target)
			}
			// Two components share the first type: artifactTypes is not a per-component mapping.
			for i, component := range []string{compA, compB, "comp-c"} {
				artifact := &konfidencev1alpha1.ArtifactDeployment{
					ObjectMeta: metav1.ObjectMeta{Name: "artifact-" + component, Namespace: Namespace},
					Spec:       konfidencev1alpha1.ArtifactDeploymentSpec{ArtifactType: artifactTypes[i%2]},
				}
				objects = append(objects, artifact)
				vd.Status.ResultingArtifactDeployments[component] = konfidencev1alpha1.LocalArtifactDeploymentReference{Name: artifact.Name}
				vd.Status.DeploymentResults[component] = konfidencev1alpha1.ComponentDeploymentResults{
					deploymentResult(component, "service-"+component, ServicePort1, "http"),
				}
			}
			local := fake.NewClientBuilder().WithScheme(reconcileScheme).WithObjects(objects...).
				WithStatusSubresource(execution).Build()
			provider, err := deploymenttarget.NewKubernetesClientProvider(local, local)
			Expect(err).NotTo(HaveOccurred())
			reconciler := &ActivationTaskExecutionReconciler{
				Client: local, Scheme: reconcileScheme, Recorder: events.NewFakeRecorder(10), ClientProvider: provider,
			}
			key := types.NamespacedName{Name: execution.Name, Namespace: Namespace}
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			for remote, targetClient := range map[bool]client.Client{false: local, true: k8sClient} {
				var expected []string
				for i, component := range []string{compA, compB, "comp-c"} {
					if []bool{remoteHelm, remoteKustomize}[i%2] == remote {
						expected = append(expected, component)
					}
				}
				route := &gwapiv1.HTTPRoute{}
				err := targetClient.Get(ctx, types.NamespacedName{Name: StageRouteName(Stage), Namespace: Namespace}, route)
				if len(expected) == 0 {
					Expect(k8serrors.IsNotFound(err)).To(BeTrue())
					continue
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(route.Spec.Rules).To(HaveLen(len(expected)))
				for i, component := range expected {
					verifyRule(route.Spec.Rules[i], va.Spec.Stage, component, "service-"+component, ServicePort1, vd.Name)
				}
			}
		},
			Entry("separate local and remote targets", false, true),
			Entry("two types sharing the local client", false, false),
			Entry("two types sharing a remote kubeconfig Secret", true, true),
		)

		It("preserves stage routing when a result breaches the selected-port contract", func() {
			ctx := context.Background()
			testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")
			testutil.CreateVectorActivation(ctx, k8sClient, "vector-activation-001", Namespace, Stage, StageVersion, Vector001, VectorDeployment)
			createVectorDeploymentWithResults(ctx, VectorDeployment, map[string]konfidencev1alpha1.ComponentDeploymentResults{
				compA: {
					deploymentResult(ServiceName1, ServiceName1, ServicePort1, "http"),
					deploymentResult("broken", "broken", ServicePort2, "missing"),
				},
			})

			route := &gwapiv1.HTTPRoute{}
			route.Name = StageRouteName(Stage)
			route.Namespace = Namespace
			route.Spec.ParentRefs = []gwapiv1.ParentReference{{Name: defaultGatewayName}}
			route.Spec.Rules = []gwapiv1.HTTPRouteRule{{BackendRefs: []gwapiv1.HTTPBackendRef{{
				BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{
					Name: "active-service", Port: new(gwapiv1.PortNumber(8080)),
				}},
			}}}}
			Expect(k8sClient.Create(ctx, route)).To(Succeed())
			routeKey := types.NamespacedName{Name: route.Name, Namespace: Namespace}
			Expect(k8sClient.Get(ctx, routeKey, route)).To(Succeed())
			originalSpec := route.Spec.DeepCopy()

			// Keep the manager's type filter from racing this explicit reconciliation.
			testutil.CreateActivationTaskExecution(ctx, k8sClient, ActivationTaskExecution, Namespace,
				"direct-reconcile", ActivationTaskExecSpec, "vector-activation-001")
			clientProvider, err := deploymenttarget.NewKubernetesClientProvider(k8sClient, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			reconciler := &ActivationTaskExecutionReconciler{
				Client: k8sClient, Scheme: reconcileScheme, Recorder: events.NewFakeRecorder(10),
				ClientProvider: clientProvider,
			}
			key := types.NamespacedName{Name: ActivationTaskExecution, Namespace: Namespace}
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).To(MatchError(ContainSubstring("broken")))
			Expect(k8sClient.Get(ctx, routeKey, route)).To(Succeed())
			Expect(route.Spec).To(Equal(*originalSpec))
			stage := testutil.GetStage(ctx, k8sClient, Stage, Namespace)
			Expect(controllerutil.ContainsFinalizer(stage, stageRouteFinalizer)).To(BeFalse())
			ate := &konfidencev1alpha1.ActivationTaskExecution{}
			Expect(k8sClient.Get(ctx, key, ate)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(ate.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionSucceeded)).To(BeFalse())
		})

		It("builds route rules only for deployment results with a selected north-south port", func() {
			exposed := deploymentResult(ServiceName1, ServiceName1, ServicePort1, "http")
			exposed.Spec.Raw = []byte(fmt.Sprintf(
				`{"Namespace":"%s","K8sName":"%s",`+
					`"ServicePorts":[{"name":"admin","port":8081,"protocol":"TCP"},`+
					`{"name":"http","port":%d,"protocol":"TCP"}],"IngressExposedPortName":"http"}`,
				Namespace, ServiceName1, ServicePort1,
			))
			unexposed := deploymentResult(ServiceName2, ServiceName2, ServicePort2, "")
			optedOut := deploymentResult("opted-out", "opted-out", ServicePort1, "")
			optedOut.Spec.Raw = []byte(fmt.Sprintf(
				`{"Namespace":"%s","K8sName":"legacy","ServicePorts":[{"name":"http","port":%d,"targetPort":"http"}]}`,
				Namespace, ServicePort1,
			))
			otherType := deploymentResult("other-type", "other-type", ServicePort1, "http")
			otherType.Type = "other"

			rules, err := buildRouteRules(Stage, VectorDeployment,
				konfidencev1alpha1.ComponentDeploymentResults{exposed, unexposed, optedOut, otherType})

			Expect(err).NotTo(HaveOccurred())
			Expect(rules).To(HaveLen(1))
			verifyRule(rules[0], Stage, ServiceName1, ServiceName1, ServicePort1, VectorDeployment)
		})

		DescribeTable("rejects contract breaches without returning partial rules", func(raw, message string) {
			broken := deploymentResult("broken", "broken", ServicePort2, "http")
			broken.Spec.Raw = []byte(raw)
			rules, err := buildRouteRules(Stage, VectorDeployment,
				konfidencev1alpha1.ComponentDeploymentResults{deploymentResult(ServiceName1, ServiceName1, ServicePort1, "http"), broken})

			Expect(err).To(MatchError(And(ContainSubstring("broken"), ContainSubstring(message))))
			Expect(rules).To(BeNil())
		},
			Entry("malformed JSON", `{"IngressExposedPortName":"http"`, "decode ServiceSpec"),
			Entry(
				"missing selected name",
				`{"IngressExposedPortName":"http","ServicePorts":[{"name":"admin","port":8081,"protocol":"TCP"}]}`,
				`set Service annotation "konfidence.cloud/exposed-port-name"`,
			),
			Entry(
				"selected non-TCP port",
				`{"IngressExposedPortName":"http","ServicePorts":[{"name":"http","port":80,"protocol":"UDP"}]}`,
				`set Service annotation "konfidence.cloud/exposed-port-name"`,
			),
		)

		It("creates a single per-stage HTTPRoute with a rule per north-south deployment result", func() {
			ctx := context.Background()
			testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")
			testutil.CreateVectorActivation(ctx, k8sClient, "vector-activation-001", Namespace, Stage, StageVersion, Vector001, VectorDeployment)
			createVectorDeploymentWithResults(ctx, VectorDeployment, map[string]konfidencev1alpha1.ComponentDeploymentResults{
				compA: {deploymentResult(ServiceName1, ServiceName1, ServicePort1, "http")},
				compB: {
					deploymentResult(ServiceName2, ServiceName2, ServicePort2, "http"),
					deploymentResult("internal", "internal", ServicePort1, ""),
				},
			})

			testutil.CreateActivationTaskExecution(ctx, k8sClient, ActivationTaskExecution, Namespace,
				TypeGatewayRoute, ActivationTaskExecSpec, "vector-activation-001")

			route := &gwapiv1.HTTPRoute{}
			routeKey := types.NamespacedName{Name: StageRouteName(Stage), Namespace: Namespace}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, routeKey, route)).To(Succeed())
				g.Expect(route.Spec.ParentRefs).To(HaveLen(1))
				g.Expect(route.Spec.ParentRefs[0].Name).To(Equal(gwapiv1.ObjectName(defaultGatewayName)))
				g.Expect(route.Spec.ParentRefs[0].Namespace).To(BeNil())
				g.Expect(route.Spec.Hostnames).To(BeEmpty())
				g.Expect(route.GetOwnerReferences()).To(BeEmpty())
				g.Expect(route.Spec.Rules).To(HaveLen(2))
			}, timeout, interval).Should(Succeed())

			// rules are sorted by deployment-result name: candidates, interviews
			verifyRule(route.Spec.Rules[0], Stage, ServiceName1, ServiceName1, ServicePort1, VectorDeployment)
			verifyRule(route.Spec.Rules[1], Stage, ServiceName2, ServiceName2, ServicePort2, VectorDeployment)

			ate := &konfidencev1alpha1.ActivationTaskExecution{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ActivationTaskExecution, Namespace: Namespace}, ate)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(ate.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionSucceeded)).To(BeTrue())
			}, timeout, interval).Should(Succeed())

			// the stage carries the cleanup finalizer
			Eventually(func(g Gomega) {
				stage := testutil.GetStage(ctx, k8sClient, Stage, Namespace)
				g.Expect(controllerutil.ContainsFinalizer(stage, stageRouteFinalizer)).To(BeTrue())
			}, timeout, interval).Should(Succeed())
		})

		It("patches the existing per-stage route in place on a flip", func() {
			ctx := context.Background()
			testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")

			testutil.CreateVectorActivation(ctx, k8sClient, "vector-activation-001", Namespace, Stage, StageVersion, Vector001, VectorDeployment)
			createVectorDeploymentWithResults(ctx, VectorDeployment, map[string]konfidencev1alpha1.ComponentDeploymentResults{
				compA: {deploymentResult(ServiceName1, ServiceName1, ServicePort1, "http")},
			})
			testutil.CreateActivationTaskExecution(ctx, k8sClient, ActivationTaskExecution, Namespace,
				TypeGatewayRoute, ActivationTaskExecSpec, "vector-activation-001")

			routeKey := types.NamespacedName{Name: StageRouteName(Stage), Namespace: Namespace}
			route := &gwapiv1.HTTPRoute{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, routeKey, route)).To(Succeed())
				g.Expect(route.Spec.Rules).To(HaveLen(1))
				g.Expect(route.Spec.Rules[0].Filters[0].RequestHeaderModifier.Set[0].Value).To(Equal(VectorDeployment))
			}, timeout, interval).Should(Succeed())

			// flip: new VD + new activation + new execution
			const vd2 = "vector-deployment-002"
			testutil.CreateVectorActivation(ctx, k8sClient, "vector-activation-002", Namespace, Stage, StageVersion+"-2", Vector001, vd2)
			switched := deploymentResult(ServiceName1, ServiceName1, ServicePort1, "http")
			switched.Spec.Raw = []byte(fmt.Sprintf(
				`{"Namespace":"%s","K8sName":"%s",`+
					`"ServicePorts":[{"name":"http","port":80,"protocol":"TCP"},`+
					`{"name":"web","port":8080,"protocol":"TCP"}],"IngressExposedPortName":"web"}`,
				Namespace, ServiceName1,
			))
			createVectorDeploymentWithResults(ctx, vd2, map[string]konfidencev1alpha1.ComponentDeploymentResults{
				compA: {switched},
			})
			testutil.CreateActivationTaskExecution(ctx, k8sClient, "activation-execution-002", Namespace,
				TypeGatewayRoute, ActivationTaskExecSpec, "vector-activation-002")

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, routeKey, route)).To(Succeed())
				g.Expect(route.Spec.Rules).To(HaveLen(1))
				g.Expect(route.Spec.Rules[0].Filters[0].RequestHeaderModifier.Set[0].Value).To(Equal(vd2))
				g.Expect(*route.Spec.Rules[0].BackendRefs[0].Port).To(Equal(gwapiv1.PortNumber(8080)))
			}, timeout, interval).Should(Succeed())

			// still exactly one route for the stage
			routes := testutil.GetHttpRoutes(ctx, k8sClient)
			Expect(routes.Items).To(HaveLen(1))
			testutil.CleanupActivationTaskExecution(k8sClient, "activation-execution-002", Namespace)
		})

		It("removes the existing stage route when no result selects a north-south port", func() {
			ctx := context.Background()
			stage := testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			controllerutil.AddFinalizer(stage, stageRouteFinalizer)
			Expect(k8sClient.Update(ctx, stage)).To(Succeed())
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")

			routeKey := types.NamespacedName{Name: StageRouteName(Stage), Namespace: Namespace}
			route := &gwapiv1.HTTPRoute{}
			route.Name = routeKey.Name
			route.Namespace = routeKey.Namespace
			route.Spec.ParentRefs = []gwapiv1.ParentReference{{Name: defaultGatewayName}}
			Expect(k8sClient.Create(ctx, route)).To(Succeed())

			testutil.CreateVectorActivation(ctx, k8sClient, "vector-activation-001", Namespace, Stage, StageVersion, Vector001, VectorDeployment)
			createVectorDeploymentWithResults(ctx, VectorDeployment, map[string]konfidencev1alpha1.ComponentDeploymentResults{
				compA: {deploymentResult(ServiceName1, ServiceName1, ServicePort1, "")},
			})
			testutil.CreateActivationTaskExecution(ctx, k8sClient, ActivationTaskExecution, Namespace,
				TypeGatewayRoute, ActivationTaskExecSpec, "vector-activation-001")

			Eventually(func() bool {
				err := k8sClient.Get(ctx, routeKey, &gwapiv1.HTTPRoute{})
				return k8serrors.IsNotFound(err)
			}, timeout, interval).Should(BeTrue())

			ate := &konfidencev1alpha1.ActivationTaskExecution{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ActivationTaskExecution, Namespace: Namespace}, ate)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(ate.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionSucceeded)).To(BeTrue())
			}, timeout, interval).Should(Succeed())

			stage = testutil.GetStage(ctx, k8sClient, Stage, Namespace)
			Expect(controllerutil.ContainsFinalizer(stage, stageRouteFinalizer)).To(BeTrue())
		})

		It("succeeds when no route exists and no result selects a north-south port", func() {
			ctx := context.Background()
			testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")
			testutil.CreateVectorActivation(ctx, k8sClient, "vector-activation-001", Namespace, Stage, StageVersion, Vector001, VectorDeployment)
			createVectorDeploymentWithResults(ctx, VectorDeployment, map[string]konfidencev1alpha1.ComponentDeploymentResults{
				compA: {deploymentResult(ServiceName1, ServiceName1, ServicePort1, "")},
			})

			testutil.CreateActivationTaskExecution(ctx, k8sClient, ActivationTaskExecution, Namespace,
				TypeGatewayRoute, ActivationTaskExecSpec, "vector-activation-001")

			ate := &konfidencev1alpha1.ActivationTaskExecution{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ActivationTaskExecution, Namespace: Namespace}, ate)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(ate.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionSucceeded)).To(BeTrue())
				g.Expect(testutil.GetHttpRoutes(ctx, k8sClient).Items).To(BeEmpty())
			}, timeout, interval).Should(Succeed())
		})

		It("skips a superseded execution without touching the route", func() {
			ctx := context.Background()
			stage := testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")

			// older StageVersion first, then a strictly newer active one
			testutil.CreateStageVersion(ctx, k8sClient, "sv-old", Namespace, Stage, Vector001)
			time.Sleep(1100 * time.Millisecond)
			testutil.CreateStageVersion(ctx, k8sClient, "sv-new", Namespace, Stage, Vector001)
			testutil.SetStageActiveVersion(ctx, k8sClient, stage, "sv-new")

			testutil.CreateVectorActivation(ctx, k8sClient, "vector-activation-001", Namespace, Stage, "sv-old", Vector001, VectorDeployment)
			createVectorDeploymentWithResults(ctx, VectorDeployment, map[string]konfidencev1alpha1.ComponentDeploymentResults{
				compA: {deploymentResult(ServiceName1, ServiceName1, ServicePort1, "http")},
			})
			testutil.CreateActivationTaskExecution(ctx, k8sClient, ActivationTaskExecution, Namespace,
				TypeGatewayRoute, ActivationTaskExecSpec, "vector-activation-001")

			ate := &konfidencev1alpha1.ActivationTaskExecution{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ActivationTaskExecution, Namespace: Namespace}, ate)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(ate.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionSucceeded)).To(BeTrue())
			}, timeout, interval).Should(Succeed())

			Consistently(func(g Gomega) {
				g.Expect(testutil.GetHttpRoutes(ctx, k8sClient).Items).To(BeEmpty())
			}, time.Second*2, interval).Should(Succeed())
		})
	})

	Context("When the registration sets a gatewayClassName", func() {
		const provisionSpec = `{"gatewayClassName":"eg"}`

		routerKey := types.NamespacedName{Name: defaultGatewayName, Namespace: Namespace}
		routeKey := types.NamespacedName{Name: StageRouteName(Stage), Namespace: Namespace}
		ateKey := types.NamespacedName{Name: ActivationTaskExecution, Namespace: Namespace}

		BeforeEach(func() {
			testutil.CreateGatewayClass(context.Background(), k8sClient, "eg")
			DeferCleanup(testutil.CleanupGatewayClasses, k8sClient)
		})

		activate := func(ctx context.Context, spec string) {
			testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")
			testutil.CreateVectorActivation(ctx, k8sClient, "vector-activation-001", Namespace, Stage, StageVersion, Vector001, VectorDeployment)
			createVectorDeploymentWithResults(ctx, VectorDeployment, map[string]konfidencev1alpha1.ComponentDeploymentResults{
				compA: {deploymentResult(ServiceName1, ServiceName1, ServicePort1, "http")},
			})
			testutil.CreateActivationTaskExecution(ctx, k8sClient, ActivationTaskExecution, Namespace, TypeGatewayRoute, spec, "vector-activation-001")
		}

		eventuallyRouter := func(ctx context.Context) *gwapiv1.Gateway {
			gateway := &gwapiv1.Gateway{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, routerKey, gateway)).To(Succeed())
			}, timeout, interval).Should(Succeed())
			return gateway
		}

		eventuallyCondition := func(ctx context.Context, conditionType, reason string) *metav1.Condition {
			var condition *metav1.Condition
			Eventually(func(g Gomega) {
				ate := &konfidencev1alpha1.ActivationTaskExecution{}
				g.Expect(k8sClient.Get(ctx, ateKey, ate)).To(Succeed())
				condition = meta.FindStatusCondition(ate.Status.Conditions, conditionType)
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(condition.Reason).To(Equal(reason))
			}, routerGatewayPollInterval+timeout, interval).Should(Succeed())
			return condition
		}

		expectNoRoute := func(ctx context.Context) {
			Consistently(func(g Gomega) {
				g.Expect(testutil.GetHttpRoutes(ctx, k8sClient).Items).To(BeEmpty())
			}, time.Second*2, interval).Should(Succeed())
		}

		clusterAddress := func(value string) gwapiv1.GatewayStatusAddress {
			return gwapiv1.GatewayStatusAddress{Value: value, Routability: ptrTo(gwapiv1.GatewayAddressRoutabilityCluster)}
		}

		It("reports InProgress while waiting and attaches the route once the address is cluster-only", func() {
			ctx := context.Background()
			activate(ctx, provisionSpec)

			gateway := eventuallyRouter(ctx)
			Expect(gateway.Labels).To(HaveKeyWithValue(labelProvisionedBy, provisionedByOrchestrator))
			Expect(gateway.Spec.GatewayClassName).To(Equal(gwapiv1.ObjectName("eg")))
			Expect(gateway.Spec.Addresses).To(HaveLen(1))
			Expect(gateway.Spec.Addresses[0].Routability).To(Equal(gwapiv1.GatewayAddressRoutabilityCluster))
			Expect(gateway.Spec.Listeners).To(HaveLen(1))
			Expect(gateway.Spec.Listeners[0].Protocol).To(Equal(gwapiv1.HTTPProtocolType))

			waiting := eventuallyCondition(ctx, konfidencev1alpha1.ActivationTaskExecutionInProgress, reasonWaitingForClusterAddress)
			Expect(waiting.Message).To(ContainSubstring(defaultGatewayName))
			expectNoRoute(ctx)

			testutil.SetGatewayStatus(ctx, k8sClient, gateway, nil, clusterAddress("10.96.0.10"))

			Eventually(func(g Gomega) {
				route := &gwapiv1.HTTPRoute{}
				g.Expect(k8sClient.Get(ctx, routeKey, route)).To(Succeed())
				g.Expect(route.Spec.ParentRefs).To(HaveLen(1))
				g.Expect(route.Spec.ParentRefs[0].Name).To(Equal(gwapiv1.ObjectName(defaultGatewayName)))
			}, routerGatewayPollInterval+timeout, interval).Should(Succeed())
			eventuallyCondition(ctx, konfidencev1alpha1.ActivationTaskExecutionSucceeded, konfidencev1alpha1.ActivationTaskExecutionSucceeded)

			ate := &konfidencev1alpha1.ActivationTaskExecution{}
			Expect(k8sClient.Get(ctx, ateKey, ate)).To(Succeed())
			Expect(meta.FindStatusCondition(ate.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionInProgress)).To(BeNil())
		})

		It("fails the execution and deletes the Gateway when the implementation programs a non-cluster address", func() {
			ctx := context.Background()
			activate(ctx, provisionSpec)

			gateway := eventuallyRouter(ctx)
			testutil.SetGatewayStatus(ctx, k8sClient, gateway,
				[]metav1.Condition{gatewayCondition(gwapiv1.GatewayConditionProgrammed, metav1.ConditionTrue, "Programmed", "")},
				clusterAddress("10.96.0.10"),
				gwapiv1.GatewayStatusAddress{Value: publicAddress},
			)

			failed := eventuallyCondition(ctx, konfidencev1alpha1.ActivationTaskExecutionFailed, reasonAddressNotClusterRoutable)
			Expect(failed.Message).To(ContainSubstring(publicAddress))
			Eventually(func(g Gomega) {
				g.Expect(testutil.GetGateways(ctx, k8sClient).Items).To(BeEmpty())
			}, timeout, interval).Should(Succeed())
			expectNoRoute(ctx)
		})

		It("fails the execution with the implementation's reason when the Gateway is not accepted", func() {
			ctx := context.Background()
			activate(ctx, provisionSpec)

			gateway := eventuallyRouter(ctx)
			testutil.SetGatewayStatus(ctx, k8sClient, gateway,
				[]metav1.Condition{gatewayCondition(gwapiv1.GatewayConditionAccepted, metav1.ConditionFalse, "InvalidParameters", "listener port 80 is reserved")},
			)

			failed := eventuallyCondition(ctx, konfidencev1alpha1.ActivationTaskExecutionFailed, reasonGatewayNotAccepted)
			Expect(failed.Message).To(ContainSubstring("listener port 80 is reserved"))
			expectNoRoute(ctx)
		})

		It("reports a missing GatewayClass without creating a Gateway", func() {
			ctx := context.Background()
			activate(ctx, `{"gatewayClassName":"missing"}`)

			waiting := eventuallyCondition(ctx, konfidencev1alpha1.ActivationTaskExecutionInProgress, reasonGatewayClassNotFound)
			Expect(waiting.Message).To(ContainSubstring("missing"))
			Expect(testutil.GetGateways(ctx, k8sClient).Items).To(BeEmpty())
			expectNoRoute(ctx)
		})

		It("uses an admin-provided konfidence-router without modifying it, even with a generic managed-by label", func() {
			ctx := context.Background()
			admin := &gwapiv1.Gateway{}
			admin.Name = defaultGatewayName
			admin.Namespace = Namespace
			admin.Labels = map[string]string{"app.kubernetes.io/managed-by": "konfidence"}
			admin.Spec.GatewayClassName = "admin-class"
			admin.Spec.Listeners = []gwapiv1.Listener{{Name: "http", Protocol: gwapiv1.HTTPProtocolType, Port: 80}}
			Expect(k8sClient.Create(ctx, admin)).To(Succeed())

			activate(ctx, provisionSpec)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, routeKey, &gwapiv1.HTTPRoute{})).To(Succeed())
			}, timeout, interval).Should(Succeed())

			gateway := eventuallyRouter(ctx)
			Expect(gateway.Labels).ToNot(HaveKey(labelProvisionedBy))
			Expect(gateway.Spec.GatewayClassName).To(Equal(gwapiv1.ObjectName("admin-class")))
			Expect(gateway.Spec.Addresses).To(BeEmpty())
		})

		It("never provisions a Gateway when the registration names one", func() {
			ctx := context.Background()
			activate(ctx, `{"gatewayClassName":"eg","gatewayName":"internal","gatewayNamespace":"edge"}`)

			route := &gwapiv1.HTTPRoute{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, routeKey, route)).To(Succeed())
			}, timeout, interval).Should(Succeed())
			Expect(route.Spec.ParentRefs[0].Name).To(Equal(gwapiv1.ObjectName("internal")))
			Expect(testutil.GetGateways(ctx, k8sClient).Items).To(BeEmpty())
		})
	})

	DescribeTable("evaluateRouterGateway",
		func(gateway *gwapiv1.Gateway, age time.Duration, phase routerGatewayPhase, reason string) {
			now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
			gateway.CreationTimestamp = metav1.NewTime(now.Add(-age))
			state := evaluateRouterGateway(gateway, now)
			Expect(state.phase).To(Equal(phase))
			Expect(state.reason).To(Equal(reason))
			Expect(state.exposed).To(Equal(reason == reasonRoutabilityNotPersisted || reason == reasonAddressNotClusterRoutable))
			if phase != routerGatewayReady {
				Expect(state.message).ToNot(BeEmpty())
			}
		},
		Entry("pruned spec routability (standard-channel CRDs)",
			routerGateway(nil, nil, []gwapiv1.GatewaySpecAddress{{}}),
			time.Second, routerGatewayFailed, reasonRoutabilityNotPersisted),
		Entry("Gateway rejected by the implementation",
			routerGateway([]metav1.Condition{gatewayCondition(gwapiv1.GatewayConditionAccepted, metav1.ConditionFalse, "InvalidParameters", "bad")}, nil, nil),
			time.Second, routerGatewayFailed, reasonGatewayNotAccepted),
		Entry("no status address assigned yet",
			routerGateway(nil, nil, nil),
			time.Second, routerGatewayPending, reasonWaitingForClusterAddress),
		Entry("public address that is not programmed yet",
			routerGateway(nil, []gwapiv1.GatewayStatusAddress{{Value: publicAddress}}, nil),
			time.Second, routerGatewayPending, reasonWaitingForClusterAddress),
		Entry("programmed with an address that ignores routability",
			routerGateway([]metav1.Condition{gatewayCondition(gwapiv1.GatewayConditionProgrammed, metav1.ConditionTrue, "Programmed", "")},
				[]gwapiv1.GatewayStatusAddress{{Value: publicAddress}}, nil),
			time.Second, routerGatewayFailed, reasonAddressNotClusterRoutable),
		Entry("no address after the readiness timeout (no controller serves the class)",
			routerGateway(nil, nil, nil),
			routerGatewayReadyTimeout+time.Second, routerGatewayFailed, reasonGatewayNotReady),
		Entry("every status address is cluster-routable",
			routerGateway(nil, []gwapiv1.GatewayStatusAddress{{Value: "10.96.0.10", Routability: ptrTo(gwapiv1.GatewayAddressRoutabilityCluster)}}, nil),
			time.Second, routerGatewayReady, ""),
	)

	DescribeTable("missingGatewayClassState",
		func(waited time.Duration, phase routerGatewayPhase) {
			now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
			state := missingGatewayClassState("eg", now.Add(-waited), now)
			Expect(state.phase).To(Equal(phase))
			Expect(state.reason).To(Equal(reasonGatewayClassNotFound))
			Expect(state.message).To(ContainSubstring("eg"))
		},
		Entry("within the readiness timeout", time.Second, routerGatewayPending),
		Entry("after the readiness timeout", routerGatewayReadyTimeout+time.Second, routerGatewayFailed),
	)

	Context("When a Stage is deleted", func() {
		It("removes the per-stage route and releases the finalizer", func() {
			ctx := context.Background()
			stage := testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			controllerutil.AddFinalizer(stage, stageRouteFinalizer)
			Expect(k8sClient.Update(ctx, stage)).To(Succeed())
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")

			route := &gwapiv1.HTTPRoute{}
			route.Name = StageRouteName(Stage)
			route.Namespace = Namespace
			route.Spec.ParentRefs = []gwapiv1.ParentReference{{Name: defaultGatewayName}}
			Expect(k8sClient.Create(ctx, route)).To(Succeed())

			Expect(k8sClient.Delete(ctx, stage)).To(Succeed())

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: StageRouteName(Stage), Namespace: Namespace}, &gwapiv1.HTTPRoute{})
				g.Expect(err).To(HaveOccurred())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: Stage, Namespace: Namespace}, &konfidencev1alpha1.Stage{})
				g.Expect(err).To(HaveOccurred())
			}, timeout, interval).Should(Succeed())
		})

		It("releases the finalizer when the per-stage route is already absent", func() {
			ctx := context.Background()
			stage := testutil.CreateStage(ctx, k8sClient, Stage, Namespace)
			controllerutil.AddFinalizer(stage, stageRouteFinalizer)
			Expect(k8sClient.Update(ctx, stage)).To(Succeed())
			testutil.CreateReadyLocalDeploymentTarget(ctx, k8sClient, "local-target", Namespace, "helm.konfidence.cloud")

			Expect(k8sClient.Delete(ctx, stage)).To(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: Stage, Namespace: Namespace}, &konfidencev1alpha1.Stage{})
				return k8serrors.IsNotFound(err)
			}, timeout, interval).Should(BeTrue())
		})
	})
})

// publicAddress is a TEST-NET-3 address standing in for an externally reachable Gateway address.
const publicAddress = "203.0.113.7"

func ptrTo[T any](v T) *T { return &v }

func gatewayCondition(conditionType gwapiv1.GatewayConditionType, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:               string(conditionType),
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}
}

// routerGateway builds a provisioned konfidence-router; nil spec addresses mean the request persisted.
func routerGateway(conditions []metav1.Condition, addresses []gwapiv1.GatewayStatusAddress, specAddresses []gwapiv1.GatewaySpecAddress) *gwapiv1.Gateway {
	gateway := newRouterGateway("default", "eg")
	if specAddresses != nil {
		gateway.Spec.Addresses = specAddresses
	}
	gateway.Status.Conditions = conditions
	gateway.Status.Addresses = addresses
	return gateway
}

func verifyRule(rule gwapiv1.HTTPRouteRule, stage, resultName, serviceName string, port gwapiv1.PortNumber, vectorDeployment string) {
	// Header-only selection: stage + service. Any path is the API-defaulted catch-all "/".
	Expect(rule.Matches).To(HaveLen(1))
	if rule.Matches[0].Path != nil {
		Expect(*rule.Matches[0].Path.Value).To(Equal("/"))
	}
	Expect(rule.Matches[0].Headers).To(HaveLen(2))
	Expect(rule.Matches[0].Headers[0].Name).To(Equal(gwapiv1.HTTPHeaderName(headerStage)))
	Expect(rule.Matches[0].Headers[0].Value).To(Equal(stage))
	Expect(rule.Matches[0].Headers[1].Name).To(Equal(gwapiv1.HTTPHeaderName(headerService)))
	Expect(rule.Matches[0].Headers[1].Value).To(Equal(resultName))

	Expect(rule.Filters).To(HaveLen(1))
	hm := rule.Filters[0].RequestHeaderModifier
	Expect(hm.Set).To(HaveLen(1))
	Expect(hm.Set[0].Name).To(Equal(gwapiv1.HTTPHeaderName(headerRoutingKey)))
	Expect(hm.Set[0].Value).To(Equal(vectorDeployment))
	Expect(hm.Remove).To(ConsistOf(headerStage, headerService))

	Expect(rule.BackendRefs).To(HaveLen(1))
	Expect(rule.BackendRefs[0].Name).To(Equal(gwapiv1.ObjectName(serviceName)))
	Expect(*rule.BackendRefs[0].Port).To(Equal(port))
}
