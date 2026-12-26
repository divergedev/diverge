package v1alpha1

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// EnvironmentValidationOptions configures optional admission bounds for Environment resources.
type EnvironmentValidationOptions struct {
	MaxTTL time.Duration
}

// SetupEnvironmentWebhookWithManager registers the validating webhook for Environment.
func SetupEnvironmentWebhookWithManager(mgr ctrl.Manager) error {
	return SetupEnvironmentWebhookWithOptions(mgr, EnvironmentValidationOptions{})
}

// SetupEnvironmentWebhookWithOptions registers the validating webhook for Environment with bounds.
func SetupEnvironmentWebhookWithOptions(mgr ctrl.Manager, opts EnvironmentValidationOptions) error {
	return ctrl.NewWebhookManagedBy(mgr, &Environment{}).
		WithValidator(&environmentValidator{opts: opts}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-divergedev-com-v1alpha1-environment,mutating=false,failurePolicy=fail,sideEffects=None,groups=divergedev.com,resources=environments,verbs=create;update,versions=v1alpha1,name=venvironment.divergedev.com,admissionReviewVersions=v1

// environmentValidator validates Environment resources.
type environmentValidator struct {
	opts EnvironmentValidationOptions
}

var _ admission.Validator[*Environment] = &environmentValidator{}

// ValidateCreate validates a new Environment.
func (v *environmentValidator) ValidateCreate(_ context.Context, env *Environment) (admission.Warnings, error) {
	return nil, ValidateEnvironmentWithOptions(env, v.opts).ToAggregate()
}

// ValidateUpdate validates an updated Environment.
func (v *environmentValidator) ValidateUpdate(_ context.Context, oldEnv *Environment, newEnv *Environment) (admission.Warnings, error) {
	if newEnv != nil && newEnv.DeletionTimestamp != nil {
		errs := append(validateClusterRefImmutability(oldEnv, newEnv), validateWorkloadNamespaceImmutability(oldEnv, newEnv)...)
		return nil, errs.ToAggregate()
	}
	errs := ValidateEnvironmentWithOptions(newEnv, v.opts)
	errs = append(errs, validateClusterRefImmutability(oldEnv, newEnv)...)
	errs = append(errs, validateWorkloadNamespaceImmutability(oldEnv, newEnv)...)
	return nil, errs.ToAggregate()
}

// ValidateEnvironmentWithOptions performs structural, security, and optional TTL-bound validation on an Environment.
func ValidateEnvironmentWithOptions(env *Environment, opts EnvironmentValidationOptions) field.ErrorList {
	allErrs := ValidateEnvironment(env)
	if env != nil && opts.MaxTTL > 0 && env.Spec.Lifecycle.TTL != nil && env.Spec.Lifecycle.TTL.Duration > opts.MaxTTL {
		allErrs = append(allErrs, field.Invalid(
			field.NewPath("spec", "lifecycle", "ttl"),
			env.Spec.Lifecycle.TTL.Duration.String(),
			fmt.Sprintf("must not exceed max environment TTL (%s)", opts.MaxTTL),
		))
	}
	return allErrs
}

// ValidateEnvironmentUpdate validates structural rules and clusterRef/workload-namespace immutability across an Environment update.
func ValidateEnvironmentUpdate(oldEnv, newEnv *Environment) field.ErrorList {
	errs := ValidateEnvironment(newEnv)
	errs = append(errs, validateClusterRefImmutability(oldEnv, newEnv)...)
	errs = append(errs, validateWorkloadNamespaceImmutability(oldEnv, newEnv)...)
	return errs
}

func validateWorkloadNamespaceImmutability(oldEnv, newEnv *Environment) field.ErrorList {
	var allErrs field.ErrorList
	if oldEnv != nil && newEnv != nil && oldEnv.Status.Phase != "" && oldEnv.WorkloadNamespace() != newEnv.WorkloadNamespace() {
		allErrs = append(allErrs, field.Forbidden(
			field.NewPath("spec", "serviceConfig", "namespace"),
			fmt.Sprintf("workload namespace is immutable once provisioned (current %q, requested %q); recreate the Environment to change target namespaces", oldEnv.WorkloadNamespace(), newEnv.WorkloadNamespace()),
		))
	}
	return allErrs
}

func validateClusterRefImmutability(oldEnv, newEnv *Environment) field.ErrorList {
	var allErrs field.ErrorList
	if oldEnv != nil && newEnv != nil && strings.TrimSpace(oldEnv.Status.TargetCluster) != "" {
		if !EqualClusterTargetRef(oldEnv.Spec.Deploy.ClusterRef, newEnv.Spec.Deploy.ClusterRef, newEnv.Namespace) {
			allErrs = append(allErrs, field.Forbidden(
				field.NewPath("spec", "deploy", "clusterRef"),
				fmt.Sprintf("clusterRef is immutable once targetCluster (%q) is assigned; recreate the Environment to change target clusters", oldEnv.Status.TargetCluster),
			))
		}
	}
	return allErrs
}

// ValidateDelete is a no-op for deletion.
func (v *environmentValidator) ValidateDelete(_ context.Context, _ *Environment) (admission.Warnings, error) {
	return nil, nil
}

// ValidateEnvironment performs structural and security validation on an Environment.
func ValidateEnvironment(env *Environment) field.ErrorList {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	// Blocked namespace check
	if blockedNamespaces[env.Namespace] {
		allErrs = append(allErrs, field.Forbidden(
			field.NewPath("metadata", "namespace"),
			fmt.Sprintf("namespace %q is blocked for preview environments", env.Namespace),
		))
	}

	// Validate source
	sourcePath := specPath.Child("source")
	provider := strings.TrimSpace(env.Spec.Source.Provider)
	switch provider {
	case "":
		allErrs = append(allErrs, field.Required(sourcePath.Child("provider"), "source provider is required"))
	case "github", "gitlab", "local":
	default:
		allErrs = append(allErrs, field.NotSupported(sourcePath.Child("provider"), env.Spec.Source.Provider, []string{"github", "gitlab", "local"}))
	}

	if strings.TrimSpace(env.Spec.Source.Branch) == "" {
		allErrs = append(allErrs, field.Required(sourcePath.Child("branch"), "source branch is required"))
	}

	// Validate cross-namespace SecretRefs and clusterRef sentinel constraints
	allErrs = append(allErrs, validateSecretRefs(env.Spec.EnvFrom, env.Namespace, specPath.Child("envFrom"))...)
	allErrs = append(allErrs, validateSecretRefs(env.Spec.Deploy.EnvFrom, env.Namespace, specPath.Child("deploy", "envFrom"))...)
	allErrs = append(allErrs, validateClusterTargetRef(env.Spec.Deploy.ClusterRef, env.Namespace, specPath.Child("deploy", "clusterRef"))...)
	if env.Spec.Database.MigrationJob != nil {
		allErrs = append(allErrs, validateSecretRefs(
			env.Spec.Database.MigrationJob.EnvFrom,
			env.Namespace,
			specPath.Child("database", "migrationJob", "envFrom"),
		)...)
	}

	// Validate routing
	if env.Spec.Routing.Mode == "subdomain" && strings.TrimSpace(env.Spec.Routing.BaseDomain) == "" {
		allErrs = append(allErrs, field.Required(
			specPath.Child("routing", "baseDomain"),
			"baseDomain is required when routing mode is \"subdomain\"",
		))
	}

	// Validate deploy.manifests
	if env.Spec.Deploy.Manifests != nil && env.Spec.Deploy.Manifests.Type == "url" {
		manifestsPath := specPath.Child("deploy", "manifests")
		u := strings.TrimSpace(env.Spec.Deploy.Manifests.URL)
		if u == "" {
			allErrs = append(allErrs, field.Required(manifestsPath.Child("url"), "url is required when manifests type is \"url\""))
		} else if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			allErrs = append(allErrs, field.Invalid(manifestsPath.Child("url"), env.Spec.Deploy.Manifests.URL, "must start with http:// or https://"))
		}
	}

	// Validate database.atlas
	if env.Spec.Database.Atlas != nil {
		atlasPath := specPath.Child("database", "atlas")
		switch env.Spec.Database.Atlas.Mode {
		case "versioned":
			if strings.TrimSpace(env.Spec.Database.Atlas.MigrationConfigMap) == "" {
				allErrs = append(allErrs, field.Required(
					atlasPath.Child("migrationConfigMap"),
					"migrationConfigMap is required when atlas mode is \"versioned\"",
				))
			}
		case "declarative":
			if strings.TrimSpace(env.Spec.Database.Atlas.SchemaConfigMap) == "" {
				allErrs = append(allErrs, field.Required(
					atlasPath.Child("schemaConfigMap"),
					"schemaConfigMap is required when atlas mode is \"declarative\"",
				))
			}
		}
	}

	// Validate serviceConfig.endpoint and serviceConfig.tunnel
	if env.Spec.ServiceConfig != nil {
		if env.Spec.ServiceConfig.Tunnel && strings.TrimSpace(env.Spec.ServiceConfig.Endpoint) != "" {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("serviceConfig", "tunnel"),
				env.Spec.ServiceConfig.Tunnel,
				"tunnel and endpoint are mutually exclusive",
			))
		}
		if env.Spec.ServiceConfig.Endpoint != "" {
			if err := validateEndpoint(env.Spec.ServiceConfig.Endpoint); err != nil {
				allErrs = append(allErrs, field.Invalid(
					specPath.Child("serviceConfig", "endpoint"),
					env.Spec.ServiceConfig.Endpoint,
					err.Error(),
				))
			}
		}
		if env.Spec.ServiceConfig.CloneBaseline {
			clonePath := specPath.Child("serviceConfig", "cloneBaseline")
			cloneNS := strings.TrimSpace(env.Spec.ServiceConfig.Namespace)
			if cloneNS == "" {
				allErrs = append(allErrs, field.Required(
					specPath.Child("serviceConfig", "namespace"),
					"namespace is required when cloneBaseline is true",
				))
			} else if errs := validation.IsDNS1123Label(cloneNS); len(errs) > 0 {
				allErrs = append(allErrs, field.Invalid(
					specPath.Child("serviceConfig", "namespace"),
					env.Spec.ServiceConfig.Namespace,
					fmt.Sprintf("must be a valid DNS-1123 label: %s", strings.Join(errs, "; ")),
				))
			} else if blockedNamespaces[cloneNS] {
				allErrs = append(allErrs, field.Forbidden(
					specPath.Child("serviceConfig", "namespace"),
					fmt.Sprintf("namespace %q is blocked for preview environments", cloneNS),
				))
			}
			if strings.TrimSpace(env.Spec.ServiceConfig.ServiceName) == "" {
				allErrs = append(allErrs, field.Required(
					specPath.Child("serviceConfig", "serviceName"),
					"serviceName is required when cloneBaseline is true",
				))
			}
			if env.Spec.ServiceConfig.Tunnel || strings.TrimSpace(env.Spec.ServiceConfig.Endpoint) != "" {
				allErrs = append(allErrs, field.Invalid(
					clonePath,
					true,
					"cloneBaseline cannot be combined with tunnel or endpoint",
				))
			}
			if env.Spec.Deploy.Namespace == "create" {
				allErrs = append(allErrs, field.Invalid(
					clonePath,
					true,
					"cloneBaseline deploys into spec.serviceConfig.namespace and cannot be combined with deploy.namespace=\"create\"",
				))
			}
		}
		if env.Spec.ServiceConfig.StripBaselineSecrets && !env.Spec.ServiceConfig.CloneBaseline {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("serviceConfig", "stripBaselineSecrets"),
				true,
				"stripBaselineSecrets requires cloneBaseline: true",
			))
		}
		if sa := strings.TrimSpace(env.Spec.ServiceConfig.ServiceAccountName); sa != "" {
			saPath := specPath.Child("serviceConfig", "serviceAccountName")
			if !env.Spec.ServiceConfig.CloneBaseline {
				allErrs = append(allErrs, field.Invalid(
					saPath,
					env.Spec.ServiceConfig.ServiceAccountName,
					"serviceAccountName requires cloneBaseline: true",
				))
			} else if errs := validation.IsDNS1123Subdomain(sa); len(errs) > 0 {
				allErrs = append(allErrs, field.Invalid(
					saPath,
					env.Spec.ServiceConfig.ServiceAccountName,
					fmt.Sprintf("must be a valid DNS-1123 subdomain: %s", strings.Join(errs, "; ")),
				))
			}
		}
	}

	return allErrs
}

func validateClusterTargetRef(ref *ClusterTargetRef, envNamespace string, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	if ref == nil || ref.KubeconfigSecretRef == nil {
		return errs
	}
	effectiveName := strings.TrimSpace(ref.Name)
	if effectiveName == "" {
		effectiveName = strings.TrimSpace(ref.KubeconfigSecretRef.Name)
	}
	if strings.EqualFold(effectiveName, "local") {
		errs = append(errs, field.Forbidden(
			path,
			"remote clusterRef with kubeconfigSecretRef cannot resolve to reserved cluster name \"local\"",
		))
	}
	if envNamespace != "" {
		secNS := strings.TrimSpace(ref.KubeconfigSecretRef.Namespace)
		if secNS != "" && secNS != envNamespace {
			errs = append(errs, field.Forbidden(
				path.Child("kubeconfigSecretRef", "namespace"),
				"cross-namespace SecretRef is not allowed",
			))
		}
	}
	return errs
}

func validateSecretRefs(refs []SecretRef, envNamespace string, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	for i, ref := range refs {
		if ref.Namespace != "" && ref.Namespace != envNamespace {
			errs = append(errs, field.Forbidden(
				path.Index(i).Child("namespace"),
				"cross-namespace SecretRef is not allowed",
			))
		}
	}
	return errs
}
