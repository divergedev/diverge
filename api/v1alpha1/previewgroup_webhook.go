package v1alpha1

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// PreviewGroupValidationOptions configures optional admission bounds for PreviewGroup resources.
type PreviewGroupValidationOptions struct {
	MaxTTL      time.Duration
	MaxServices int
}

// SetupPreviewGroupWebhookWithManager registers the validating webhook.
func SetupPreviewGroupWebhookWithManager(mgr ctrl.Manager) error {
	return SetupPreviewGroupWebhookWithOptions(mgr, PreviewGroupValidationOptions{})
}

// SetupPreviewGroupWebhookWithOptions registers the validating webhook with optional bounds.
func SetupPreviewGroupWebhookWithOptions(mgr ctrl.Manager, opts PreviewGroupValidationOptions) error {
	return ctrl.NewWebhookManagedBy(mgr, &PreviewGroup{}).
		WithValidator(&previewGroupValidator{opts: opts}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-divergedev-com-v1alpha1-previewgroup,mutating=false,failurePolicy=fail,sideEffects=None,groups=divergedev.com,resources=previewgroups,verbs=create;update,versions=v1alpha1,name=vpreviewgroup.divergedev.com,admissionReviewVersions=v1

// previewGroupValidator validates PreviewGroup resources.
type previewGroupValidator struct {
	opts PreviewGroupValidationOptions
}

var _ admission.Validator[*PreviewGroup] = &previewGroupValidator{}

// ValidateCreate validates a new PreviewGroup.
func (v *previewGroupValidator) ValidateCreate(_ context.Context, pg *PreviewGroup) (admission.Warnings, error) {
	return nil, ValidatePreviewGroupWithOptions(pg, v.opts).ToAggregate()
}

// ValidateUpdate validates an updated PreviewGroup.
func (v *previewGroupValidator) ValidateUpdate(_ context.Context, oldPG *PreviewGroup, newPG *PreviewGroup) (admission.Warnings, error) {
	if newPG != nil && newPG.DeletionTimestamp != nil {
		return nil, validatePreviewGroupClusterRefImmutability(oldPG, newPG).ToAggregate()
	}
	errs := append(ValidatePreviewGroupWithOptions(newPG, v.opts), validatePreviewGroupClusterRefImmutability(oldPG, newPG)...)
	return nil, errs.ToAggregate()
}

// ValidatePreviewGroupWithOptions performs structural and optional TTL/service-count validation on a PreviewGroup.
func ValidatePreviewGroupWithOptions(pg *PreviewGroup, opts PreviewGroupValidationOptions) field.ErrorList {
	allErrs := validatePreviewGroup(pg)
	if pg == nil {
		return allErrs
	}
	if opts.MaxTTL > 0 && pg.Spec.Lifecycle != nil && pg.Spec.Lifecycle.TTL != nil && pg.Spec.Lifecycle.TTL.Duration > opts.MaxTTL {
		allErrs = append(allErrs, field.Invalid(
			field.NewPath("spec", "lifecycle", "ttl"),
			pg.Spec.Lifecycle.TTL.Duration.String(),
			fmt.Sprintf("must not exceed max preview group TTL (%s)", opts.MaxTTL),
		))
	}
	if opts.MaxServices > 0 && len(pg.Spec.Services) > opts.MaxServices {
		allErrs = append(allErrs, field.TooMany(
			field.NewPath("spec", "services"),
			len(pg.Spec.Services),
			opts.MaxServices,
		))
	}
	return allErrs
}

// EffectivePreviewGroupClusterRef resolves the effective ClusterTargetRef for a service within a PreviewGroup,
// applying service-level overrides over the group-level default.
func EffectivePreviewGroupClusterRef(pg *PreviewGroup, svc PreviewGroupServiceSpec) *ClusterTargetRef {
	var ref *ClusterTargetRef
	if pg != nil && pg.Spec.ClusterRef != nil {
		ref = pg.Spec.ClusterRef
	}
	if svc.ClusterRef != nil {
		ref = svc.ClusterRef
	}
	return ref
}

// ValidatePreviewGroupUpdate validates structural rules and prevents mutating an existing non-baseline service's
// effective clusterRef (whether via group-level spec.clusterRef or service-level spec.services[*].clusterRef).
func ValidatePreviewGroupUpdate(oldPG, newPG *PreviewGroup) field.ErrorList {
	return append(validatePreviewGroup(newPG), validatePreviewGroupClusterRefImmutability(oldPG, newPG)...)
}

func validatePreviewGroupClusterRefImmutability(oldPG, newPG *PreviewGroup) field.ErrorList {
	var allErrs field.ErrorList
	if oldPG == nil || newPG == nil {
		return allErrs
	}

	oldServices := make(map[string]PreviewGroupServiceSpec, len(oldPG.Spec.Services))
	for _, svc := range oldPG.Spec.Services {
		if svc.Name != "" && svc.Mode != ServiceModeBaseline {
			oldServices[svc.Name] = svc
		}
	}

	servicesPath := field.NewPath("spec", "services")
	for i, svc := range newPG.Spec.Services {
		if svc.Name == "" || svc.Mode == ServiceModeBaseline {
			continue
		}
		oldSvc, existed := oldServices[svc.Name]
		if !existed {
			continue
		}
		targetNS := svc.Namespace
		if targetNS == "" {
			targetNS = "default"
		}
		oldRef := EffectivePreviewGroupClusterRef(oldPG, oldSvc)
		newRef := EffectivePreviewGroupClusterRef(newPG, svc)
		if !EqualClusterTargetRef(oldRef, newRef, targetNS) {
			allErrs = append(allErrs, field.Forbidden(
				servicesPath.Index(i).Child("clusterRef"),
				fmt.Sprintf("effective clusterRef for existing service %q is immutable; remove and recreate the service or recreate the PreviewGroup to move clusters", svc.Name),
			))
		}
	}

	return allErrs
}

// ValidateDelete is a no-op for deletion.
func (v *previewGroupValidator) ValidateDelete(_ context.Context, _ *PreviewGroup) (admission.Warnings, error) {
	return nil, nil
}

// blockedNamespaces are namespaces that cannot be targeted by preview services.
var blockedNamespaces = map[string]bool{
	"kube-system":     true,
	"kube-public":     true,
	"kube-node-lease": true,
	"istio-system":    true,
}

// validatePreviewGroup performs structural validation on a PreviewGroup.
func validatePreviewGroup(pg *PreviewGroup) field.ErrorList {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	// Validate routing
	routingPath := specPath.Child("routing")
	if pg.Spec.Routing.HeaderValue == "" {
		allErrs = append(allErrs, field.Required(routingPath.Child("headerValue"), "routing header value is required"))
	}

	// Validate group-level clusterRef
	allErrs = append(allErrs, validateClusterTargetRef(pg.Spec.ClusterRef, "", specPath.Child("clusterRef"))...)

	// Validate services
	servicesPath := specPath.Child("services")
	if len(pg.Spec.Services) == 0 {
		allErrs = append(allErrs, field.Required(servicesPath, "at least one service is required"))
	}

	serviceNames := make(map[string]bool)
	for i, svc := range pg.Spec.Services {
		svcPath := servicesPath.Index(i)
		allErrs = append(allErrs, validatePreviewGroupService(pg, svc, svcPath, serviceNames)...)
	}

	return allErrs
}

// validatePreviewGroupService validates a single service spec within a PreviewGroup.
func validatePreviewGroupService(pg *PreviewGroup, svc PreviewGroupServiceSpec, path *field.Path, seen map[string]bool) field.ErrorList {
	var errs field.ErrorList

	// Name is required
	if svc.Name == "" {
		errs = append(errs, field.Required(path.Child("name"), "service name is required"))
	}

	// Duplicate service names
	if seen[svc.Name] {
		errs = append(errs, field.Duplicate(path.Child("name"), svc.Name))
	}
	seen[svc.Name] = true

	// Mode-specific validation
	switch svc.Mode {
	case ServiceModeImage, "":
		if svc.Image == "" {
			errs = append(errs, field.Required(path.Child("image"), "image is required when mode is \"image\""))
		}
		if svc.Endpoint != "" {
			errs = append(errs, field.Invalid(path.Child("endpoint"), svc.Endpoint, "endpoint is only valid when mode is \"local\""))
		}
	case ServiceModeLocal:
		if svc.Endpoint != "" {
			if err := validateEndpoint(svc.Endpoint); err != nil {
				errs = append(errs, field.Invalid(path.Child("endpoint"), svc.Endpoint, err.Error()))
			}
		}
		if svc.Image != "" {
			errs = append(errs, field.Invalid(path.Child("image"), svc.Image, "image is not used when mode is \"local\""))
		}
	case ServiceModeBaseline:
		if svc.Image != "" {
			errs = append(errs, field.Invalid(path.Child("image"), svc.Image, "image is not used when mode is \"baseline\""))
		}
		if svc.Endpoint != "" {
			errs = append(errs, field.Invalid(path.Child("endpoint"), svc.Endpoint, "endpoint is not used when mode is \"baseline\""))
		}
	}

	// Blocked namespaces
	if svc.Namespace != "" && blockedNamespaces[svc.Namespace] {
		errs = append(errs, field.Forbidden(path.Child("namespace"),
			fmt.Sprintf("namespace %q is blocked for preview deployments", svc.Namespace)))
	}

	// PathPrefix must start with /
	if svc.PathPrefix != "" && !strings.HasPrefix(svc.PathPrefix, "/") {
		errs = append(errs, field.Invalid(path.Child("pathPrefix"), svc.PathPrefix, "must start with \"/\""))
	}

	targetNS := svc.Namespace
	if targetNS == "" {
		targetNS = "default"
	}
	if svc.ClusterRef != nil {
		errs = append(errs, validateClusterTargetRef(svc.ClusterRef, targetNS, path.Child("clusterRef"))...)
	} else if svc.Mode != ServiceModeBaseline && pg != nil && pg.Spec.ClusterRef != nil && pg.Spec.ClusterRef.KubeconfigSecretRef != nil {
		secNS := strings.TrimSpace(pg.Spec.ClusterRef.KubeconfigSecretRef.Namespace)
		if secNS != "" && secNS != targetNS {
			errs = append(errs, field.Forbidden(
				path.Child("clusterRef", "kubeconfigSecretRef", "namespace"),
				"cross-namespace SecretRef is not allowed",
			))
		}
	}

	return errs
}

// validateEndpoint checks that an endpoint is a valid host:port.
func validateEndpoint(endpoint string) error {
	host, portStr, err := net.SplitHostPort(endpoint)
	if err != nil {
		if net.ParseIP(endpoint) != nil {
			return fmt.Errorf("endpoint must include a port (e.g. %s:8080)", endpoint)
		}
		return fmt.Errorf("must be host:port (e.g. 100.64.23.42:8080): %v", err)
	}
	if host == "" {
		return fmt.Errorf("host cannot be empty")
	}
	if portStr == "" {
		return fmt.Errorf("port cannot be empty")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("port must be numeric, got %q", portStr)
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535, got %d", port)
	}
	return nil
}

// previewGroupGVR is used for error formatting.
var _ = schema.GroupResource{Group: "divergedev.com", Resource: "previewgroups"}
var _ = apierrors.StatusError{}
