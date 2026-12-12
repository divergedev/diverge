package v1alpha1

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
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
		if strings.TrimSpace(task.Spec.Repository.TarballURL) == "" {
			allErrs = append(allErrs, field.Required(
				specPath.Child("repository", "tarballURL"),
				`tarballURL is required when pushMode is "none"`,
			))
		} else if !isValidSignedHTTPURL(task.Spec.Repository.TarballURL) {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("repository", "tarballURL"),
				task.Spec.Repository.TarballURL,
				"must be a valid https:// URL",
			))
		}
		if strings.TrimSpace(task.Spec.Repository.UploadPatchURL) == "" {
			allErrs = append(allErrs, field.Required(
				specPath.Child("repository", "uploadPatchURL"),
				`uploadPatchURL is required when pushMode is "none"`,
			))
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

	// Validate sandbox.timeoutSeconds
	if task.Spec.Sandbox.TimeoutSeconds < 0 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("sandbox", "timeoutSeconds"),
			task.Spec.Sandbox.TimeoutSeconds,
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
		if len(task.Spec.Sandbox.NodeSelector) > 0 {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("nodeSelector"), task.Spec.Sandbox.NodeSelector, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if len(task.Spec.Sandbox.Tolerations) > 0 {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("tolerations"), task.Spec.Sandbox.Tolerations, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
		if strings.TrimSpace(task.Spec.Sandbox.VolumeSize) != "" {
			allErrs = append(allErrs, field.Invalid(sandboxPath.Child("volumeSize"), task.Spec.Sandbox.VolumeSize, "must be configured on the referenced SandboxTemplate when poolRef or templateRef is set"))
		}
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
