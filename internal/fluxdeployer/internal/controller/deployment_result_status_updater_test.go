package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/deploymenttarget"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/pkg/deploymentresult"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type resultTargetClientProvider struct {
	client client.Client
}

func (p resultTargetClientProvider) ClientForTarget(_ context.Context, _ *konfidencev1alpha1.DeploymentTarget) (client.Client, error) {
	return p.client, nil
}

type failingServiceListClient struct {
	client.Client
}

func (c failingServiceListClient) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return errors.New("remote service list denied")
}

const (
	candidatesResult = "candidates"
	apiPortName      = "api"
	missingName      = "missing"
	validResult      = "valid"
	dnsPortName      = "dns"
	artifactName     = "artifact"
	landscapeNS      = "landscape"
)

func localReadyTarget(namespace string, artifactType konfidencev1alpha1.ArtifactType) *konfidencev1alpha1.DeploymentTarget {
	return &konfidencev1alpha1.DeploymentTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: namespace},
		Spec:       konfidencev1alpha1.DeploymentTargetSpec{ArtifactType: artifactType},
		Status: konfidencev1alpha1.DeploymentTargetStatus{Conditions: []metav1.Condition{{
			Type:   konfidencev1alpha1.DeploymentTargetReadyCondition,
			Status: metav1.ConditionTrue,
		}}},
	}
}

func svc(name, ns string, annotations map[string]string, ports ...corev1.ServicePort) corev1.Service {
	return corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: annotations},
		Spec:       corev1.ServiceSpec{Ports: ports},
	}
}

func tcpPort(name string, port int32) corev1.ServicePort {
	return corev1.ServicePort{Name: name, Port: port, Protocol: corev1.ProtocolTCP}
}

func serviceSpec(t *testing.T, result konfidencev1alpha1.DeploymentResult) deploymentresult.ServiceSpec {
	t.Helper()
	var spec deploymentresult.ServiceSpec
	if err := json.Unmarshal(result.Spec.Raw, &spec); err != nil {
		t.Fatalf("unmarshal spec for %q: %v", result.Name, err)
	}
	return spec
}

func TestMapServicesToDeploymentResults_SelectsNamedTCPPortAndPreservesAllPorts(t *testing.T) {
	list := &corev1.ServiceList{Items: []corev1.Service{
		svc("candidates-7f3a", "landscape", map[string]string{
			annotationDeploymentResult:           candidatesResult,
			"konfidence.cloud/exposed-port-name": apiPortName,
		}, tcpPort("admin", 8081), tcpPort(apiPortName, 80)),
	}}

	if err := validateExposePorts(list); err != nil {
		t.Fatalf("validateExposePorts: %v", err)
	}
	results, err := mapServicesToDeploymentResults(list)
	if err != nil {
		t.Fatalf("mapServicesToDeploymentResults: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results: got %d, want 1", len(results))
	}

	spec := serviceSpec(t, results[0])
	if spec.K8sName != "candidates-7f3a" || spec.Namespace != "landscape" {
		t.Errorf("spec identity: got %q/%q", spec.Namespace, spec.K8sName)
	}
	if len(spec.ServicePorts) != 2 {
		t.Fatalf("ServicePorts: got %d, want 2", len(spec.ServicePorts))
	}
	if spec.IngressExposedPortName != apiPortName {
		t.Errorf("IngressExposedPortName: got %q, want api", spec.IngressExposedPortName)
	}
	var rawSpec map[string]any
	if err := json.Unmarshal(results[0].Spec.Raw, &rawSpec); err != nil {
		t.Fatalf("unmarshal raw spec: %v", err)
	}
	if got := rawSpec["IngressExposedPortName"]; got != apiPortName {
		t.Errorf("serialized IngressExposedPortName: got %#v, want %q", got, apiPortName)
	}
	if _, ok := rawSpec["NorthSouthPort"]; ok {
		t.Error("serialized spec retains obsolete NorthSouthPort key")
	}
}

func TestMapServicesToDeploymentResults_EmptySelectionOptsOut(t *testing.T) {
	list := &corev1.ServiceList{Items: []corev1.Service{
		svc(missingName, "landscape", map[string]string{annotationDeploymentResult: missingName}, tcpPort("http", 80)),
		svc("empty", "landscape", map[string]string{
			annotationDeploymentResult: "empty",
			annotationExposedPortName:  "",
		}, tcpPort("http", 81)),
	}}

	if err := validateExposePorts(list); err != nil {
		t.Fatalf("validateExposePorts: %v", err)
	}
	results, err := mapServicesToDeploymentResults(list)
	if err != nil {
		t.Fatalf("mapServicesToDeploymentResults: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results: got %d, want 2", len(results))
	}
	for _, result := range results {
		spec := serviceSpec(t, result)
		if len(spec.ServicePorts) != 1 {
			t.Errorf("ServicePorts for %q: got %d, want 1", result.Name, len(spec.ServicePorts))
		}
		if spec.IngressExposedPortName != "" {
			t.Errorf("IngressExposedPortName for %q: got %q, want empty", result.Name, spec.IngressExposedPortName)
		}
		var rawSpec map[string]any
		if err := json.Unmarshal(result.Spec.Raw, &rawSpec); err != nil {
			t.Fatalf("unmarshal raw spec for %q: %v", result.Name, err)
		}
		if _, ok := rawSpec["IngressExposedPortName"]; ok {
			t.Errorf("serialized IngressExposedPortName for %q: got present, want omitted", result.Name)
		}
	}
}

func TestMapServicesToDeploymentResults_IgnoresMissingOrEmptyIdentityBeforeExposure(t *testing.T) {
	list := &corev1.ServiceList{Items: []corev1.Service{
		svc(missingName, "landscape", map[string]string{annotationExposedPortName: missingName}, tcpPort("http", 80)),
		svc("empty", "landscape", map[string]string{
			annotationDeploymentResult: "",
			annotationExposedPortName:  missingName,
		}, tcpPort("http", 81)),
	}}

	if err := validateExposePorts(list); err != nil {
		t.Fatalf("validateExposePorts: %v", err)
	}
	results, err := mapServicesToDeploymentResults(list)
	if err != nil {
		t.Fatalf("mapServicesToDeploymentResults: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("results: got %d, want 0", len(results))
	}
}

func TestValidateExposePorts_ReturnsFirstInvalidSelection(t *testing.T) {
	list := &corev1.ServiceList{Items: []corev1.Service{
		svc(validResult, "landscape", map[string]string{
			annotationDeploymentResult: validResult,
			annotationExposedPortName:  apiPortName,
		}, tcpPort("admin", 8081), tcpPort(apiPortName, 80)),
		svc(missingName, "landscape", map[string]string{
			annotationDeploymentResult: missingName,
			annotationExposedPortName:  " api ",
		}, tcpPort("admin", 8081), tcpPort(apiPortName, 80)),
		svc("udp", "landscape", map[string]string{
			annotationDeploymentResult: "udp",
			annotationExposedPortName:  dnsPortName,
		}, corev1.ServicePort{Name: dnsPortName, Port: 53, Protocol: corev1.ProtocolUDP}),
	}}

	err := validateExposePorts(list)
	if err == nil {
		t.Fatal("validateExposePorts: got nil, want invalid selection")
	}
	if err.reason != artifactDeploymentStalledReasonExposePortNotFound {
		t.Errorf("reason: got %q, want %q", err.reason, artifactDeploymentStalledReasonExposePortNotFound)
	}
	wantMessage := "Service \"missing\": annotation \"konfidence.cloud/exposed-port-name\" names port \" api \", but no Service port has that name " +
		"(available ports: \"admin\"/TCP, \"api\"/TCP)"
	if err.Error() != wantMessage {
		t.Errorf("message: got %q, want %q", err.Error(), wantMessage)
	}
}

func TestValidateExposePorts_ReportsServicesInNameOrder(t *testing.T) {
	list := &corev1.ServiceList{Items: []corev1.Service{
		svc("b", "landscape", map[string]string{annotationDeploymentResult: "b", annotationExposedPortName: missingName}, tcpPort("http", 80)),
		svc("a", "landscape", map[string]string{annotationDeploymentResult: "a", annotationExposedPortName: missingName}, tcpPort("http", 80)),
	}}

	err := validateExposePorts(list)
	if err == nil || !strings.HasPrefix(err.Error(), `Service "a"`) {
		t.Fatalf("expected the error to name Service \"a\", got %v", err)
	}
}

func TestValidateExposePorts_MatchesPortNamesExactly(t *testing.T) {
	for _, selectedPort := range []string{"API", " api ", "80"} {
		t.Run(selectedPort, func(t *testing.T) {
			list := &corev1.ServiceList{Items: []corev1.Service{
				svc("service", "landscape", map[string]string{
					annotationDeploymentResult: "result",
					annotationExposedPortName:  selectedPort,
				}, tcpPort(apiPortName, 80)),
			}}

			err := validateExposePorts(list)
			if err == nil || err.reason != artifactDeploymentStalledReasonExposePortNotFound {
				t.Fatalf("validateExposePorts: got %#v, want not-found error", err)
			}
		})
	}
}

func TestValidateExposePorts_UnsupportedProtocolDeterminesReason(t *testing.T) {
	tests := []struct {
		name     string
		portName string
		port     int32
		protocol corev1.Protocol
		message  string
	}{
		{
			name:     "UDP",
			portName: dnsPortName,
			port:     53,
			protocol: corev1.ProtocolUDP,
			message:  `Service "dns": annotation "konfidence.cloud/exposed-port-name" names port "dns", which uses unsupported protocol "UDP" (only TCP is supported)`,
		},
		{
			name:     "SCTP",
			portName: "events",
			port:     9000,
			protocol: corev1.ProtocolSCTP,
			message: `Service "events": annotation "konfidence.cloud/exposed-port-name" names port "events", ` +
				`which uses unsupported protocol "SCTP" (only TCP is supported)`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			list := &corev1.ServiceList{Items: []corev1.Service{
				svc(test.portName, "landscape", map[string]string{
					annotationDeploymentResult: test.portName,
					annotationExposedPortName:  test.portName,
				}, corev1.ServicePort{Name: test.portName, Port: test.port, Protocol: test.protocol}),
			}}

			err := validateExposePorts(list)
			if err == nil {
				t.Fatal("validateExposePorts: got nil, want unsupported protocol")
			}
			if err.reason != artifactDeploymentStalledReasonExposePortUnsupportedProtocol {
				t.Errorf("reason: got %q, want %q", err.reason, artifactDeploymentStalledReasonExposePortUnsupportedProtocol)
			}
			if err.Error() != test.message {
				t.Errorf("message: got %q, want %q", err.Error(), test.message)
			}
		})
	}
}

func TestValidateExposePorts_DoesNotSelectUnnamedPortImplicitly(t *testing.T) {
	list := &corev1.ServiceList{Items: []corev1.Service{
		svc("service", "landscape", map[string]string{
			annotationDeploymentResult: "result",
			annotationExposedPortName:  "http",
		}, tcpPort("", 8080)),
	}}

	err := validateExposePorts(list)
	if err == nil {
		t.Fatal("validateExposePorts: got nil, want not-found error")
	}
	if err.reason != artifactDeploymentStalledReasonExposePortNotFound {
		t.Errorf("reason: got %q, want %q", err.reason, artifactDeploymentStalledReasonExposePortNotFound)
	}
	wantMessage := `Service "service": annotation "konfidence.cloud/exposed-port-name" names port "http", ` +
		`but no Service port has that name (available ports: ""/TCP)`
	if err.Error() != wantMessage {
		t.Errorf("message: got %q, want %q", err.Error(), wantMessage)
	}
}

func TestMapServicesToDeploymentResults_RejectsDuplicateNameType(t *testing.T) {
	list := &corev1.ServiceList{Items: []corev1.Service{
		svc("candidates-b2", "shop", map[string]string{annotationDeploymentResult: candidatesResult}, tcpPort("http", 80)),
		svc("candidates-a1", "shop", map[string]string{annotationDeploymentResult: candidatesResult}, tcpPort("http", 80)),
	}}

	_, err := mapServicesToDeploymentResults(list)
	if !errors.Is(err, errDeploymentResultNotUnique) {
		t.Fatalf("expected errDeploymentResultNotUnique for duplicate (name, type), got %v", err)
	}
	if !strings.Contains(err.Error(), `services "candidates-a1" and "candidates-b2"`) {
		t.Errorf("expected the Services named in sorted order, got %v", err)
	}
}

func TestDeploymentResultStatusUpdater_RejectsAllResultsAndPublishesExposureFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add Konfidence scheme: %v", err)
	}

	deployment := &konfidencev1alpha1.ArtifactDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: artifactName, Namespace: "landscape", Generation: 4},
		Status: konfidencev1alpha1.ArtifactDeploymentStatus{Conditions: []metav1.Condition{
			{Type: konfidencev1alpha1.ArtifactFetchedCondition, Status: metav1.ConditionTrue},
			{Type: konfidencev1alpha1.ArtifactDeployedCondition, Status: metav1.ConditionTrue},
			{Type: konfidencev1alpha1.AppHealthyCondition, Status: metav1.ConditionTrue},
		}},
	}
	service := svc(apiPortName, "landscape", map[string]string{
		annotationDeploymentResult: apiPortName,
		annotationExposedPortName:  missingName,
	}, tcpPort("http", 80))
	service.Labels = map[string]string{labelArtifactDeployment: artifactName}
	validService := svc("valid", "landscape", map[string]string{
		annotationDeploymentResult: validResult,
		annotationExposedPortName:  apiPortName,
	}, tcpPort(apiPortName, 80))
	validService.Labels = map[string]string{labelArtifactDeployment: artifactName}

	target := localReadyTarget("landscape", deployment.ArtifactType())
	local := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&service, &validService, target).Build()
	provider, err := deploymenttarget.NewKubernetesClientProvider(local, local)
	if err != nil {
		t.Fatal(err)
	}
	updater := &DeploymentResultStatusUpdater{
		Client:         local,
		ClientProvider: provider,
	}
	if err := updater.MutateStatus(context.Background(), deployment); err != nil {
		t.Fatalf("MutateStatus: %v", err)
	}
	if err := (&ReadyConditionStatusUpdater{}).MutateStatus(context.Background(), deployment); err != nil {
		t.Fatalf("Ready MutateStatus: %v", err)
	}
	markStalled(deployment, deploymentResultStall(deployment))

	if len(deployment.Status.DeploymentResults) != 0 {
		t.Fatalf("DeploymentResults: got %d, want none", len(deployment.Status.DeploymentResults))
	}
	created := meta.FindStatusCondition(deployment.Status.Conditions, konfidencev1alpha1.DeploymentResultCreatedCondition)
	if created == nil || created.Status != metav1.ConditionFalse || created.Reason != artifactDeploymentStalledReasonExposePortNotFound {
		t.Errorf("DeploymentResultCreated: got %#v, want False/%s", created, artifactDeploymentStalledReasonExposePortNotFound)
	}
	ready := meta.FindStatusCondition(deployment.Status.Conditions, konfidencev1alpha1.ArtifactDeploymentReadyCondition)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != artifactDeploymentStalledReasonExposePortNotFound {
		t.Errorf("Ready: got %#v, want False/%s", ready, artifactDeploymentStalledReasonExposePortNotFound)
	}
	stalled := meta.FindStatusCondition(deployment.Status.Conditions, konfidencev1alpha1.StalledCondition)
	if stalled == nil || stalled.Status != metav1.ConditionTrue || stalled.Reason != artifactDeploymentStalledReasonExposePortNotFound {
		t.Errorf("Stalled: got %#v, want True/%s", stalled, artifactDeploymentStalledReasonExposePortNotFound)
	}
}

func TestDeploymentResultStatusUpdater_ClearsExposureFailureOnceFixed(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	service := svc(apiPortName, "landscape", map[string]string{
		annotationDeploymentResult: apiPortName,
		annotationExposedPortName:  apiPortName,
	}, tcpPort(apiPortName, 80))
	service.Labels = map[string]string{labelArtifactDeployment: artifactName}
	deployment := &konfidencev1alpha1.ArtifactDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: artifactName, Namespace: service.Namespace},
		Status: konfidencev1alpha1.ArtifactDeploymentStatus{
			Conditions: []metav1.Condition{
				{Type: konfidencev1alpha1.ArtifactDeployedCondition, Status: metav1.ConditionTrue},
				{
					Type:   konfidencev1alpha1.DeploymentResultCreatedCondition,
					Status: metav1.ConditionFalse,
					Reason: artifactDeploymentStalledReasonExposePortUnsupportedProtocol,
				},
			},
		},
	}

	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add Konfidence scheme: %v", err)
	}
	target := localReadyTarget("landscape", deployment.ArtifactType())
	local := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&service, target).Build()
	provider, err := deploymenttarget.NewKubernetesClientProvider(local, local)
	if err != nil {
		t.Fatal(err)
	}
	updater := &DeploymentResultStatusUpdater{
		Client:         local,
		ClientProvider: provider,
	}
	if err := updater.MutateStatus(context.Background(), deployment); err != nil {
		t.Fatalf("MutateStatus: %v", err)
	}
	if len(deployment.Status.DeploymentResults) != 1 {
		t.Fatalf("DeploymentResults: got %d, want 1", len(deployment.Status.DeploymentResults))
	}
	if !meta.IsStatusConditionTrue(deployment.Status.Conditions, konfidencev1alpha1.DeploymentResultCreatedCondition) {
		t.Error("DeploymentResultCreated: got non-true, want true")
	}
	if cause := deploymentResultStall(deployment); cause != nil {
		t.Errorf("stall cause: got %+v, want none", cause)
	}
}

func TestDeploymentResultStatusUpdater_DiscoversServicesOnlyOnTarget(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	deployment := &konfidencev1alpha1.ArtifactDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: artifactName, Namespace: landscapeNS},
		Status: konfidencev1alpha1.ArtifactDeploymentStatus{Conditions: []metav1.Condition{
			{Type: konfidencev1alpha1.ArtifactDeployedCondition, Status: metav1.ConditionTrue},
		}},
	}
	service := svc("remote-service", deployment.Namespace, map[string]string{
		annotationDeploymentResult: candidatesResult,
	}, tcpPort(apiPortName, 80))
	service.Labels = map[string]string{labelArtifactDeployment: artifactName}
	local := fake.NewClientBuilder().WithScheme(scheme).WithObjects(localReadyTarget(deployment.Namespace, deployment.ArtifactType())).Build()
	remote := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&service).Build()

	updater := &DeploymentResultStatusUpdater{Client: local, ClientProvider: resultTargetClientProvider{client: remote}}
	if err := updater.MutateStatus(context.Background(), deployment); err != nil {
		t.Fatalf("MutateStatus: %v", err)
	}
	if len(deployment.Status.DeploymentResults) != 1 {
		t.Fatalf("DeploymentResults: got %d, want 1 from remote cluster", len(deployment.Status.DeploymentResults))
	}
	if spec := serviceSpec(t, deployment.Status.DeploymentResults[0]); spec.K8sName != service.Name {
		t.Errorf("service name: got %q, want %q", spec.K8sName, service.Name)
	}
}

func TestDeploymentResultStatusUpdater_RemoteListFailurePreservesResults(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := konfidencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	deployment := &konfidencev1alpha1.ArtifactDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: artifactName, Namespace: landscapeNS},
		Status: konfidencev1alpha1.ArtifactDeploymentStatus{
			DeploymentResults: []konfidencev1alpha1.DeploymentResult{{Name: candidatesResult}},
			Conditions: []metav1.Condition{
				{Type: konfidencev1alpha1.ArtifactFetchedCondition, Status: metav1.ConditionTrue},
				{Type: konfidencev1alpha1.ArtifactDeployedCondition, Status: metav1.ConditionTrue},
				{Type: konfidencev1alpha1.AppHealthyCondition, Status: metav1.ConditionTrue},
				{Type: konfidencev1alpha1.DeploymentResultCreatedCondition, Status: metav1.ConditionTrue},
				{Type: konfidencev1alpha1.ArtifactDeploymentReadyCondition, Status: metav1.ConditionTrue},
			},
		},
	}
	local := fake.NewClientBuilder().WithScheme(scheme).WithObjects(localReadyTarget(deployment.Namespace, deployment.ArtifactType())).Build()
	updater := &DeploymentResultStatusUpdater{
		Client: local, ClientProvider: resultTargetClientProvider{client: failingServiceListClient{Client: local}},
	}
	err := updater.MutateStatus(context.Background(), deployment)
	if err == nil || !strings.Contains(err.Error(), "remote service list denied") {
		t.Fatalf("MutateStatus: got %v, want remote list error", err)
	}
	if err := (&ReadyConditionStatusUpdater{}).MutateStatus(context.Background(), deployment); err != nil {
		t.Fatal(err)
	}
	if len(deployment.Status.DeploymentResults) != 1 || deployment.Status.DeploymentResults[0].Name != candidatesResult {
		t.Errorf("DeploymentResults: got %+v, want the previously published result", deployment.Status.DeploymentResults)
	}
	for _, conditionType := range []string{konfidencev1alpha1.DeploymentResultCreatedCondition, konfidencev1alpha1.ArtifactDeploymentReadyCondition} {
		condition := meta.FindStatusCondition(deployment.Status.Conditions, conditionType)
		if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != deploymentResultDiscoveryFailed ||
			!strings.Contains(condition.Message, "remote service list denied") {
			t.Errorf("%s: got %#v, want False/%s with remote error", conditionType, condition, deploymentResultDiscoveryFailed)
		}
	}
}
