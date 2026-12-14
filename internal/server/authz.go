package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"

	"connectrpc.com/connect"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/server/auth"
)

// CRDVerbPolicy restricts which Kubernetes CRD verbs the server may execute.
// A nil or empty map allows all standard verbs.
type CRDVerbPolicy map[string]bool

var validCRDVerbs = map[string]bool{
	"get":    true,
	"list":   true,
	"watch":  true,
	"create": true,
	"update": true,
	"patch":  true,
	"delete": true,
}

// ParseAllowedCRDVerbs parses a comma-separated list of Kubernetes CRD verbs.
// An empty input returns nil (meaning all standard verbs are permitted).
func ParseAllowedCRDVerbs(csv string) (CRDVerbPolicy, error) {
	if strings.TrimSpace(csv) == "" {
		return nil, nil
	}
	policy := make(CRDVerbPolicy)
	for _, raw := range strings.Split(csv, ",") {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		if !validCRDVerbs[v] {
			return nil, fmt.Errorf("invalid CRD verb %q (must be one of get,list,watch,create,update,patch,delete)", v)
		}
		policy[v] = true
	}
	if len(policy) == 0 {
		return nil, nil
	}
	return policy, nil
}

// Allow reports whether verb is permitted by the policy (empty policy allows all).
func (p CRDVerbPolicy) Allow(verb string) bool {
	if len(p) == 0 {
		return true
	}
	return p[strings.ToLower(strings.TrimSpace(verb))]
}

// EnforceCRDVerb returns a Connect PermissionDenied error if verb is disabled by policy.
func EnforceCRDVerb(ctx context.Context, auditLogger *AuditLogger, policy CRDVerbPolicy, verb, namespace, resource string) error {
	if policy.Allow(verb) {
		return nil
	}
	if user, ok := auth.UserInfoFromContext(ctx); ok && auditLogger != nil {
		auditLogger.LogAuthz(ctx, "authz.denied", user, verb, resource, namespace)
	}
	return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("CRD verb %q is disabled on this server", verb))
}

// MaxStreamLogsPods is the maximum number of pod log streams per StreamLogs request.
const MaxStreamLogsPods = 5

// dns1123LabelRegex validates DNS-1123 label names (used for K8s names/namespaces).
var dns1123LabelRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9\-]{0,61}[a-z0-9])?$`)

// ValidateDNS1123Label checks that a string is a valid DNS-1123 label.
func ValidateDNS1123Label(value, field string) error {
	if value == "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s is required", field))
	}
	if len(value) > 63 {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s exceeds maximum length of 63 characters", field))
	}
	if !dns1123LabelRegex.MatchString(value) {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s must be a valid DNS label (lowercase alphanumeric and hyphens)", field))
	}
	return nil
}

// isMacaroonUser reports whether the authenticated UserInfo originated from a Macaroon capability token.
func isMacaroonUser(user *auth.UserInfo) bool {
	if user == nil {
		return false
	}
	if user.AuthType == "macaroon" {
		return true
	}
	vals := user.Extra[auth.ExtraKeyAuthType]
	return len(vals) > 0 && vals[0] == "macaroon"
}

// candidateToolsForAction maps a Kubernetes RBAC verb and resource to the MCP tool names
// that authorize the action under a Macaroon capability token's allowed_tools caveat.
func candidateToolsForAction(verb, resource string) []string {
	switch resource {
	case "environments":
		switch verb {
		case "get":
			return []string{"diverge_get_environment", "diverge_wait_for_ready", "diverge_fetch_errors", "diverge_list_hook_jobs", "diverge_doctor", "diverge_join_preview_group"}
		case "list", "watch":
			return []string{"diverge_list_environments", "diverge_watch_environments"}
		case "cost-summary":
			return []string{"diverge_get_cost_summary"}
		case "create":
			return []string{"diverge_create_environment"}
		case "update":
			return []string{"diverge_update_environment", "diverge_extend_ttl"}
		case "retry-hook":
			return []string{"diverge_retry_hook"}
		case "delete":
			return []string{"diverge_delete_environment"}
		}
	case "jobs":
		switch verb {
		case "get", "list", "watch":
			return []string{"diverge_list_hook_jobs", "diverge_fetch_errors"}
		case "retry-hook":
			return []string{"diverge_retry_hook"}
		}
	case "previewgroups":
		switch verb {
		case "get":
			return []string{"diverge_get_preview_group", "diverge_join_preview_group", "diverge_leave_preview_group"}
		case "list", "watch":
			return []string{"diverge_list_preview_groups", "diverge_watch_preview_groups"}
		case "create":
			return []string{"diverge_create_preview_group", "diverge_join_preview_group"}
		case "update":
			return []string{"diverge_update_preview_group", "diverge_join_preview_group", "diverge_leave_preview_group"}
		case "delete":
			return []string{"diverge_delete_preview_group", "diverge_leave_preview_group"}
		}
	case "agenttasks":
		switch verb {
		case "get":
			return []string{"diverge_get_task", "diverge_stream_task_logs"}
		case "list", "watch":
			return []string{"diverge_list_tasks"}
		case "create":
			return []string{"diverge_create_task"}
		case "update":
			return []string{"diverge_pause_task", "diverge_resume_task", "diverge_guide_task"}
		case "delete":
			return []string{"diverge_delete_task"}
		}
	case "tunnels":
		if verb == "list" {
			return []string{"diverge_list_tunnels"}
		}
	case "pods/log":
		return []string{"diverge_stream_logs", "diverge_stream_task_logs", "diverge_fetch_errors", "diverge_get_task", "diverge_get_environment"}
	}
	singular := strings.TrimSuffix(resource, "s")
	return []string{
		fmt.Sprintf("diverge_%s_%s", verb, singular),
		fmt.Sprintf("diverge_%s_%s", verb, resource),
	}
}

// authorizeMacaroon enforces namespace binding, AgentTask lifecycle restrictions, and allowed_tools
// glob matching for requests authenticated with a Macaroon capability token.
func authorizeMacaroon(ctx context.Context, auditLogger *AuditLogger, user *auth.UserInfo, verb, namespace, resource, denialMsg string) error {
	boundNS := ""
	if nsVals := user.Extra[auth.ExtraKeyNamespace]; len(nsVals) > 0 {
		boundNS = nsVals[0]
	}
	// Task capability tokens must never manage AgentTask lifecycle, list other tasks, or modify budgets.
	if resource == "agenttasks" && verb != "get" {
		if auditLogger != nil {
			auditLogger.LogAuthz(ctx, "authz.denied", user, verb, resource, namespace)
		}
		return connect.NewError(connect.CodePermissionDenied, errors.New(denialMsg))
	}
	// Macaroon capability tokens are strictly namespace-bound; cluster-wide or cross-namespace access is denied.
	if boundNS == "" || namespace == "" || namespace != boundNS {
		if auditLogger != nil {
			auditLogger.LogAuthz(ctx, "authz.denied", user, verb, resource, namespace)
		}
		return connect.NewError(connect.CodePermissionDenied, errors.New(denialMsg))
	}

	allowedPatterns := user.Extra[auth.ExtraKeyAllowedTools]
	candidates := candidateToolsForAction(verb, resource)
	allowed := false
	for _, pattern := range allowedPatterns {
		for _, candidate := range candidates {
			if matched, err := filepath.Match(pattern, candidate); err == nil && matched {
				allowed = true
				break
			}
		}
		if allowed {
			break
		}
	}
	if !allowed {
		if auditLogger != nil {
			auditLogger.LogAuthz(ctx, "authz.denied", user, verb, resource, namespace)
		}
		return connect.NewError(connect.CodePermissionDenied, errors.New(denialMsg))
	}
	return nil
}

// AuthorizeTaskObjectAccess ensures that when a request is authenticated with a task-bound
// Macaroon capability token, it can only access the specific AgentTask named in ExtraKeyTaskID.
func AuthorizeTaskObjectAccess(ctx context.Context, auditLogger *AuditLogger, verb, namespace, taskName string) error {
	user, ok := auth.UserInfoFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	if !isMacaroonUser(user) {
		return nil
	}
	boundTask := ""
	if taskVals := user.Extra[auth.ExtraKeyTaskID]; len(taskVals) > 0 {
		boundTask = taskVals[0]
	}
	if boundTask == "" || taskName == "" || boundTask != taskName {
		if auditLogger != nil {
			auditLogger.LogAuthz(ctx, "authz.denied", user, verb, "agenttasks", namespace)
		}
		return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied"))
	}
	return nil
}

// checkSAR performs a SubjectAccessReview for the given user and resource attributes.
// This is the shared helper used by both AuthorizeAction and AuthorizePodLogs.
func probeSAR(ctx context.Context, k8sClient kubernetes.Interface, auditLogger *AuditLogger, user *auth.UserInfo, attrs *authorizationv1.ResourceAttributes) (bool, error) {
	if user != nil && (user.AuthType == "oidc" || user.AuthType == "session") {
		reserved := auth.IsReservedOIDCPrincipal(user.Username)
		if !reserved {
			for _, g := range user.Groups {
				if auth.IsReservedOIDCPrincipal(g) {
					reserved = true
					break
				}
			}
		}
		if reserved {
			return false, nil
		}
	}
	if k8sClient == nil {
		return false, connect.NewError(connect.CodeInternal, errors.New("authorization backend unavailable"))
	}

	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               user.Username,
			UID:                user.UID,
			Groups:             user.Groups,
			Extra:              user.Extra,
			ResourceAttributes: attrs,
		},
	}

	result, err := k8sClient.AuthorizationV1().SubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
	if err != nil {
		resource := attrs.Resource
		if attrs.Subresource != "" {
			resource = resource + "/" + attrs.Subresource
		}
		if auditLogger != nil {
			auditLogger.LogAuthz(ctx, "authz.error", user, attrs.Verb, resource, attrs.Namespace)
		}
		return false, connect.NewError(connect.CodeInternal, errors.New("authorization check failed"))
	}

	return result.Status.Allowed, nil
}

func checkSAR(ctx context.Context, k8sClient kubernetes.Interface, auditLogger *AuditLogger, user *auth.UserInfo, attrs *authorizationv1.ResourceAttributes, denialMsg string) error {
	allowed, err := probeSAR(ctx, k8sClient, auditLogger, user, attrs)
	if err != nil {
		return err
	}
	if !allowed {
		resource := attrs.Resource
		if attrs.Subresource != "" {
			resource = resource + "/" + attrs.Subresource
		}
		if auditLogger != nil {
			auditLogger.LogAuthz(ctx, "authz.denied", user, attrs.Verb, resource, attrs.Namespace)
		}
		return connect.NewError(connect.CodePermissionDenied, errors.New(denialMsg))
	}

	return nil
}

// AuthorizeTunnelAction checks Kubernetes SubjectAccessReview for divergedev.com/tunnels
// in the given namespace. When legacyEnvFallback is true and the tunnels check is denied,
// it falls back to legacy divergedev.com/environments RBAC permissions with a deprecation warning.
func AuthorizeTunnelAction(ctx context.Context, k8sClient kubernetes.Interface, auditLogger *AuditLogger, logger *slog.Logger, verb, namespace string, legacyEnvFallback bool) error {
	user, ok := auth.UserInfoFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	if isMacaroonUser(user) {
		if verb == "list" {
			if err := authorizeMacaroon(ctx, auditLogger, user, "list", namespace, "tunnels", "permission denied"); err == nil {
				return nil
			}
			if legacyEnvFallback {
				return authorizeMacaroon(ctx, auditLogger, user, "list", namespace, "environments", "permission denied")
			}
			return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied"))
		}
		if auditLogger != nil {
			auditLogger.LogAuthz(ctx, "authz.denied", user, verb, "tunnels", namespace)
		}
		return connect.NewError(connect.CodePermissionDenied, errors.New("capability tokens cannot perform tunnel operations"))
	}

	tunnelAttrs := &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      verb,
		Group:     v1alpha1.GroupVersion.Group,
		Resource:  "tunnels",
	}
	allowed, err := probeSAR(ctx, k8sClient, auditLogger, user, tunnelAttrs)
	if err != nil {
		return err
	}
	if allowed {
		return nil
	}

	if legacyEnvFallback {
		var legacyAllowed bool
		if verb == "delete" {
			updOK, updErr := probeSAR(ctx, k8sClient, auditLogger, user, &authorizationv1.ResourceAttributes{
				Namespace: namespace,
				Verb:      "update",
				Group:     v1alpha1.GroupVersion.Group,
				Resource:  "environments",
			})
			if updErr != nil {
				return updErr
			}
			if updOK {
				delOK, delErr := probeSAR(ctx, k8sClient, auditLogger, user, &authorizationv1.ResourceAttributes{
					Namespace: namespace,
					Verb:      "delete",
					Group:     v1alpha1.GroupVersion.Group,
					Resource:  "environments",
				})
				if delErr != nil {
					return delErr
				}
				legacyAllowed = delOK
			}
		} else {
			envOK, envErr := probeSAR(ctx, k8sClient, auditLogger, user, &authorizationv1.ResourceAttributes{
				Namespace: namespace,
				Verb:      verb,
				Group:     v1alpha1.GroupVersion.Group,
				Resource:  "environments",
			})
			if envErr != nil {
				return envErr
			}
			legacyAllowed = envOK
		}
		if legacyAllowed {
			if logger != nil {
				logger.Warn("DEPRECATED: tunnel authorized via legacy divergedev.com/environments RBAC; grant divergedev.com/tunnels instead",
					"user", user.Username, "verb", verb, "namespace", namespace)
			}
			return nil
		}
	}

	if auditLogger != nil {
		auditLogger.LogAuthz(ctx, "authz.denied", user, verb, "tunnels", namespace)
	}
	return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied"))
}

// AuthorizeAction performs a Kubernetes SubjectAccessReview for the authenticated
// user against a Diverge resource. The user's identity is extracted from the
// request context (set by the auth middleware).
func AuthorizeAction(ctx context.Context, k8sClient kubernetes.Interface, auditLogger *AuditLogger, verb, namespace, resource string) error {
	user, ok := auth.UserInfoFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	if isMacaroonUser(user) {
		return authorizeMacaroon(ctx, auditLogger, user, verb, namespace, resource, "permission denied")
	}

	return checkSAR(ctx, k8sClient, auditLogger, user, &authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      verb,
		Group:     v1alpha1.GroupVersion.Group,
		Resource:  resource,
	}, "permission denied")
}

// AuthorizePreviewGroupServiceNamespace verifies that the caller is authorized to operate on a service
// namespace referenced by a cluster-scoped PreviewGroup.
//   - Macaroon tokens must be bound to svcNamespace and carry the matching previewgroups tool capability.
//   - Kubernetes RBAC / OIDC principals are checked via SubjectAccessReview for environments in svcNamespace
//     whenever svcNamespace differs from alreadyCheckedPrimaryNS.
func AuthorizePreviewGroupServiceNamespace(
	ctx context.Context,
	k8sClient kubernetes.Interface,
	auditLogger *AuditLogger,
	verb, svcNamespace, _ string,
) error {
	effNS := strings.TrimSpace(svcNamespace)
	if effNS == "" {
		effNS = "default"
	}
	user, ok := auth.UserInfoFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	if isMacaroonUser(user) {
		if err := authorizeMacaroon(ctx, auditLogger, user, verb, effNS, "previewgroups", fmt.Sprintf("permission denied for service namespace %s", effNS)); err != nil {
			return err
		}
		return nil
	}
	return checkSAR(ctx, k8sClient, auditLogger, user, &authorizationv1.ResourceAttributes{
		Namespace: effNS,
		Verb:      verb,
		Group:     v1alpha1.GroupVersion.Group,
		Resource:  "environments",
	}, fmt.Sprintf("permission denied for service namespace %s", effNS))
}

// AuthorizeCostSummary checks authorization for reading cost and usage analytics.
// Macaroon capability tokens must explicitly carry the diverge_get_cost_summary tool capability
// in their bound namespace (without granting list/watch access to Environment resources);
// Kubernetes RBAC principals require environments/list permission.
func AuthorizeCostSummary(ctx context.Context, k8sClient kubernetes.Interface, auditLogger *AuditLogger, namespace string) error {
	user, ok := auth.UserInfoFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	if isMacaroonUser(user) {
		return authorizeMacaroon(ctx, auditLogger, user, "cost-summary", namespace, "environments", "permission denied")
	}
	return AuthorizeAction(ctx, k8sClient, auditLogger, "list", namespace, "environments")
}

// AuthorizeRetryHook checks authorization for retrying a hook Job. For Macaroon capability tokens,
// it checks specifically for the diverge_retry_hook tool capability in the bound namespace; for
// Kubernetes RBAC principals, it requires both jobs/create and environments/update permissions.
func AuthorizeRetryHook(ctx context.Context, k8sClient kubernetes.Interface, auditLogger *AuditLogger, namespace string) error {
	user, ok := auth.UserInfoFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	if isMacaroonUser(user) {
		return authorizeMacaroon(ctx, auditLogger, user, "retry-hook", namespace, "environments", "permission denied")
	}
	if err := AuthorizeAction(ctx, k8sClient, auditLogger, "create", namespace, "jobs"); err != nil {
		return err
	}
	return AuthorizeAction(ctx, k8sClient, auditLogger, "update", namespace, "environments")
}

// AuthorizePodLogs performs a SubjectAccessReview for pods/log access.
// StreamLogs requires both environment read AND pod log read permissions.
func AuthorizePodLogs(ctx context.Context, k8sClient kubernetes.Interface, auditLogger *AuditLogger, namespace string) error {
	user, ok := auth.UserInfoFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	if isMacaroonUser(user) {
		return authorizeMacaroon(ctx, auditLogger, user, "get", namespace, "pods/log", "permission denied: requires get access to pods/log")
	}

	return checkSAR(ctx, k8sClient, auditLogger, user, &authorizationv1.ResourceAttributes{
		Namespace:   namespace,
		Verb:        "get",
		Group:       "",
		Resource:    "pods",
		Subresource: "log",
	}, "permission denied: requires get access to pods/log")
}

// ValidateNamespaceMatch ensures that the namespace in the request wrapper
// matches the namespace in the resource, preventing RBAC bypass where a user
// authorized for namespace "foo" creates a resource in namespace "bar".
// Both requestNS and resourceNS must be non-empty for comparison.
// Callers must ensure requestNS is defaulted before calling this function.
func ValidateNamespaceMatch(requestNS, resourceNS string) error {
	if requestNS == "" {
		return connect.NewError(connect.CodeInvalidArgument,
			errors.New("request namespace is required"))
	}
	if resourceNS != "" && resourceNS != requestNS {
		return connect.NewError(connect.CodeInvalidArgument,
			errors.New("namespace mismatch: request namespace does not match resource namespace"))
	}
	return nil
}
