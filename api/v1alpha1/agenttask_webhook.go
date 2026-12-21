package v1alpha1

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// SetupAgentTaskWebhookWithManager registers the validating webhook for AgentTask.
func SetupAgentTaskWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &AgentTask{}).
		WithValidator(&agentTaskValidator{}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-divergedev-com-v1alpha1-agenttask,mutating=false,failurePolicy=fail,sideEffects=None,groups=divergedev.com,resources=agenttasks,verbs=create;update,versions=v1alpha1,name=vagenttask.divergedev.com,admissionReviewVersions=v1

// agentTaskValidator validates AgentTask resources.
type agentTaskValidator struct{}

var _ admission.Validator[*AgentTask] = &agentTaskValidator{}

// ValidateCreate validates a new AgentTask.
func (v *agentTaskValidator) ValidateCreate(_ context.Context, task *AgentTask) (admission.Warnings, error) {
	return nil, ValidateAgentTask(task).ToAggregate()
}

// ValidateUpdate validates an updated AgentTask.
func (v *agentTaskValidator) ValidateUpdate(_ context.Context, oldTask *AgentTask, newTask *AgentTask) (admission.Warnings, error) {
	if newTask != nil && newTask.DeletionTimestamp != nil {
		return nil, nil
	}
	allErrs := ValidateAgentTask(newTask)
	if oldTask != nil && newTask != nil && effectiveOrchestrationMode(oldTask.Spec.OrchestrationMode) != effectiveOrchestrationMode(newTask.Spec.OrchestrationMode) {
		allErrs = append(allErrs, field.Invalid(
			field.NewPath("spec", "orchestrationMode"),
			newTask.Spec.OrchestrationMode,
			"orchestrationMode is immutable",
		))
	}
	return nil, allErrs.ToAggregate()
}

func effectiveOrchestrationMode(mode AgentTaskOrchestrationMode) AgentTaskOrchestrationMode {
	if mode == "" {
		return AgentTaskOrchestrationModeInternal
	}
	return mode
}

// ValidateDelete is a no-op for deletion.
func (v *agentTaskValidator) ValidateDelete(_ context.Context, _ *AgentTask) (admission.Warnings, error) {
	return nil, nil
}

// ValidateAgentTask performs structural and security validation on an AgentTask.
func ValidateAgentTask(task *AgentTask) field.ErrorList {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	// Blocked namespace check
	if blockedNamespaces[task.Namespace] {
		allErrs = append(allErrs, field.Forbidden(
			field.NewPath("metadata", "namespace"),
			fmt.Sprintf("namespace %q is blocked for agent tasks", task.Namespace),
		))
	}

	// Validate objective
	if strings.TrimSpace(task.Spec.Objective) == "" {
		allErrs = append(allErrs, field.Required(specPath.Child("objective"), "objective is required"))
	}

	// Validate orchestrationMode & pushMode enums
	switch task.Spec.OrchestrationMode {
	case "", AgentTaskOrchestrationModeInternal, AgentTaskOrchestrationModeExternal:
	default:
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("orchestrationMode"),
			task.Spec.OrchestrationMode,
			`must be "internal" or "external"`,
		))
	}

	switch task.Spec.Repository.PushMode {
	case "", AgentTaskPushModeGit, AgentTaskPushModeNone:
	default:
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("repository", "pushMode"),
			task.Spec.Repository.PushMode,
			`must be "git" or "none"`,
		))
	}

	switch task.Spec.Interrupt {
	case "", AgentTaskInterruptNone, AgentTaskInterruptCheckpoint, AgentTaskInterruptTerminate:
	default:
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("interrupt"),
			task.Spec.Interrupt,
			`must be "none", "checkpoint", or "terminate"`,
		))
	}

	// Validate repository configuration according to pushMode
	repoURLPath := specPath.Child("repository", "url")
	repoURL := strings.TrimSpace(task.Spec.Repository.URL)
	if task.Spec.Repository.PushMode == AgentTaskPushModeNone {
		if repoURL != "" && !isValidRepoURL(repoURL) {
			allErrs = append(allErrs, field.Invalid(
				repoURLPath,
				task.Spec.Repository.URL,
				"must start with https://, http://, ssh://, or git@",
			))
		}
		hasSecretRef := strings.TrimSpace(task.Spec.Sandbox.SecretRef) != ""
		if strings.TrimSpace(task.Spec.Repository.TarballURL) == "" {
			if !hasSecretRef {
				allErrs = append(allErrs, field.Required(
					specPath.Child("repository", "tarballURL"),
					`tarballURL is required when pushMode is "none" and sandbox.secretRef is unset`,
				))
			}
		} else if !isValidSignedHTTPURL(task.Spec.Repository.TarballURL) {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("repository", "tarballURL"),
				task.Spec.Repository.TarballURL,
				"must be a valid https:// URL",
			))
		}
		if strings.TrimSpace(task.Spec.Repository.UploadPatchURL) == "" {
			if !hasSecretRef {
				allErrs = append(allErrs, field.Required(
					specPath.Child("repository", "uploadPatchURL"),
					`uploadPatchURL is required when pushMode is "none" and sandbox.secretRef is unset`,
				))
			}
		} else if !isValidSignedHTTPURL(task.Spec.Repository.UploadPatchURL) {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("repository", "uploadPatchURL"),
				task.Spec.Repository.UploadPatchURL,
				"must be a valid https:// URL",
			))
		}
		if metaURL := strings.TrimSpace(task.Spec.Repository.UploadMetaURL); metaURL != "" && !isValidSignedHTTPURL(metaURL) {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("repository", "uploadMetaURL"),
				task.Spec.Repository.UploadMetaURL,
				"must be a valid https:// URL",
			))
		}
		if chkURL := strings.TrimSpace(task.Spec.Repository.UploadCheckpointURL); chkURL != "" && !isValidSignedHTTPURL(chkURL) {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("repository", "uploadCheckpointURL"),
				task.Spec.Repository.UploadCheckpointURL,
				"must be a valid https:// URL",
			))
		}
		if strings.TrimSpace(task.Annotations["divergedev.com/scm-secret"]) != "" {
			allErrs = append(allErrs, field.Forbidden(
				field.NewPath("metadata", "annotations", "divergedev.com/scm-secret"),
				`scm-secret annotation is forbidden when repository.pushMode is "none"`,
			))
		}
		for i, env := range task.Spec.Sandbox.Env {
			switch strings.TrimSpace(env.Name) {
			case "DIVERGE_SCM_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN":
				allErrs = append(allErrs, field.Forbidden(
					specPath.Child("sandbox", "env").Index(i).Child("name"),
					fmt.Sprintf("SCM credential env var %q is forbidden when pushMode is \"none\"", env.Name),
				))
			}
		}
	} else {
		if strings.TrimSpace(task.Spec.Repository.UploadCheckpointURL) != "" {
			allErrs = append(allErrs, field.Forbidden(
				specPath.Child("repository", "uploadCheckpointURL"),
				`uploadCheckpointURL is only supported when repository.pushMode is "none"`,
			))
		}
		if repoURL == "" {
			allErrs = append(allErrs, field.Required(repoURLPath, "repository URL is required"))
		} else if !isValidRepoURL(repoURL) {
			allErrs = append(allErrs, field.Invalid(
				repoURLPath,
				task.Spec.Repository.URL,
				"must start with https://, http://, ssh://, or git@",
			))
		}
	}

	// Validate budgetUSD
	if task.Spec.BudgetUSD != "" {
		v, err := strconv.ParseFloat(task.Spec.BudgetUSD, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("budgetUSD"),
				task.Spec.BudgetUSD,
				"must be a positive decimal amount (e.g. \"5.00\")",
			))
		}
	}

	// Validate budgetTokens
	if task.Spec.BudgetTokens < 0 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("budgetTokens"),
			task.Spec.BudgetTokens,
			"must be non-negative",
		))
	}

	// Validate maxIterations
	if task.Spec.MaxIterations < 0 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("maxIterations"),
			task.Spec.MaxIterations,
			"must be non-negative",
		))
	}

	// Validate sandbox.timeoutSeconds and provisioningTimeoutSeconds
	if task.Spec.Sandbox.TimeoutSeconds < 0 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("sandbox", "timeoutSeconds"),
			task.Spec.Sandbox.TimeoutSeconds,
			"must be non-negative",
		))
	}
	if task.Spec.Sandbox.ProvisioningTimeoutSeconds < 0 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("sandbox", "provisioningTimeoutSeconds"),
			task.Spec.Sandbox.ProvisioningTimeoutSeconds,
			"must be non-negative",
		))
	}

	// Validate sandbox.volumeSize
	if sz := strings.TrimSpace(task.Spec.Sandbox.VolumeSize); sz != "" {
		qty, err := resource.ParseQuantity(sz)
		if err != nil || qty.Sign() <= 0 {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("sandbox", "volumeSize"),
				task.Spec.Sandbox.VolumeSize,
				"must be a positive Kubernetes resource quantity (e.g. \"10Gi\")",
			))
		}
	}

	// PoolRef / TemplateRef SandboxClaims delegate pod template fields to the SandboxTemplate
	if strings.TrimSpace(task.Spec.Sandbox.PoolRef) != "" || strings.TrimSpace(task.Spec.Sandbox.TemplateRef) != "" {
		sandboxPath := specPath.Child("sandbox")
		for i, env := range task.Spec.Sandbox.Env {
			if env.ValueFrom != nil {
				allErrs = append(allErrs, field.Invalid(
					sandboxPath.Child("env").Index(i).Child("valueFrom"),
					env.Name,
					"valueFrom is not supported when poolRef or templateRef is set; use literal value",
				))
			}
		}
		if strings.TrimSpace(task.Spec.Sandbox.RuntimeClassName) != "" {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("runtimeClassName"), task.Spec.Sandbox.RuntimeClassName, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if strings.TrimSpace(task.Spec.Sandbox.PriorityClassName) != "" {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("priorityClassName"), task.Spec.Sandbox.PriorityClassName, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if len(task.Spec.Sandbox.NodeSelector) > 0 {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("nodeSelector"), task.Spec.Sandbox.NodeSelector, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if len(task.Spec.Sandbox.Tolerations) > 0 {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("tolerations"), task.Spec.Sandbox.Tolerations, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if strings.TrimSpace(task.Spec.Sandbox.VolumeSize) != "" {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("volumeSize"), task.Spec.Sandbox.VolumeSize, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if len(task.Spec.Sandbox.CacheVolumes) > 0 {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("cacheVolumes"), len(task.Spec.Sandbox.CacheVolumes), "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if strings.TrimSpace(task.Spec.Sandbox.SecretRef) != "" {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("secretRef"), task.Spec.Sandbox.SecretRef, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if len(task.Spec.Sandbox.ImagePullSecrets) > 0 {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("imagePullSecrets"), len(task.Spec.Sandbox.ImagePullSecrets), "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
	}

	if secretRef := strings.TrimSpace(task.Spec.Sandbox.SecretRef); secretRef != "" {
		if errs := validation.IsDNS1123Subdomain(secretRef); len(errs) > 0 {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("sandbox", "secretRef"),
				task.Spec.Sandbox.SecretRef,
				strings.Join(errs, "; "),
			))
		}
		if len(task.Spec.Sandbox.SecretEnv) > 0 {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("sandbox", "secretRef"),
				task.Spec.Sandbox.SecretRef,
				"secretRef and secretEnv are mutually exclusive",
			))
		}
	}

	for i, ips := range task.Spec.Sandbox.ImagePullSecrets {
		name := strings.TrimSpace(ips.Name)
		if name == "" {
			allErrs = append(allErrs, field.Required(
				specPath.Child("sandbox", "imagePullSecrets").Index(i).Child("name"),
				"imagePullSecret name is required",
			))
			continue
		}
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("sandbox", "imagePullSecrets").Index(i).Child("name"),
				ips.Name,
				strings.Join(errs, "; "),
			))
		}
	}

	seenCacheNames := make(map[string]bool, len(task.Spec.Sandbox.CacheVolumes))
	for i, cv := range task.Spec.Sandbox.CacheVolumes {
		cvPath := specPath.Child("sandbox", "cacheVolumes").Index(i)
		name := strings.TrimSpace(cv.Name)
		if name == "" || len(validation.IsDNS1123Label(name)) > 0 {
			allErrs = append(allErrs, field.Invalid(cvPath.Child("name"), cv.Name, "must be a valid DNS-1123 label"))
		} else if isReservedVolumeName(name) {
			allErrs = append(allErrs, field.Invalid(cvPath.Child("name"), cv.Name, "cannot reuse reserved volume name"))
		} else if seenCacheNames[name] {
			allErrs = append(allErrs, field.Duplicate(cvPath.Child("name"), cv.Name))
		} else {
			seenCacheNames[name] = true
		}

		if strings.TrimSpace(cv.ClaimName) == "" {
			allErrs = append(allErrs, field.Required(cvPath.Child("claimName"), "claimName is required"))
		}
		if errMsg := validateCacheMountPath(cv.MountPath); errMsg != "" {
			allErrs = append(allErrs, field.Invalid(cvPath.Child("mountPath"), cv.MountPath, errMsg))
		}
		if sub := strings.TrimSpace(cv.SubPath); sub != "" {
			if strings.HasPrefix(sub, "/") || strings.Contains(sub, "..") {
				allErrs = append(allErrs, field.Invalid(cvPath.Child("subPath"), cv.SubPath, "must be relative and must not contain '..'"))
			}
		}
	}

	if task.Spec.Preview != nil && (task.Spec.Preview.Port < 0 || task.Spec.Preview.Port > 65535) {
		allErrs = append(allErrs, field.Invalid(specPath.Child("preview", "port"), task.Spec.Preview.Port, "must be between 0 and 65535"))
	}

	switch task.Spec.Sandbox.NetworkProfile {
	case "", AgentTaskNetworkProfileDefault, AgentTaskNetworkProfileAirgappedCodemod, AgentTaskNetworkProfileEgressProxyOnly, AgentTaskNetworkProfilePreviewVerify:
	default:
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("sandbox", "networkProfile"),
			task.Spec.Sandbox.NetworkProfile,
			`must be one of "default", "airgapped-codemod", "egress-proxy-only", or "preview-verify"`,
		))
	}

	for i, cidr := range task.Spec.Sandbox.AllowedEgressCIDRs {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(cidr)); err != nil {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("sandbox", "allowedEgressCIDRs").Index(i),
				cidr,
				"must be a valid CIDR block (e.g. 10.0.0.0/8)",
			))
		}
	}

	for k := range task.Spec.Sandbox.SecretEnv {
		if !isValidSecretEnvKey(k) {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("sandbox", "secretEnv").Key(k),
				k,
				"must be a valid non-empty single-segment key without '/' or '..'",
			))
		}
	}

	for i, port := range task.Spec.Sandbox.EgressProxyPorts {
		if port < 1 || port > 65535 {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("sandbox", "egressProxyPorts").Index(i),
				port,
				"must be between 1 and 65535",
			))
		}
	}

	if previewNS := strings.TrimSpace(task.Spec.Sandbox.PreviewNamespace); previewNS != "" {
		if errs := validation.IsDNS1123Label(previewNS); len(errs) > 0 {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("sandbox", "previewNamespace"),
				task.Spec.Sandbox.PreviewNamespace,
				strings.Join(errs, "; "),
			))
		}
	}

	for k, v := range task.Spec.Sandbox.PodLabels {
		labelPath := specPath.Child("sandbox", "podLabels").Key(k)
		if isReservedPodLabel(k) {
			allErrs = append(allErrs, field.Forbidden(
				labelPath,
				fmt.Sprintf("label key %q is reserved by Diverge", k),
			))
			continue
		}
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			allErrs = append(allErrs, field.Invalid(labelPath, k, strings.Join(errs, "; ")))
		}
		if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
			allErrs = append(allErrs, field.Invalid(labelPath, v, strings.Join(errs, "; ")))
		}
	}

	// Validate ttlSecondsAfterFinished
	if task.Spec.TTLSecondsAfterFinished != nil && *task.Spec.TTLSecondsAfterFinished < 0 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("ttlSecondsAfterFinished"),
			*task.Spec.TTLSecondsAfterFinished,
			"must be non-negative",
		))
	}

	return allErrs
}

func isReservedPodLabel(key string) bool {
	switch strings.TrimSpace(key) {
	case "divergedev.com/agent-task", "divergedev.com/sandbox-provider", "app.kubernetes.io/managed-by":
		return true
	default:
		return false
	}
}

func isReservedVolumeName(name string) bool {
	switch name {
	case "workspace", "tmp", "work", "token", "task-secrets":
		return true
	default:
		return false
	}
}

func validateCacheMountPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "/") {
		return "must be an absolute path"
	}
	if strings.Contains(trimmed, "..") {
		return "must not contain '..'"
	}
	cleaned := path.Clean(trimmed)
	switch cleaned {
	case "/", "/workspace", "/work", "/tmp", "/etc/diverge", "/run/diverge":
		return "cannot mount over reserved sandbox path"
	}
	if strings.HasPrefix(cleaned, "/etc/diverge/") || strings.HasPrefix(cleaned, "/run/diverge/") {
		return "cannot mount under reserved diverge secrets path"
	}
	return ""
}

func isValidSecretEnvKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || trimmed == "." || trimmed == ".." || trimmed != key {
		return false
	}
	if strings.Contains(trimmed, "/") || strings.Contains(trimmed, "\\") || strings.Contains(trimmed, "..") {
		return false
	}
	return true
}

func isValidSignedHTTPURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	return u.Scheme == "https" && u.Host != ""
}

func isValidRepoURL(u string) bool {
	return strings.HasPrefix(u, "https://") ||
		strings.HasPrefix(u, "http://") ||
		strings.HasPrefix(u, "ssh://") ||
		strings.HasPrefix(u, "git@")
}
