package controller

const (
	// TypeGatewayRoute is the ActivationTaskExecution/Registration Spec.Type this executor dispatches on. It is the
	// activation-task type (which executor runs), distinct from the deployment-result type it consumes
	// (deploymentresult.TypeHTTPK8sService).
	TypeGatewayRoute = "gateway-route.konfidence.cloud"

	// headerStage selects the stage; the admin edge sets it, Konfidence matches on it and never sees the FQDN.
	headerStage = "x-konfidence-stage"

	// headerService optionally selects the target deployment result by name, as an alternative to the request path.
	headerService = "x-konfidence-service"

	// headerRoutingKey carries the active vector id east-west. Name/value are interim pending konfidence #169.
	headerRoutingKey = "x-konfidence-routing-key"

	// annotationExposedPortName identifies the Service port routed through the edge.
	annotationExposedPortName = "konfidence.cloud/exposed-port-name"

	// defaultGatewayName is the Gateway the HTTPRoutes attach to when the registration does not override it. The
	// namespace defaults to the landscape namespace.
	defaultGatewayName = "konfidence-router"

	// stageRouteFinalizer binds the per-stage HTTPRoute lifecycle to the Stage. Routes may live on a different
	// cluster than the Stage, so owner references cannot be used.
	stageRouteFinalizer = "konfidence.cloud/gateway-route-cleanup"

	// stageRouteTargetsAnnotation records artifact types whose targets may still hold this Stage's route.
	stageRouteTargetsAnnotation = "konfidence.cloud/gateway-route-artifact-types"

	// stageRouteNamePrefix prefixes the per-stage HTTPRoute name.
	stageRouteNamePrefix = "konfidence-stage-"

	// labelProvisionedBy marks the konfidence-router Gateway that the orchestrator provisioned. A Gateway of that name
	// without the label belongs to the admin and is never modified or deleted. The key is Konfidence-specific because
	// generic labels such as app.kubernetes.io/managed-by are commonly stamped onto every resource by GitOps tooling.
	labelProvisionedBy        = "konfidence.cloud/provisioned-by"
	provisionedByOrchestrator = "kubernetes-landscape-orchestrator"
)
