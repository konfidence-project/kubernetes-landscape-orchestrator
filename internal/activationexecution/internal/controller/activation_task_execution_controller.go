package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"time"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	pkgctrl "github.com/konfidence-project/konfidence/pkg/controller"
	targethelpers "github.com/konfidence-project/konfidence/pkg/deployer/deploymenttarget"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal"
	"github.com/konfidence-project/kubernetes-landscape-orchestrator/pkg/deploymentresult"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const ActivationTaskExecutionControllerName = "kubernetes-activation-task-execution-controller"

type RuntimeClientProvider interface {
	ClientForTarget(ctx context.Context, target *konfidencev1alpha1.DeploymentTarget) (client.Client, error)
}

// ActivationTaskExecutionReconciler manages a stage's HTTPRoute on the configured Gateway.
// The route matches x-konfidence-stage and x-konfidence-service, sets the routing key
// for the active vector, and forwards requests to Services from its deployment results.
type ActivationTaskExecutionReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	Recorder       events.EventRecorder
	ClientProvider RuntimeClientProvider
}

// gatewayRouteConfig is the optional per-landscape configuration carried verbatim in the ActivationTaskRegistration
// (hence the ActivationTaskExecution) Spec.Spec.
//
// TODO(konfidence-project/konfidence#391, ADR-0036): move this configuration onto the DeploymentTarget once it carries
// per-landscape routing parameters. The current registration-blob location is interim.
type gatewayRouteConfig struct {
	// GatewayName is the Gateway the HTTPRoutes attach to; defaults to konfidence-router.
	GatewayName string `json:"gatewayName,omitempty"`
	// GatewayNamespace is the Gateway namespace; defaults to the landscape namespace.
	GatewayNamespace string `json:"gatewayNamespace,omitempty"`
	// GatewayClassName lets Konfidence provision a cluster-internal konfidence-router when the landscape has none.
	// It has no effect when GatewayName or GatewayNamespace names an admin-provided Gateway.
	GatewayClassName string `json:"gatewayClassName,omitempty"`

	provisionsGateway bool
}

// +kubebuilder:rbac:groups=konfidence.cloud,resources=activationtaskexecutions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=konfidence.cloud,resources=activationtaskexecutions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=konfidence.cloud,resources=vectoractivations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=konfidence.cloud,resources=vectoractivations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=konfidence.cloud,resources=vectordeployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=konfidence.cloud,resources=vectordeployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=konfidence.cloud,resources=stages,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=konfidence.cloud,resources=stageversions,verbs=get;list;watch
// +kubebuilder:rbac:groups=konfidence.cloud,resources=deploymenttargets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *ActivationTaskExecutionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Info("Reconcile started...")

	activationTaskExecution := &konfidencev1alpha1.ActivationTaskExecution{}
	if err := r.Get(ctx, req.NamespacedName, activationTaskExecution); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	originalActivationTaskExecution := activationTaskExecution.DeepCopy()
	patch := client.MergeFrom(originalActivationTaskExecution)
	result, err := r.reconcileActivationTaskExecution(ctx, req, activationTaskExecution)

	if !reflect.DeepEqual(activationTaskExecution.Status, originalActivationTaskExecution.Status) {
		if patchError := r.Client.Status().Patch(ctx, activationTaskExecution, patch); patchError != nil {
			patchErrorMessage := "unable to update activationTaskExecution status"

			if err != nil {
				reconcileError := fmt.Errorf("an error occurred while reconciling activationTaskExecution: %w", err)
				return ctrl.Result{}, fmt.Errorf("%s: %w; %w", patchErrorMessage, patchError, reconcileError)
			}

			return ctrl.Result{}, fmt.Errorf("%s: %w", patchErrorMessage, patchError)
		}
	}

	return result, err
}

func (r *ActivationTaskExecutionReconciler) reconcileActivationTaskExecution(
	ctx context.Context, req ctrl.Request, activationTaskExecution *konfidencev1alpha1.ActivationTaskExecution,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// A failed execution fails its VectorActivation; a new activation creates a new execution to retry.
	if meta.IsStatusConditionTrue(activationTaskExecution.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionFailed) {
		return ctrl.Result{}, nil
	}

	vectorActivation := &konfidencev1alpha1.VectorActivation{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: req.Namespace,
		Name:      activationTaskExecution.Spec.VectorActivation,
	}, vectorActivation); err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to fetch vectorActivation: %w", err)
	}

	// A superseded execution (an older activation re-reconciled, e.g. on restart) must not revert the stage's route.
	superseded, err := r.isSuperseded(ctx, req.Namespace, vectorActivation)
	if err != nil {
		return ctrl.Result{}, err
	}
	if superseded {
		log.Info("skipping superseded activationTaskExecution", "stage", vectorActivation.Spec.Stage)
		r.markSucceeded(activationTaskExecution)
		return ctrl.Result{}, nil
	}

	config, err := parseGatewayRouteConfig(activationTaskExecution)
	if err != nil {
		return ctrl.Result{}, err
	}

	vectorData, err := r.resolveVectorData(ctx, vectorActivation)
	if err != nil {
		return ctrl.Result{}, err
	}

	routeSpec, err := buildRouteSpec(config, vectorActivation.Spec.Stage, vectorData)
	if err != nil {
		return ctrl.Result{}, err
	}

	if len(routeSpec.Rules) > 0 && len(vectorActivation.Spec.ArtifactTypes) == 0 {
		return ctrl.Result{}, fmt.Errorf("VectorActivation %s has routable results but no artifact types", vectorActivation.Name)
	}

	targetClients, err := r.clientsByArtifactType(ctx, req.Namespace, vectorActivation.Spec.ArtifactTypes)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to fetch target clients: %w", err)
	}

	stage := &konfidencev1alpha1.Stage{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: req.Namespace, Name: vectorActivation.Spec.Stage}, stage); err != nil {
		return ctrl.Result{}, err
	}

	previousTargets, err := recordedRouteTargets(stage)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Record destinations before writing anything remotely. Even a failed
	// activation must leave enough information for Stage deletion to clean up.
	if len(routeSpec.Rules) > 0 {
		if err := recordRouteTargets(ctx, r.Client, types.NamespacedName{Namespace: req.Namespace, Name: stage.Name}, targetClients.Types()); err != nil {
			return ctrl.Result{}, fmt.Errorf("record route targets for Stage %s: %w", stage.Name, err)
		}
	}

	if err := r.deleteObsoleteRoutes(ctx, req.Namespace, stage.Name, previousTargets, targetClients, len(routeSpec.Rules) > 0); err != nil {
		return ctrl.Result{}, err
	}

	if len(routeSpec.Rules) == 0 {
		log.Info("no routable deployment results, removed routes", "stage", stage.Name)
	} else {
		for _, artifactType := range targetClients.Types() {
			targetClient := targetClients[artifactType]
			if config.provisionsGateway {
				state, err := ensureRouterGateway(ctx, targetClient, req.Namespace, config.GatewayClassName,
					activationTaskExecution.CreationTimestamp.Time, time.Now())
				if err != nil {
					return ctrl.Result{}, err
				}
				if state.phase != routerGatewayReady {
					return r.reportRouterGateway(activationTaskExecution, state), nil
				}
			}
			if err := r.applyStageRoute(ctx, targetClient, req.Namespace, vectorActivation.Spec.Stage, routeSpec); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	r.Recorder.Eventf(activationTaskExecution, nil, corev1.EventTypeNormal, "RouteApplied", "RouteApplied",
		"Applied HTTPRoute for stage %s", vectorActivation.Spec.Stage)
	r.markSucceeded(activationTaskExecution)
	log.Info("ActivationTaskExecution reconciled", "stage", vectorActivation.Spec.Stage)
	return ctrl.Result{}, nil
}

// deleteObsoleteRoutes deletes stale routes before applying the new spec: two
// different targets may point to the same cluster. With no rules, also visit
// current targets even if they have not yet been recorded on the Stage.
func (r *ActivationTaskExecutionReconciler) deleteObsoleteRoutes(
	ctx context.Context, namespace, stage string, previousTargets []konfidencev1alpha1.ArtifactType,
	targetClients TargetClients, hasRules bool,
) error {
	toDelete := make(map[konfidencev1alpha1.ArtifactType]bool)
	for _, artifactType := range previousTargets {
		if !hasRules || targetClients[artifactType] == nil {
			toDelete[artifactType] = true
		}
	}
	if !hasRules {
		for artifactType := range targetClients {
			toDelete[artifactType] = true
		}
	}

	var cleaned []konfidencev1alpha1.ArtifactType
	for _, artifactType := range sortedArtifactTypes(toDelete) {
		targetClient := targetClients[artifactType]
		if targetClient == nil {
			target, err := targethelpers.FindReady(ctx, r.Client, namespace, artifactType)
			if errors.IsNotFound(err) {
				// Unready or removed targets are treated as absent; their old
				// routes cannot be cleaned up through this target.
				cleaned = append(cleaned, artifactType)
				continue
			}
			if err != nil {
				return err
			}
			targetClient, err = r.ClientProvider.ClientForTarget(ctx, target)
			if err != nil {
				return err
			}
		}
		if err := deleteStageRoute(ctx, targetClient, namespace, stage); err != nil {
			return err
		}
		cleaned = append(cleaned, artifactType)
	}
	if len(cleaned) > 0 {
		if err := forgetRouteTargets(ctx, r.Client, types.NamespacedName{Namespace: namespace, Name: stage}, cleaned); err != nil {
			return err
		}
	}
	return nil
}

type TargetClients map[konfidencev1alpha1.ArtifactType]client.Client

func (tc TargetClients) Types() []konfidencev1alpha1.ArtifactType {
	artifactTypes := make([]konfidencev1alpha1.ArtifactType, 0, len(tc))
	for artifactType := range tc {
		artifactTypes = append(artifactTypes, artifactType)
	}
	sort.Slice(artifactTypes, func(i, j int) bool { return artifactTypes[i] < artifactTypes[j] })
	return artifactTypes
}

func sortedArtifactTypes(artifactTypes map[konfidencev1alpha1.ArtifactType]bool) []konfidencev1alpha1.ArtifactType {
	result := make([]konfidencev1alpha1.ArtifactType, 0, len(artifactTypes))
	for artifactType := range artifactTypes {
		result = append(result, artifactType)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}

func (r *ActivationTaskExecutionReconciler) clientsByArtifactType(
	ctx context.Context, namespace string, artifactTypes []konfidencev1alpha1.ArtifactType,
) (TargetClients, error) {
	current := make(TargetClients)
	for _, artifactType := range artifactTypes {
		// Other deployers own the remaining types, and their targets need not point at a cluster.
		if !internal.SupportedArtifactTypes.Contains(artifactType) {
			continue
		}
		target, err := targethelpers.FindReady(ctx, r.Client, namespace, artifactType)
		if err != nil {
			return nil, fmt.Errorf("cannot find ready DeploymentTarget for %s: %w", artifactType, err)
		}

		targetClient, err := r.ClientProvider.ClientForTarget(ctx, target)
		if err != nil {
			return nil, fmt.Errorf("unable to fetch target client for %s: %w", artifactType, err)
		}

		current[artifactType] = targetClient
	}
	return current, nil
}

func (r *ActivationTaskExecutionReconciler) resolveVectorData(
	ctx context.Context, vectorActivation *konfidencev1alpha1.VectorActivation,
) (*konfidencev1alpha1.VectorData, error) {
	vectorDeployment := &konfidencev1alpha1.VectorDeployment{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: vectorActivation.Namespace,
		Name:      vectorActivation.Spec.VectorDeployment,
	}, vectorDeployment); err != nil {
		return nil, fmt.Errorf("failed to get VectorDeployment %s: %w", vectorActivation.Spec.VectorDeployment, err)
	}

	vectorData := &konfidencev1alpha1.VectorData{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: vectorActivation.Namespace,
		Name:      vectorDeployment.Status.ResultingVectorData.Name,
	}, vectorData); err != nil {
		return nil, fmt.Errorf("failed to get VectorData %s: %w", vectorActivation.Spec.VectorDeployment, err)
	}
	return vectorData, nil
}

// isSuperseded reports whether a newer StageVersion is already active for the stage than the one this execution
// activates. The stage's ActiveStageVersion is only set after an activation succeeds, so an in-flight flip (active
// still points at the previous version) is not superseded; only a strictly newer active version supersedes.
func (r *ActivationTaskExecutionReconciler) isSuperseded(
	ctx context.Context, namespace string, vectorActivation *konfidencev1alpha1.VectorActivation,
) (bool, error) {
	stage := &konfidencev1alpha1.Stage{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: vectorActivation.Spec.Stage}, stage); err != nil {
		if errors.IsNotFound(err) {
			// The stage is gone (being deleted); cleanup is handled by the finalizer. Treat as superseded.
			return true, nil
		}
		return false, fmt.Errorf("get Stage %s: %w", vectorActivation.Spec.Stage, err)
	}

	active := stage.Status.ActiveStageVersion
	if active == nil || active.Name == vectorActivation.Spec.StageVersion {
		return false, nil
	}

	mine := &konfidencev1alpha1.StageVersion{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: vectorActivation.Spec.StageVersion}, mine); err != nil {
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("get StageVersion %s: %w", vectorActivation.Spec.StageVersion, err)
	}
	activeSV := &konfidencev1alpha1.StageVersion{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: active.Name}, activeSV); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get active StageVersion %s: %w", active.Name, err)
	}

	return mine.CreationTimestamp.Before(&activeSV.CreationTimestamp), nil
}

func (r *ActivationTaskExecutionReconciler) applyStageRoute(
	ctx context.Context,
	targetClient client.Client,
	namespace, stage string,
	spec gwapiv1.HTTPRouteSpec,
) error {
	route := &gwapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      StageRouteName(stage),
			Namespace: namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, targetClient, route, func() error {
		route.Spec = *spec.DeepCopy()
		return nil
	})
	if err != nil {
		return fmt.Errorf("apply HTTPRoute for stage %s: %w", stage, err)
	}
	return nil
}

// buildRouteSpec builds one rule per http-k8s-service deployment result. Each rule matches the stage header plus the
// service header (x-konfidence-service=<result-name>), injects the routing-key header for the active vector, and backs
// the result's Service. Selection is header-only and therefore authoritative: the admin edge sets x-konfidence-service
// (e.g. derived from the request path). Gateway API ranks path above headers and cannot match a missing header, so a
// path match here could never be overridden by the service header.
func buildRouteSpec(config gatewayRouteConfig, stage string, vectorData *konfidencev1alpha1.VectorData) (gwapiv1.HTTPRouteSpec, error) {
	type routeTarget struct {
		name    string
		service string
		port    gwapiv1.PortNumber
	}
	var targets []routeTarget

	for _, deploymentResults := range vectorData.Spec.DeploymentResults {
		for _, result := range deploymentResults {
			if result.Type != deploymentresult.TypeHTTPK8sService {
				continue
			}
			var spec deploymentresult.ServiceSpec
			if err := json.Unmarshal(result.Spec.Raw, &spec); err != nil {
				return gwapiv1.HTTPRouteSpec{}, fmt.Errorf("decode ServiceSpec for deployment result %q: %w", result.Name, err)
			}
			if spec.IngressExposedPortName == "" {
				continue
			}
			var selectedPort *corev1.ServicePort
			for portIndex := range spec.ServicePorts {
				if spec.ServicePorts[portIndex].Name == spec.IngressExposedPortName {
					selectedPort = &spec.ServicePorts[portIndex]
					break
				}
			}
			if selectedPort == nil || selectedPort.Protocol != corev1.ProtocolTCP {
				return gwapiv1.HTTPRouteSpec{}, fmt.Errorf(
					"deployment result %q references Service port %q, but the port is missing or not TCP; set Service annotation %q to the name of a TCP port",
					result.Name, spec.IngressExposedPortName, annotationExposedPortName,
				)
			}
			targets = append(targets, routeTarget{name: result.Name, service: spec.K8sName, port: selectedPort.Port})
		}
	}

	sort.Slice(targets, func(i, j int) bool { return targets[i].name < targets[j].name })

	stageHeader := gwapiv1.HTTPHeaderMatch{Name: headerStage, Value: stage}

	rules := make([]gwapiv1.HTTPRouteRule, 0, len(targets))
	for _, t := range targets {
		port := t.port
		rules = append(rules, gwapiv1.HTTPRouteRule{
			Matches: []gwapiv1.HTTPRouteMatch{
				{
					Headers: []gwapiv1.HTTPHeaderMatch{stageHeader, {Name: headerService, Value: t.name}},
				},
			},
			Filters: []gwapiv1.HTTPRouteFilter{{
				Type: gwapiv1.HTTPRouteFilterRequestHeaderModifier,
				RequestHeaderModifier: &gwapiv1.HTTPHeaderFilter{
					// Overwrite (not append) the routing key so a client-supplied value cannot be
					// spoofed; strip the match-only headers so they do not leak to the backend.
					Set:    []gwapiv1.HTTPHeader{{Name: headerRoutingKey, Value: vectorData.Name}},
					Remove: []string{headerStage, headerService},
				},
			}},
			BackendRefs: []gwapiv1.HTTPBackendRef{{
				BackendRef: gwapiv1.BackendRef{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name: gwapiv1.ObjectName(t.service),
						Port: &port,
					},
				},
			}},
		})
	}

	parentRef := gwapiv1.ParentReference{Name: gwapiv1.ObjectName(config.GatewayName)}
	// An unset namespace binds to a Gateway in the route's own (landscape) namespace.
	if config.GatewayNamespace != "" {
		ns := gwapiv1.Namespace(config.GatewayNamespace)
		parentRef.Namespace = &ns
	}

	return gwapiv1.HTTPRouteSpec{
		CommonRouteSpec: gwapiv1.CommonRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{parentRef},
		},
		Rules: rules,
	}, nil
}

func parseGatewayRouteConfig(activationTaskExecution *konfidencev1alpha1.ActivationTaskExecution) (gatewayRouteConfig, error) {
	config := gatewayRouteConfig{}
	if raw := activationTaskExecution.Spec.Spec.Raw; len(raw) > 0 {
		if err := json.Unmarshal(raw, &config); err != nil {
			return config, fmt.Errorf("parse gateway-route config: %w", err)
		}
	}
	config.provisionsGateway = config.GatewayClassName != "" && config.GatewayName == "" && config.GatewayNamespace == ""
	if config.GatewayName == "" {
		config.GatewayName = defaultGatewayName
	}
	// An empty gateway namespace resolves to the landscape namespace at apply time.
	return config, nil
}

// reportRouterGateway surfaces a Gateway that is not ready yet on the execution, so a waiting or failed activation is
// visible with kubectl instead of only in the controller log. Status changes do not trigger a reconcile, so a pending
// Gateway is polled.
func (r *ActivationTaskExecutionReconciler) reportRouterGateway(
	activationTaskExecution *konfidencev1alpha1.ActivationTaskExecution, state routerGatewayState,
) ctrl.Result {
	if state.phase == routerGatewayPending {
		meta.SetStatusCondition(&activationTaskExecution.Status.Conditions, metav1.Condition{
			Type:               konfidencev1alpha1.ActivationTaskExecutionInProgress,
			Status:             metav1.ConditionTrue,
			Reason:             state.reason,
			Message:            state.message,
			ObservedGeneration: activationTaskExecution.Generation,
		})
		return ctrl.Result{RequeueAfter: routerGatewayPollInterval}
	}

	meta.RemoveStatusCondition(&activationTaskExecution.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionInProgress)
	meta.SetStatusCondition(&activationTaskExecution.Status.Conditions, metav1.Condition{
		Type:               konfidencev1alpha1.ActivationTaskExecutionFailed,
		Status:             metav1.ConditionTrue,
		Reason:             state.reason,
		Message:            state.message,
		ObservedGeneration: activationTaskExecution.Generation,
	})
	r.Recorder.Eventf(activationTaskExecution, nil, corev1.EventTypeWarning, state.reason, "ProvisionGateway", "%s", state.message)
	return ctrl.Result{}
}

func (r *ActivationTaskExecutionReconciler) markSucceeded(activationTaskExecution *konfidencev1alpha1.ActivationTaskExecution) {
	meta.RemoveStatusCondition(&activationTaskExecution.Status.Conditions, konfidencev1alpha1.ActivationTaskExecutionInProgress)
	meta.SetStatusCondition(&activationTaskExecution.Status.Conditions, metav1.Condition{
		Type:               konfidencev1alpha1.ActivationTaskExecutionSucceeded,
		Status:             metav1.ConditionTrue,
		Reason:             konfidencev1alpha1.ActivationTaskExecutionSucceeded,
		Message:            fmt.Sprintf("Successfully reconciled ActivationTaskExecution %s", activationTaskExecution.Name),
		ObservedGeneration: activationTaskExecution.Generation,
		LastTransitionTime: metav1.Now(),
	})
}

// StageRouteName is the deterministic per-stage HTTPRoute name.
func StageRouteName(stage string) string {
	return stageRouteNamePrefix + stage
}

// SetupWithManager sets up the controller with the Manager.
func (r *ActivationTaskExecutionReconciler) SetupWithManager(mgr ctrl.Manager, excludedNamespaces pkgctrl.NamespaceExclusions) error {
	activationTaskExecutionFilter := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		switch o := obj.(type) {
		case *konfidencev1alpha1.ActivationTaskExecution:
			return o.Spec.Type == TypeGatewayRoute
		default:
			return false
		}
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&konfidencev1alpha1.ActivationTaskExecution{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithEventFilter(activationTaskExecutionFilter).
		Named("activationTaskExecution").
		Complete(excludedNamespaces.Wrap(r))
}
