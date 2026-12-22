package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AgentTaskOrchestrationMode defines how an AgentTask is orchestrated.
// +kubebuilder:validation:Enum=internal;external
type AgentTaskOrchestrationMode string

const (
	// AgentTaskOrchestrationModeInternal uses Diverge's built-in controller/server token and metering loop.
	AgentTaskOrchestrationModeInternal AgentTaskOrchestrationMode = "internal"
	// AgentTaskOrchestrationModeExternal delegates orchestration externally (e.g. Temporal) with zero Diverge tokens or server callbacks.
	AgentTaskOrchestrationModeExternal AgentTaskOrchestrationMode = "external"
)

// AgentTaskPushMode defines how repository changes are exported from an AgentTask sandbox.
// +kubebuilder:validation:Enum=git;none
type AgentTaskPushMode string

const (
	// AgentTaskPushModeGit clones with git and pushes a working branch / draft PR (default).
	AgentTaskPushModeGit AgentTaskPushMode = "git"
	// AgentTaskPushModeNone operates purely on signed tarball/patch URLs with zero SCM credentials or git pushes.
	AgentTaskPushModeNone AgentTaskPushMode = "none"
)

// AgentTaskNetworkProfile constrains egress NetworkPolicy rules for an AgentTask sandbox.
// +kubebuilder:validation:Enum=default;airgapped-codemod;egress-proxy-only;preview-verify
type AgentTaskNetworkProfile string

const (
	// AgentTaskNetworkProfileDefault relies on the namespace's baseline NetworkPolicy.
	AgentTaskNetworkProfileDefault AgentTaskNetworkProfile = "default"
	// AgentTaskNetworkProfileAirgappedCodemod permits only DNS and optional AllowedEgressCIDRs (zero internet/LLM egress).
	AgentTaskNetworkProfileAirgappedCodemod AgentTaskNetworkProfile = "airgapped-codemod"
	// AgentTaskNetworkProfileEgressProxyOnly permits DNS, optional AllowedEgressCIDRs, and the configured egress proxy pods.
	AgentTaskNetworkProfileEgressProxyOnly AgentTaskNetworkProfile = "egress-proxy-only"
	// AgentTaskNetworkProfilePreviewVerify extends egress-proxy-only with traffic to the task's linked preview environment.
	AgentTaskNetworkProfilePreviewVerify AgentTaskNetworkProfile = "preview-verify"
)

// AgentTaskPhase represents the lifecycle phase of an AgentTask.
type AgentTaskPhase string

const (
	// AgentTaskPhasePending indicates the task was submitted and is awaiting provisioning.
	AgentTaskPhasePending AgentTaskPhase = "Pending"
	// AgentTaskPhaseProvisioning indicates the sandbox pod and environment are being provisioned.
	AgentTaskPhaseProvisioning AgentTaskPhase = "Provisioning"
	// AgentTaskPhaseActive indicates the agent is running in the sandbox and iterating.
	AgentTaskPhaseActive AgentTaskPhase = "Active"
	// AgentTaskPhasePausing indicates a pause has been requested and checkpointing is in progress.
	AgentTaskPhasePausing AgentTaskPhase = "Pausing"
	// AgentTaskPhasePaused indicates the agent is suspended, compute is scaled down.
	AgentTaskPhasePaused AgentTaskPhase = "Paused"
	// AgentTaskPhaseCheckpointed indicates the task was interrupted gracefully and checkpointed (terminal for this CR attempt).
	AgentTaskPhaseCheckpointed AgentTaskPhase = "Checkpointed"
	// AgentTaskPhaseCompleted indicates the task successfully completed and opened a draft PR.
	AgentTaskPhaseCompleted AgentTaskPhase = "Completed"
	// AgentTaskPhaseFailed indicates the task encountered an unrecoverable failure.
	AgentTaskPhaseFailed AgentTaskPhase = "Failed"
)

// AgentTaskInterruptMode controls declarative graceful interruption of an AgentTask sandbox.
// +kubebuilder:validation:Enum=none;checkpoint;terminate
type AgentTaskInterruptMode string

const (
	// AgentTaskInterruptNone keeps normal execution running.
	AgentTaskInterruptNone AgentTaskInterruptMode = "none"
	// AgentTaskInterruptCheckpoint sends SIGTERM with grace period to capture wip.patch before marking Checkpointed.
	AgentTaskInterruptCheckpoint AgentTaskInterruptMode = "checkpoint"
	// AgentTaskInterruptTerminate tears down the sandbox immediately without expecting a checkpoint.
	AgentTaskInterruptTerminate AgentTaskInterruptMode = "terminate"
)

// AgentTaskRepository defines the target repository and branch parameters.
type AgentTaskRepository struct {
	// URL is the Git clone URL (e.g. https://github.com/org/repo or git@github.com:org/repo.git).
	// Required when PushMode is empty or "git"; optional when PushMode is "none".
	// +optional
	URL string `json:"url,omitempty"`

	// PushMode controls how code is fetched and exported ("git" default, or "none" for credential-less signed URLs).
	// +optional
	PushMode AgentTaskPushMode `json:"pushMode,omitempty"`

	// TarballURL is a signed HTTPS URL to download the baseline repository tarball when PushMode is "none".
	// +optional
	TarballURL string `json:"tarballURL,omitempty"`

	// BaseSHA is the commit SHA corresponding to the baseline tarball.
	// +optional
	BaseSHA string `json:"baseSHA,omitempty"`

	// UploadPatchURL is a signed HTTPS PUT URL to upload patch.diff when PushMode is "none".
	// +optional
	UploadPatchURL string `json:"uploadPatchURL,omitempty"`

	// UploadMetaURL is an optional signed HTTPS PUT URL to upload builder_meta.json when PushMode is "none".
	// +optional
	UploadMetaURL string `json:"uploadMetaURL,omitempty"`

	// UploadCheckpointURL is an optional signed HTTPS PUT URL to upload wip.patch on graceful checkpoint interrupt when PushMode is "none".
	// +optional
	UploadCheckpointURL string `json:"uploadCheckpointURL,omitempty"`

	// BaseBranch is the baseline branch to fork from and submit PR against (defaults to "main").
	// +kubebuilder:default="main"
	// +optional
	BaseBranch string `json:"baseBranch,omitempty"`

	// WorkingBranch is the branch where the agent commits its work.
	// Defaults to "agent/<task-name>".
	// +optional
	WorkingBranch string `json:"workingBranch,omitempty"`
}

// AgentTaskCacheVolume mounts a pre-populated PersistentVolumeClaim (for example,
// cached module or package stores) into an AgentTask sandbox container.
type AgentTaskCacheVolume struct {
	// Name is a unique DNS-1123 label for this volume mount.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// ClaimName references the PersistentVolumeClaim in the same namespace.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ClaimName string `json:"claimName"`

	// MountPath is the absolute container directory path where the cache is mounted.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=2
	MountPath string `json:"mountPath"`

	// SubPath optionally mounts a subdirectory within the PersistentVolumeClaim.
	// +optional
	SubPath string `json:"subPath,omitempty"`

	// ReadOnly mounts the cache volume read-only by default (true when nil).
	// +optional
	ReadOnly *bool `json:"readOnly,omitempty"`
}

// AgentTaskPreviewSpec explicitly configures an ephemeral preview Environment owned by
// the AgentTask (including in external orchestration or pushMode: "none" runs).
type AgentTaskPreviewSpec struct {
	// Enabled activates creation of a linked Preview Environment owned by this AgentTask.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Service sets the preview ServicePreviewConfig.ServiceName.
	// +optional
	Service string `json:"service,omitempty"`

	// Image sets the candidate container image deployed into the linked preview Environment.
	// +optional
	Image string `json:"image,omitempty"`

	// Port configures the target HTTP port exposed by the preview ServicePreviewConfig.
	// +optional
	Port int32 `json:"port,omitempty"`

	// Branch overrides the preview source branch.
	// +optional
	Branch string `json:"branch,omitempty"`
}

// AgentTaskSandbox configures the isolated sandbox execution environment.
type AgentTaskSandbox struct {
	// Provider defines the sandbox provider kind. Defaults to "agent-sandbox".
	// +kubebuilder:default="agent-sandbox"
	// +optional
	Provider string `json:"provider,omitempty"`

	// PoolRef references a pre-warmed SandboxWarmPool in the cluster.
	// +optional
	PoolRef string `json:"poolRef,omitempty"`

	// TemplateRef references a SandboxTemplate definition.
	// +optional
	TemplateRef string `json:"templateRef,omitempty"`

	// Image overrides the container image used by inline pod/claim templates.
	// +optional
	Image string `json:"image,omitempty"`

	// RuntimeClassName specifies the Kubernetes RuntimeClass for the sandbox pod (e.g. "gvisor").
	// +optional
	RuntimeClassName string `json:"runtimeClassName,omitempty"`

	// NodeSelector constrains which nodes the sandbox pod may schedule on.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations allow the sandbox pod to schedule on tainted nodes (e.g. gVisor pool taints).
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Resources overrides container CPU/memory/ephemeral-storage requests and limits.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// VolumeSize specifies the ephemeral workspace size limit (e.g. "10Gi").
	// +optional
	VolumeSize string `json:"volumeSize,omitempty"`

	// Env provides additional per-task environment variables passed to the sandbox container.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// EphemeralWorkspace enforces ephemeral emptyDir storage with no PVC hibernation or volumeClaimTemplates.
	// +optional
	EphemeralWorkspace bool `json:"ephemeralWorkspace,omitempty"`

	// TimeoutSeconds is the execution TTL for the sandbox. Defaults to 3600 (1 hour).
	// +kubebuilder:default=3600
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`

	// SecretEnv supplies key-value secrets written to an AgentTask-owned Secret and mounted
	// read-only at /run/diverge/secrets instead of plaintext Pod.Spec.Env.
	// +optional
	SecretEnv map[string]string `json:"secretEnv,omitempty"`

	// SecretRef references an existing same-namespace Secret mounted read-only at /run/diverge/secrets
	// instead of placing secretEnv or signed URLs inline on AgentTask.Spec.
	// +optional
	SecretRef string `json:"secretRef,omitempty"`

	// ImagePullSecrets lists Secret references in the task namespace for pulling private sandbox images.
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// NetworkProfile reconciles a per-task NetworkPolicy isolating sandbox egress.
	// +optional
	NetworkProfile AgentTaskNetworkProfile `json:"networkProfile,omitempty"`

	// EgressProxyNamespace selects the namespace hosting egress proxy pods for egress-proxy-only/preview-verify profiles.
	// +optional
	EgressProxyNamespace string `json:"egressProxyNamespace,omitempty"`

	// EgressProxyPodSelector selects the egress proxy pods allowed under egress-proxy-only/preview-verify profiles.
	// +optional
	EgressProxyPodSelector map[string]string `json:"egressProxyPodSelector,omitempty"`

	// EgressProxyPorts restricts allowed TCP ports when connecting to egress proxy pods.
	// Defaults to [8080, 8091, 443] when empty.
	// +optional
	EgressProxyPorts []int32 `json:"egressProxyPorts,omitempty"`

	// PreviewNamespace selects the namespace hosting linked preview Environment pods for preview-verify NetworkPolicies.
	// Defaults to the AgentTask namespace when empty.
	// +optional
	PreviewNamespace string `json:"previewNamespace,omitempty"`

	// AllowedEgressCIDRs lists HTTPS (TCP 443) CIDR blocks reachable by the sandbox (e.g. object storage endpoints).
	// +optional
	AllowedEgressCIDRs []string `json:"allowedEgressCIDRs,omitempty"`

	// CacheVolumes mounts optional pre-warmed PersistentVolumeClaims into inline sandboxes.
	// +optional
	CacheVolumes []AgentTaskCacheVolume `json:"cacheVolumes,omitempty"`

	// ProvisioningTimeoutSeconds caps how long an AgentTask may remain in Provisioning before fast-failing.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ProvisioningTimeoutSeconds int32 `json:"provisioningTimeoutSeconds,omitempty"`

	// PodLabels defines optional additional labels propagated to provisioned sandbox pods and claims.
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// PriorityClassName specifies the Kubernetes PriorityClass for the sandbox pod.
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`
}

// AgentTaskSpec defines the desired execution state of an AgentTask.
type AgentTaskSpec struct {
	// Objective is the human-provided natural language task or specification.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Objective string `json:"objective"`

	// Repository specifies the target VCS repository.
	// +kubebuilder:validation:Required
	Repository AgentTaskRepository `json:"repository"`

	// Sandbox configures the isolated sandbox execution runtime.
	// +optional
	Sandbox AgentTaskSandbox `json:"sandbox,omitempty"`

	// Preview explicitly configures an ephemeral preview Environment for holdout verification.
	// +optional
	Preview *AgentTaskPreviewSpec `json:"preview,omitempty"`

	// BudgetUSD specifies the maximum token and compute spend limit (e.g. "5.00").
	// +optional
	BudgetUSD string `json:"budgetUSD,omitempty"`

	// BudgetTokens specifies the maximum token consumption limit (e.g. 500000).
	// +optional
	BudgetTokens int64 `json:"budgetTokens,omitempty"`

	// MaxIterations sets the maximum number of autonomous build-test-review loops.
	// Defaults to 5.
	// +kubebuilder:default=5
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxIterations int32 `json:"maxIterations,omitempty"`

	// Capabilities defines allowed model tiers (e.g. ["fast", "lite", "smart"]).
	// +optional
	Capabilities []string `json:"capabilities,omitempty"`

	// DraftPR specifies whether PRs created by the agent must be in Draft mode.
	// Defaults to true for safety.
	// +kubebuilder:default=true
	// +optional
	DraftPR bool `json:"draftPR,omitempty"`

	// Suspended pauses the agent execution and scales compute to zero.
	// +optional
	Suspended bool `json:"suspended,omitempty"`

	// Interrupt declaratively interrupts an active sandbox ("none", "checkpoint", or "terminate").
	// Mutable after creation.
	// +kubebuilder:validation:Enum=none;checkpoint;terminate
	// +kubebuilder:default="none"
	// +optional
	Interrupt AgentTaskInterruptMode `json:"interrupt,omitempty"`

	// OrchestrationMode selects internal Diverge orchestration vs external orchestration (no Macaroon/MCP/meter).
	// +optional
	OrchestrationMode AgentTaskOrchestrationMode `json:"orchestrationMode,omitempty"`

	// TTLSecondsAfterFinished configures automatic garbage collection of completed or failed AgentTask CRs.
	// +kubebuilder:validation:Minimum=0
	// +optional
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`
}

// AgentTaskArtifacts records SHA-256 digests of sandbox-produced patch and metadata outputs.
type AgentTaskArtifacts struct {
	// PatchSHA256 is the SHA-256 hex digest reported for the uploaded patch artifact.
	// +optional
	PatchSHA256 string `json:"patchSha256,omitempty"`

	// MetaSHA256 is the SHA-256 hex digest reported for the uploaded metadata artifact.
	// +optional
	MetaSHA256 string `json:"metaSha256,omitempty"`

	// CheckpointSHA256 is the SHA-256 hex digest reported for the uploaded wip.patch checkpoint artifact.
	// +optional
	CheckpointSHA256 string `json:"checkpointSha256,omitempty"`
}

// AgentTaskStatus defines the observed state of an AgentTask.
type AgentTaskStatus struct {
	// Phase is the current lifecycle state.
	// +kubebuilder:default="Pending"
	Phase AgentTaskPhase `json:"phase,omitempty"`

	// SandboxClaimRef is the name of the SandboxClaim created for this task.
	// +optional
	SandboxClaimRef string `json:"sandboxClaimRef,omitempty"`

	// SandboxPodName is the pod executing the sandbox workspace.
	// +optional
	SandboxPodName string `json:"sandboxPodName,omitempty"`

	// SandboxIP is the IP address of the sandbox pod.
	// +optional
	SandboxIP string `json:"sandboxIP,omitempty"`

	// StartedAt records when the sandbox pod or container began executing.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// ExitCode records the container termination exit code once execution completes.
	// +optional
	ExitCode *int32 `json:"exitCode,omitempty"`

	// TerminationReason records the container or pod termination reason (e.g. Completed, OOMKilled, DeadlineExceeded).
	// +optional
	TerminationReason string `json:"terminationReason,omitempty"`

	// Artifacts holds structured digests reported by the sandbox termination log.
	// +optional
	Artifacts *AgentTaskArtifacts `json:"artifacts,omitempty"`

	// PreviewEnvironmentName records the name of the linked Environment provisioned for this AgentTask.
	// +optional
	PreviewEnvironmentName string `json:"previewEnvironmentName,omitempty"`

	// PreviewURL records the live URL of the linked preview Environment once assigned.
	// +optional
	PreviewURL string `json:"previewURL,omitempty"`

	// Iteration tracks the current autonomous loop cycle.
	// +optional
	Iteration int32 `json:"iteration,omitempty"`

	// PRURL is the URL of the created draft pull request once opened.
	// +optional
	PRURL string `json:"prURL,omitempty"`

	// CostUSD is the accumulated token/compute cost in USD.
	// +optional
	CostUSD string `json:"costUSD,omitempty"`

	// TokensConsumed is the accumulated count of prompt and candidate tokens consumed.
	// +optional
	TokensConsumed int64 `json:"tokensConsumed,omitempty"`

	// Message is human-readable status or diagnostic text.
	// +optional
	Message string `json:"message,omitempty"`

	// Conditions describe state transitions and status observations.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastMeterRequestIDs stores a bounded ring buffer (max 32 entries) of recently processed
	// LLM meter request IDs to guarantee idempotency across retries and server replicas.
	// +optional
	LastMeterRequestIDs []string `json:"lastMeterRequestIds,omitempty"`

	// ObservedGeneration is the most recent metadata generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// CompletionTime records when the AgentTask entered Completed or Failed phase.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",description="Agent task lifecycle phase"
// +kubebuilder:printcolumn:name="Sandbox",type="string",JSONPath=".status.sandboxPodName",description="Sandbox pod name"
// +kubebuilder:printcolumn:name="PR",type="string",JSONPath=".status.prURL",description="Draft PR URL"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// AgentTask represents an autonomous AI development task in Diverge.
// It orchestrates an isolated sandbox, code execution, automated testing against preview
// environments, and draft PR generation.
type AgentTask struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentTaskSpec   `json:"spec,omitempty"`
	Status AgentTaskStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentTaskList contains a list of AgentTasks.
type AgentTaskList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentTask `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentTask{}, &AgentTaskList{})
}
