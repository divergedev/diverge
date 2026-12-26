package v1alpha1

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SecretRef references a specific key within a Kubernetes Secret.
type SecretRef struct {
	// Namespace is the namespace of the Secret.
	Namespace string `json:"namespace,omitempty"`
	// Name is the name of the Secret.
	Name string `json:"name,omitempty"`
	// Key is the specific key in the Secret to reference.
	Key string `json:"key,omitempty"`
}

// ClusterTargetRef identifies a remote spoke Kubernetes cluster for federated preview deployments.
type ClusterTargetRef struct {
	// Name is a logical cluster identifier (e.g. "us-west-burst", "eu-central-1")
	// surfaced in status, CLI, and FinOps reports. Defaults to the Secret name when omitted.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Name string `json:"name,omitempty"`
	// KubeconfigSecretRef references a Secret in the same namespace containing
	// a kubeconfig for the target spoke cluster (defaults to key "kubeconfig", falling back to "value").
	// +optional
	KubeconfigSecretRef *SecretRef `json:"kubeconfigSecretRef,omitempty"`
}

type canonicalClusterRef struct {
	isRemote   bool
	name       string
	secretNS   string
	secretName string
	secretKey  string
}

func canonicalizeClusterTargetRef(ref *ClusterTargetRef, defaultNamespace string) canonicalClusterRef {
	if ref == nil {
		return canonicalClusterRef{name: "local"}
	}
	name := strings.TrimSpace(ref.Name)
	if ref.KubeconfigSecretRef == nil && (name == "" || name == "local") {
		return canonicalClusterRef{name: "local"}
	}
	var secNS, secName, secKey string
	if ref.KubeconfigSecretRef != nil {
		secNS = strings.TrimSpace(ref.KubeconfigSecretRef.Namespace)
		if secNS == "" {
			secNS = strings.TrimSpace(defaultNamespace)
		}
		secName = strings.TrimSpace(ref.KubeconfigSecretRef.Name)
		secKey = strings.TrimSpace(ref.KubeconfigSecretRef.Key)
	}
	if name == "" {
		name = secName
	}
	return canonicalClusterRef{
		isRemote:   true,
		name:       name,
		secretNS:   secNS,
		secretName: secName,
		secretKey:  secKey,
	}
}

// EqualClusterTargetRefInNamespaces reports whether two ClusterTargetRefs resolve to the same canonical
// target cluster and Secret reference when each ref resolves unqualified Secret references in its own namespace.
func EqualClusterTargetRefInNamespaces(a *ClusterTargetRef, aDefaultNS string, b *ClusterTargetRef, bDefaultNS string) bool {
	return canonicalizeClusterTargetRef(a, aDefaultNS) == canonicalizeClusterTargetRef(b, bDefaultNS)
}

// EqualClusterTargetRef reports whether two ClusterTargetRefs resolve to the same canonical target cluster and Secret reference.
func EqualClusterTargetRef(a, b *ClusterTargetRef, defaultNamespace string) bool {
	return EqualClusterTargetRefInNamespaces(a, defaultNamespace, b, defaultNamespace)
}

// MigrationJobSpec configures a Kubernetes Job for database migrations.
type MigrationJobSpec struct {
	// Image is the container image to use for the migration job.
	Image string `json:"image,omitempty"`
	// Args specifies the arguments to pass to the migration job container.
	Args []string `json:"args,omitempty"`
	// EnvFrom specifies environment variables to inject from Secrets.
	EnvFrom []SecretRef `json:"envFrom,omitempty"`
	// TimeoutSeconds is the maximum duration the migration job can run before being terminated.
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"` // Default 120
	// Blocking controls whether the Environment waits for the migration to complete.
	// +kubebuilder:default=true
	// +optional
	Blocking *bool `json:"blocking,omitempty"` // Default true
}

// EnvironmentSource defines the source code origin for the environment
type EnvironmentSource struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=gitlab;github;local
	Provider string `json:"provider"` // e.g., gitlab, github, local
	// +optional
	Project string `json:"project,omitempty"`
	MR      int    `json:"mr,omitempty"`
	// +kubebuilder:validation:Required
	Branch    string `json:"branch"`
	CommitSHA string `json:"commitSHA,omitempty"`
}

// EnvironmentDeploy defines the deployment configuration
type EnvironmentDeploy struct {
	// +kubebuilder:validation:Enum=delta;full
	Mode string `json:"mode,omitempty"` // delta or full
	// +kubebuilder:validation:Enum=same;create
	// +kubebuilder:default=same
	Namespace string `json:"namespace,omitempty"` // same = deploy in CR's namespace, create = new diverge-* namespace
	// +optional
	NamespaceLabels map[string]string `json:"namespaceLabels,omitempty"`
	ChangedServices []string          `json:"changedServices,omitempty"`
	BaselineRef     string            `json:"baselineRef,omitempty"`
	// Manifests specifies where pre-rendered manifests are stored.
	// Required when using the direct deployer.
	// +optional
	Manifests *ManifestSource `json:"manifests,omitempty"`
	// EnvFrom specifies environment variables to inject from Secrets.
	// +optional
	EnvFrom []SecretRef `json:"envFrom,omitempty"`
	// ClusterRef targets a remote spoke cluster for workload and route provisioning.
	// When omitted, workloads deploy to the local hub cluster.
	// Immutable once Status.TargetCluster has been assigned.
	// +optional
	ClusterRef *ClusterTargetRef `json:"clusterRef,omitempty"`
}

// AsyncRouteSpec defines an async routing target for event-driven services.
type AsyncRouteSpec struct {
	// Protocol is the async protocol type.
	// +kubebuilder:validation:Enum=temporal;kafka;redis;valkey;s3;gcs;minio
	Protocol string `json:"protocol" yaml:"protocol"`

	// Target is the baseline resource name (e.g., task queue name or topic name).
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9][a-zA-Z0-9._-]*$"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=249
	Target string `json:"target" yaml:"target"`

	// EnvVarMapping maps provisioned targets to environment variable names.
	// If empty, sensible defaults are used based on protocol:
	// - temporal: TEMPORAL_TASK_QUEUE
	// - kafka: KAFKA_CONSUMER_GROUP
	// - redis / valkey: DIVERGE_REDIS_PREFIX
	// - s3 / gcs / minio: DIVERGE_STORAGE_PREFIX
	// +optional
	EnvVarMapping map[string]string `json:"envVarMapping,omitempty" yaml:"envVarMapping,omitempty"`
}

// DefaultEnvVarForProtocol returns the default environment variable name for a protocol.
func DefaultEnvVarForProtocol(protocol string) string {
	switch protocol {
	case "temporal":
		return "TEMPORAL_TASK_QUEUE"
	case "kafka":
		return "KAFKA_CONSUMER_GROUP"
	case "redis", "valkey":
		return "DIVERGE_REDIS_PREFIX"
	case "s3", "gcs", "minio":
		return "DIVERGE_STORAGE_PREFIX"
	default:
		return ""
	}
}

// EnvironmentRouting defines the routing configuration
type EnvironmentRouting struct {
	// Mode selects how traffic is routed to preview workloads.
	// Use "none" for background or queue workers to disable HTTP/gRPC route creation.
	// +kubebuilder:validation:Enum=header;namespace;subdomain;none
	Mode string `json:"mode,omitempty"` // header, namespace, subdomain, none
	// +kubebuilder:validation:Enum=istio;gateway
	// +kubebuilder:default=gateway
	Provider    string `json:"provider,omitempty"`
	HeaderKey   string `json:"headerKey,omitempty"`
	HeaderValue string `json:"headerValue,omitempty"`
	ExternalURL string `json:"externalUrl,omitempty"`
	DevIP       string `json:"devIP,omitempty"`
	// BaseDomain is the base domain for subdomain routing (e.g., "preview.app.dev").
	// When mode is "subdomain", HTTPRoutes are created with hostname "<env-name>.<baseDomain>".
	// +optional
	BaseDomain string `json:"baseDomain,omitempty"`
	// AsyncRoutes defines async routing targets for event-driven backends.
	// +optional
	// +kubebuilder:validation:MaxItems=50
	AsyncRoutes []AsyncRouteSpec `json:"asyncRoutes,omitempty"`
	// Cookie enables sticky routing using cookies.
	// +optional
	Cookie *CookieSpec `json:"cookie,omitempty"`
	// Banner configures a preview indicator banner to inject into responses.
	// +optional
	Banner *BannerSpec `json:"banner,omitempty"`
}

// CookieSpec defines the configuration for sticky routing cookies.
type CookieSpec struct {
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:Minimum=0
	MaxAge int `json:"maxAge,omitempty"` // seconds, default 86400 (24h)
	// +kubebuilder:validation:Enum=Lax;Strict;None
	SameSite string `json:"sameSite,omitempty"` // Lax, Strict, None
	Secure   bool   `json:"secure,omitempty"`
}

// BannerSpec configures the visual preview environment indicator injected into responses.
type BannerSpec struct {
	// Enabled controls whether the preview banner is injected into HTTP responses.
	Enabled bool `json:"enabled,omitempty"`
	// Text specifies the text to display inside the preview banner.
	// +kubebuilder:default="Preview Environment"
	Text string `json:"text,omitempty"`
	// Position determines where the banner is displayed on the screen.
	// +kubebuilder:validation:Enum=top;bottom
	// +kubebuilder:default=top
	Position string `json:"position,omitempty"`
	// Color is the hex color code for the banner background.
	// +kubebuilder:validation:Pattern="^#([0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$"
	// +kubebuilder:default="#FF6B00"
	Color string `json:"color,omitempty"`
}

// EnvironmentDatabase defines the database configuration
type EnvironmentDatabase struct {
	// +kubebuilder:validation:Enum=shared;schema;snapshot;fresh;cnpg;neon
	Mode          string            `json:"mode,omitempty"` // shared, schema, snapshot, fresh, cnpg, neon
	ConnectionRef string            `json:"connectionRef,omitempty"`
	SeedSource    string            `json:"seedSource,omitempty"`
	MigrationJob  *MigrationJobSpec `json:"migrationJob,omitempty"`
	Atlas         *AtlasSpec        `json:"atlas,omitempty"`
}

// AtlasSpec configures Atlas Operator integration for database schema management.
type AtlasSpec struct {
	// Mode selects the Atlas migration paradigm.
	// +kubebuilder:validation:Enum=versioned;declarative
	Mode string `json:"mode,omitempty"` // versioned (AtlasMigration) or declarative (AtlasSchema)
	// MigrationConfigMap references a ConfigMap containing versioned .sql migration files and atlas.sum.
	MigrationConfigMap string `json:"migrationConfigMap,omitempty"`
	// SchemaConfigMap references a ConfigMap containing the desired schema (SQL or HCL).
	SchemaConfigMap string `json:"schemaConfigMap,omitempty"`
	// Blocking controls whether the Environment waits for Atlas to report Ready.
	// +kubebuilder:default=true
	// +optional
	Blocking *bool `json:"blocking,omitempty"`
	// Policy configures Atlas safety policies.
	// +optional
	Policy *AtlasPolicySpec `json:"policy,omitempty"`
	// Engine selects the execution engine: "operator" (Atlas CRDs) or "job" (standalone K8s Job).
	// +kubebuilder:validation:Enum=operator;job
	// +kubebuilder:default=operator
	// +optional
	Engine string `json:"engine,omitempty"`
	// Image overrides the container image used for standalone Atlas jobs.
	// Defaults to "arigaio/atlas:latest".
	// +optional
	Image string `json:"image,omitempty"`
	// ExtraArgs specifies additional command-line arguments to pass to the Atlas CLI.
	// +optional
	ExtraArgs []string `json:"extraArgs,omitempty"`
}

// AtlasPolicySpec configures Atlas Operator safety policies.
type AtlasPolicySpec struct {
	// Destructive controls how destructive schema changes are handled.
	// +kubebuilder:validation:Enum=error;warn;allow
	// +kubebuilder:default=error
	Destructive string `json:"destructive,omitempty"`
}

// PostDeploySpec configures a generic post-deployment Job hook.
type PostDeploySpec struct {
	// Image is the container image to use for the post-deploy job.
	Image string `json:"image,omitempty"`
	// Args specifies the arguments to pass to the post-deploy container.
	Args []string `json:"args,omitempty"`
	// EnvFrom specifies environment variables to inject from Secrets.
	EnvFrom []SecretRef `json:"envFrom,omitempty"`
	// TimeoutSeconds is the maximum duration before the job is terminated.
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"` // Default 60
	// Blocking controls whether the Environment waits for the post-deploy job.
	// +kubebuilder:default=false
	// +optional
	Blocking *bool `json:"blocking,omitempty"` // Default false
}

// EnvironmentLifecycle defines the lifecycle configuration
type EnvironmentLifecycle struct {
	TTL            *metav1.Duration `json:"ttl,omitempty"`
	CleanupOnMerge bool             `json:"cleanupOnMerge,omitempty"`
}

// FeatureSpec configures feature flag management and remote configuration.
type FeatureSpec struct {
	// Provider selects the feature flag provider: "configmap", "flipt", "flagsmith", "unleash".
	// +kubebuilder:validation:Enum=configmap;flipt;flagsmith;unleash
	// +kubebuilder:default=configmap
	// +optional
	Provider string `json:"provider,omitempty"`
	// Overrides defines key-value flag overrides for this environment.
	// +optional
	Overrides map[string]string `json:"overrides,omitempty"`
	// ConnectionRef references a Secret containing provider credentials or endpoint details.
	// +optional
	ConnectionRef string `json:"connectionRef,omitempty"`
}

// ManifestSource specifies how pre-rendered manifests are provided
// to the DirectDeployer.
type ManifestSource struct {
	// Type is the manifest source type: "configmap" or "url".
	// +kubebuilder:validation:Enum=configmap;url
	Type string `json:"type"`
	// URL for HTTP-based manifest fetching (when type=url).
	// +kubebuilder:validation:Pattern="^https?://.*"
	URL string `json:"url,omitempty"`
}

// TestTriggerType defines how tests are triggered.
type TestTriggerType string

const (
	// TestTriggerGitLabPipeline triggers an external GitLab pipeline to run tests.
	TestTriggerGitLabPipeline TestTriggerType = "gitlab-pipeline"
	// TestTriggerGitHubDispatch triggers a GitHub repository dispatch event to run tests.
	TestTriggerGitHubDispatch TestTriggerType = "github-dispatch"
	// TestTriggerWebhook POSTs to an external webhook URL to run tests.
	TestTriggerWebhook TestTriggerType = "webhook"
)

// TestTriggerSpec defines how to trigger a test run.
type TestTriggerSpec struct {
	// +kubebuilder:validation:Enum=gitlab-pipeline;github-dispatch;webhook
	Type TestTriggerType `json:"type"`
	// Project is the CI project to trigger (e.g., "team/e2e-tests").
	// Used by gitlab-pipeline and github-dispatch triggers.
	Project string `json:"project,omitempty"`
	// Ref is the git ref to trigger tests against (e.g., "main").
	Ref string `json:"ref,omitempty"`
	// EventType is the GitHub repository dispatch event type.
	// Used by github-dispatch trigger only.
	EventType string `json:"eventType,omitempty"`
	// Workflow is the GitHub Actions workflow file name to filter by.
	Workflow string `json:"workflow,omitempty"`
	// WebhookURL is the URL to POST to for webhook triggers.
	WebhookURL string `json:"webhookURL,omitempty"`
	// SecretRef references a Kubernetes Secret containing the trigger token.
	SecretRef string `json:"secretRef,omitempty"`
}

// TestingSpec defines the test integration configuration.
type TestingSpec struct {
	// Enabled controls whether tests are triggered for this environment.
	Enabled bool `json:"enabled,omitempty"`
	// Trigger defines how tests are triggered.
	Trigger TestTriggerSpec `json:"trigger"`
	// Timeout is how long to wait for test results before timing out.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// Required controls whether test results block the diverge/tests commit status.
	Required bool `json:"required,omitempty"`
}

// TestState represents the current state of a test run.
type TestState string

const (
	// TestStatePending indicates the test run is queued or starting.
	TestStatePending TestState = "pending"
	// TestStateRunning indicates the test run is currently executing.
	TestStateRunning TestState = "running"
	// TestStatePassed indicates the test run completed successfully.
	TestStatePassed TestState = "passed"
	// TestStateFailed indicates the test run completed with errors or test failures.
	TestStateFailed TestState = "failed"
	// TestStateTimedOut indicates the test run did not complete within the configured timeout.
	TestStateTimedOut TestState = "timed-out"
)

// TestStatus represents the observed state of a test run.
type TestStatus struct {
	State       TestState    `json:"state,omitempty"`
	Summary     string       `json:"summary,omitempty"`
	URL         string       `json:"url,omitempty"`
	RunID       string       `json:"runID,omitempty"`
	StartedAt   *metav1.Time `json:"startedAt,omitempty"`
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// ServicePreviewConfig defines how preview pods are deployed for multi-repo services,
// read from the .diverge.yaml file in the service repository.
type ServicePreviewConfig struct {
	// CloneBaseline runs the preview pod from a copy of the baseline Deployment's
	// pod template (service account, volumes, envFrom, probes, resources) with
	// only the image swapped and Env merged over it, in the baseline namespace,
	// so the preview starts with the same identity and configuration as the
	// service it shadows. Namespace is required when set.
	// +optional
	CloneBaseline bool `json:"cloneBaseline,omitempty"`
	// StripBaselineSecrets removes all baseline envFrom[].secretRef,
	// env[].valueFrom.secretKeyRef, volumes[].secret, and projected Secret
	// sources (plus volumeMounts targeting stripped volumes) from every
	// container, initContainer, and ephemeralContainer when cloneBaseline is
	// true, before injecting Diverge's own preview DB secret and Env overrides.
	// +optional
	StripBaselineSecrets bool `json:"stripBaselineSecrets,omitempty"`
	// ServiceAccountName overrides the cloned pod template's
	// spec.serviceAccountName and clears spec.deprecatedServiceAccount when
	// non-empty alongside cloneBaseline: true.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
	// ServiceName is the Kubernetes Service name to shadow.
	ServiceName string `json:"serviceName"`
	// Namespace is the namespace where the baseline service runs.
	Namespace string `json:"namespace,omitempty"`
	// Port is the container port the service listens on.
	Port int32 `json:"port"`
	// Image is the container image for the preview pod (set by CI).
	Image string `json:"image"`
	// ImagePullPolicy overrides the container image pull policy.
	// Valid values: Always, Never, IfNotPresent. Defaults to IfNotPresent.
	ImagePullPolicy string `json:"imagePullPolicy,omitempty"`
	// DatabaseEnvKey is the environment variable name for the database connection URL.
	// Defaults to DATABASE_URL.
	DatabaseEnvKey string `json:"databaseEnvKey,omitempty"`
	// ParentRef is the Gateway API parentRef name (e.g., Istio Waypoint proxy).
	// If empty, defaults to "diverge-gateway".
	ParentRef string `json:"parentRef,omitempty"`
	// HeaderKey overrides the routing header key.
	HeaderKey string `json:"headerKey,omitempty"`
	// PathPrefix scopes HTTPRoute matching to a specific path prefix (e.g., "/api/payments") to avoid shadowing the baseline.
	// +kubebuilder:validation:Pattern=`^/.*$`
	// +optional
	PathPrefix string `json:"pathPrefix,omitempty"`
	// Env is additional environment variables for the preview container.
	Env []EnvVar `json:"env,omitempty"`
	// Protocol specifies the service protocol for routing (http or grpc).
	// When set to "grpc", the router generates a GRPCRoute instead of HTTPRoute.
	// +kubebuilder:validation:Enum=http;grpc
	// +kubebuilder:default=http
	// +optional
	Protocol string `json:"protocol,omitempty"`
	// Endpoint is the external endpoint for mode=local (e.g. Tailscale IP:port).
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// Tunnel routes the service to the developer tunnel that diverge-server
	// holds for this environment's routing header value, namespace, and service.
	// The controller resolves the backend address itself. Mutually exclusive
	// with Endpoint.
	// +optional
	Tunnel bool `json:"tunnel,omitempty"`
	// Resources overrides the resource requests/limits for the preview pod.
	// +optional
	Resources *ResourceOverride `json:"resources,omitempty"`
	// KEDA configures per-service autoscaling. Overrides controller CLI flags.
	// +optional
	KEDA *KEDASpec `json:"keda,omitempty"`
	// WebSocket configures WebSocket proxy support.
	// +optional
	WebSocket *WebSocketSpec `json:"websocket,omitempty"`
}

// WebSocketSpec defines WebSocket proxy configuration.
type WebSocketSpec struct {
	// Enabled turns on WebSocket proxy support for the service route.
	Enabled bool `json:"enabled,omitempty"`
	// Path is the URL path prefix to match for WebSocket connections (e.g., "/ws").
	// +kubebuilder:validation:Pattern=`^/.*$`
	Path string `json:"path,omitempty"`
	// Timeout sets the maximum duration for the WebSocket connection.
	// Valid time units are "ns", "us" (or "µs"), "ms", "s", "m", "h".
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`
	Timeout string `json:"timeout,omitempty"`
}

// EnvVar represents an environment variable for a preview container.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// EnvironmentSpec defines the desired state of Environment
type EnvironmentSpec struct {
	Source    EnvironmentSource    `json:"source,omitempty"`
	Deploy    EnvironmentDeploy    `json:"deploy,omitempty"`
	Routing   EnvironmentRouting   `json:"routing,omitempty"`
	Database  EnvironmentDatabase  `json:"database,omitempty"`
	Lifecycle EnvironmentLifecycle `json:"lifecycle,omitempty"`
	// Features configures feature flags and remote configuration.
	// +optional
	Features *FeatureSpec `json:"features,omitempty"`
	// Testing configures automated test integration.
	// +optional
	Testing *TestingSpec `json:"testing,omitempty"`
	// ServiceConfig holds preview configuration for multi-repo mode.
	// When set, the controller deploys a single preview pod based on
	// this config rather than using ManifestFetcher.
	// +optional
	ServiceConfig *ServicePreviewConfig `json:"serviceConfig,omitempty"`
	// EnvFrom specifies environment variables to inject from Secrets.
	// +optional
	EnvFrom []SecretRef `json:"envFrom,omitempty"`
}

// EnvironmentPhase defines the phases an Environment can be in
type EnvironmentPhase string

const (
	// PhasePending ...
	PhasePending EnvironmentPhase = "Pending"
	// PhaseDeploying ...
	PhaseDeploying EnvironmentPhase = "Deploying"
	// PhaseMigrating indicates database schema migrations are currently in progress.
	PhaseMigrating EnvironmentPhase = "Migrating"
	// PhaseRunning ...
	PhaseRunning EnvironmentPhase = "Running"
	// PhaseFailed ...
	PhaseFailed EnvironmentPhase = "Failed"
	// PhaseTerminating ...
	PhaseTerminating EnvironmentPhase = "Terminating"
)

// EnvironmentStatus defines the observed state of Environment
type EnvironmentStatus struct {
	Phase          EnvironmentPhase `json:"phase,omitempty"`
	URL            string           `json:"url,omitempty"`
	Services       []string         `json:"services,omitempty"`
	DatabaseStatus string           `json:"databaseStatus,omitempty"`
	// DatabaseProvider records the resolved database provider name for consistent teardown.
	// +optional
	DatabaseProvider string       `json:"databaseProvider,omitempty"`
	CreatedAt        *metav1.Time `json:"createdAt,omitempty"`
	ExpiresAt        *metav1.Time `json:"expiresAt,omitempty"`
	// MaxExpiresAt is the non-renewable hard lifetime ceiling anchored to CreatedAt.
	// +optional
	MaxExpiresAt *metav1.Time `json:"maxExpiresAt,omitempty"`
	// HibernateAt is the computed timestamp when the environment will hibernate if idle.
	// +optional
	HibernateAt *metav1.Time `json:"hibernateAt,omitempty"`
	// HibernatedAt is when the environment was scaled to zero for hibernation.
	// +optional
	HibernatedAt *metav1.Time `json:"hibernatedAt,omitempty"`
	// DeleteAfterHibernatedAt is when a continuously hibernated environment will be deleted.
	// +optional
	DeleteAfterHibernatedAt *metav1.Time `json:"deleteAfterHibernatedAt,omitempty"`
	// LastActivityAt records the latest traffic, push, or TTL renewal timestamp.
	// +optional
	LastActivityAt *metav1.Time `json:"lastActivityAt,omitempty"`
	// PhaseChangedAt records when Status.Phase last transitioned.
	// +optional
	PhaseChangedAt     *metav1.Time       `json:"phaseChangedAt,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
	CommitSHA          string             `json:"commitSHA,omitempty"`
	CommentID          int                `json:"commentID,omitempty"`
	CommitStatusURL    string             `json:"commitStatusURL,omitempty"`
	// TestStatus tracks the state of the test run for this environment.
	// +optional
	TestStatus *TestStatus `json:"testStatus,omitempty"`

	// AsyncEnvVars contains environment variables injected by async route provisioners.
	// +optional
	AsyncEnvVars map[string]string `json:"asyncEnvVars,omitempty"`

	// MigrationStatus tracks the state of the migration hook.
	// +optional
	MigrationStatus string `json:"migrationStatus,omitempty"` // Pending, Running, Succeeded, Failed
	// MigrationMessage provides details about the migration hook state.
	// +optional
	MigrationMessage string `json:"migrationMessage,omitempty"`
	// PostDeployStatus tracks the state of the post-deploy hook.
	// +optional
	PostDeployStatus string `json:"postDeployStatus,omitempty"`

	// FeatureConfigMap is the name of the ConfigMap provisioned for feature flags.
	// +optional
	FeatureConfigMap string `json:"featureConfigMap,omitempty"`
	// FeatureEnvVars contains environment variables injected by feature providers.
	// +optional
	FeatureEnvVars map[string]string `json:"featureEnvVars,omitempty"`
	// TargetCluster records the resolved cluster identifier ("local" or spoke cluster name).
	// +optional
	TargetCluster string `json:"targetCluster,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",description="The current phase of the environment"
// +kubebuilder:printcolumn:name="URL",type="string",JSONPath=".status.url",description="The external URL of the environment"

// Environment is the Schema for the environments API
type Environment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EnvironmentSpec   `json:"spec,omitempty"`
	Status EnvironmentStatus `json:"status,omitempty"`
}

// PreviewNamespace returns the namespace name used for this environment's
// preview resources when running in "create" namespace mode. The name is
// sanitized to a valid DNS-1123 label (lowercase alphanumeric and hyphens,
// max 63 characters) with a stable hash suffix when truncation is needed.
// The hash incorporates both Name and Namespace to prevent collisions across
// namespaces.
func (e *Environment) PreviewNamespace() string {
	// Sanitize to DNS-1123 label: lowercase, replace dots/underscores with hyphens,
	// strip anything that isn't alphanumeric or hyphen, collapse consecutive hyphens
	raw := strings.ToLower("diverge-" + e.Name)
	raw = strings.NewReplacer(".", "-", "_", "-").Replace(raw)
	raw = regexp.MustCompile(`[^a-z0-9-]`).ReplaceAllString(raw, "")
	raw = regexp.MustCompile(`-{2,}`).ReplaceAllString(raw, "-")
	raw = strings.Trim(raw, "-")

	// Hash includes both name and namespace for cross-namespace uniqueness
	hashInput := e.Namespace + "/" + e.Name
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(hashInput)))[:8]

	if len(raw) <= 63-9 {
		// Short enough to append hash without truncation
		return raw + "-" + hash
	}
	// Truncate and append hash
	return raw[:63-9] + "-" + hash
}

// LabelEnvironmentNamespace records the originating Environment CR namespace on
// resources deployed into a shared or baseline workload namespace.
const LabelEnvironmentNamespace = "divergedev.com/environment-namespace"

// WorkloadNamespace returns the namespace where preview workload Pods,
// Deployments, and Services live. For cloneBaseline environments this is
// spec.serviceConfig.namespace; for create-namespace environments it is
// PreviewNamespace(); otherwise it is the Environment's own namespace.
func (e *Environment) WorkloadNamespace() string {
	if e == nil {
		return ""
	}
	if e.Spec.ServiceConfig != nil && e.Spec.ServiceConfig.CloneBaseline {
		if ns := strings.TrimSpace(e.Spec.ServiceConfig.Namespace); ns != "" {
			return ns
		}
	}
	if e.Spec.Deploy.Namespace == "create" {
		return e.PreviewNamespace()
	}
	return e.Namespace
}

// ServiceConfigServiceName returns the Kubernetes Service (and Deployment) name
// created for a ServiceConfig-based preview environment.
func ServiceConfigServiceName(envName, serviceName string) string {
	return fmt.Sprintf("%s-%s", envName, serviceName)
}

// +kubebuilder:object:root=true

// EnvironmentList contains a list of Environment
type EnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Environment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Environment{}, &EnvironmentList{})
}
