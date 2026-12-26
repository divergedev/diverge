package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pb "github.com/divergedev/diverge/api/gen/diverge/v1alpha1"
	"github.com/divergedev/diverge/api/gen/diverge/v1alpha1/divergev1alpha1connect"
	"github.com/divergedev/diverge/api/v1alpha1"

	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/multicluster"
	"github.com/divergedev/diverge/internal/previewgroup"
	"github.com/divergedev/diverge/internal/server/auth"
	"github.com/divergedev/diverge/internal/server/streaming"
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/retry"
)

type EnvironmentService struct {
	client                  client.Client
	k8sClient               kubernetes.Interface
	clusterClients          multicluster.Resolver
	informerMgr             *streaming.InformerManager
	logStreamer             *streaming.LogStreamer
	limiter                 *StreamLimiter
	logger                  *slog.Logger
	auditLogger             *AuditLogger
	allowedCRDVerbs         CRDVerbPolicy
	maxEnvironmentTTL       time.Duration
	streamKeepaliveInterval time.Duration
	wakeTracker             *wakeCooldownTracker
	wakeTrackerOnce         sync.Once
}

func (s *EnvironmentService) getWakeTracker() *wakeCooldownTracker {
	s.wakeTrackerOnce.Do(func() {
		if s.wakeTracker == nil {
			s.wakeTracker = newWakeCooldownTracker(defaultWakeCooldown, defaultWakeMaxEntries, nil)
		}
	})
	return s.wakeTracker
}

func validateClusterRefNamespace(env *v1alpha1.Environment, expectedNamespace string) error {
	if env == nil || env.Spec.Deploy.ClusterRef == nil || env.Spec.Deploy.ClusterRef.KubeconfigSecretRef == nil {
		return nil
	}
	secNS := strings.TrimSpace(env.Spec.Deploy.ClusterRef.KubeconfigSecretRef.Namespace)
	if secNS != "" && secNS != expectedNamespace {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("cross-namespace kubeconfigSecretRef %q is forbidden; secret must reside in %q", secNS, expectedNamespace))
	}
	return nil
}

func NewEnvironmentService(c client.Client, k8s kubernetes.Interface, informerMgr *streaming.InformerManager, logStreamer *streaming.LogStreamer, limiter *StreamLimiter, logger *slog.Logger, audit *AuditLogger) divergev1alpha1connect.EnvironmentServiceHandler {
	return &EnvironmentService{
		client:      c,
		k8sClient:   k8s,
		informerMgr: informerMgr,
		logStreamer: logStreamer,
		limiter:     limiter,
		logger:      logger,
		auditLogger: audit,
	}
}

func (s *EnvironmentService) CreateEnvironment(ctx context.Context, req *connect.Request[pb.CreateEnvironmentRequest]) (*connect.Response[pb.CreateEnvironmentResponse], error) {
	msg := req.Msg
	if msg.Environment == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("environment is required"))
	}

	namespace := msg.Namespace
	if namespace == "" {
		namespace = "default"
	}
	if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
		return nil, err
	}

	// Validate namespace match
	if msg.Environment.Name != "" {
		if err := ValidateDNS1123Label(msg.Environment.Name, "name"); err != nil {
			return nil, err
		}
	}
	if msg.Environment.Namespace != "" {
		if err := ValidateNamespaceMatch(namespace, msg.Environment.Namespace); err != nil {
			return nil, err
		}
	}

	// RBAC check
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "create", namespace, "environments"); err != nil {
		return nil, err
	}
	if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "create", namespace, "environments"); err != nil {
		return nil, err
	}

	realCrd, err := ProtoEnvToCRD(msg.Environment)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal server error"))
	}

	realCrd.Namespace = namespace
	if err := validateClusterRefNamespace(realCrd, namespace); err != nil {
		return nil, err
	}

	if err := s.client.Create(ctx, realCrd); err != nil {
		return nil, SanitizeK8sError(s.logger, err)
	}

	s.auditLogger.LogMutation(ctx, "resource.created", "environment", realCrd.Name, realCrd.Namespace)

	domBack, err := CRDEnvToProto(realCrd)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal server error"))
	}
	return connect.NewResponse(&pb.CreateEnvironmentResponse{
		Environment: domBack,
	}), nil
}

func (s *EnvironmentService) GetEnvironment(ctx context.Context, req *connect.Request[pb.GetEnvironmentRequest]) (*connect.Response[pb.GetEnvironmentResponse], error) {
	if err := ValidateDNS1123Label(req.Msg.Name, "name"); err != nil {
		return nil, err
	}
	if err := ValidateDNS1123Label(req.Msg.Namespace, "namespace"); err != nil {
		return nil, err
	}

	// RBAC check
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "get", req.Msg.Namespace, "environments"); err != nil {
		return nil, err
	}
	if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "get", req.Msg.Namespace, "environments"); err != nil {
		return nil, err
	}

	var crd v1alpha1.Environment
	if err := s.client.Get(ctx, client.ObjectKey{Name: req.Msg.Name, Namespace: req.Msg.Namespace}, &crd); err != nil {
		return nil, SanitizeK8sError(s.logger, err)
	}
	dom, err := CRDEnvToProto(&crd)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal server error"))
	}
	return connect.NewResponse(&pb.GetEnvironmentResponse{
		Environment: dom,
	}), nil
}

func (s *EnvironmentService) ListEnvironments(ctx context.Context, req *connect.Request[pb.ListEnvironmentsRequest]) (*connect.Response[pb.ListEnvironmentsResponse], error) {
	namespace := req.Msg.Namespace
	if namespace != "" {
		if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
			return nil, err
		}
	}

	const maxPageTokenLen = 4096
	const maxLabelSelectorLen = 1024

	if len(req.Msg.PageToken) > maxPageTokenLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("page_token exceeds maximum length of %d", maxPageTokenLen))
	}
	if len(req.Msg.LabelSelector) > maxLabelSelectorLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("label_selector exceeds maximum length of %d", maxLabelSelectorLen))
	}

	// NOTE: page_token is tied to the original query's label_selector and resource_version.
	// Changing label_selector between pages will result in an error.
	// Tokens may expire if the underlying data changes significantly.

	// RBAC check
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "list", namespace, "environments"); err != nil {
		return nil, err
	}
	if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "list", namespace, "environments"); err != nil {
		return nil, err
	}

	var list v1alpha1.EnvironmentList
	opts := []client.ListOption{}
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}

	pageSize := req.Msg.PageSize
	if pageSize <= 0 {
		pageSize = 100
	} else if pageSize > 1000 {
		pageSize = 1000
	}
	opts = append(opts, client.Limit(pageSize))

	if req.Msg.PageToken != "" {
		opts = append(opts, client.Continue(req.Msg.PageToken))
	}

	if req.Msg.LabelSelector != "" {
		selector, err := labels.Parse(req.Msg.LabelSelector)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid label_selector: %w", err))
		}
		opts = append(opts, client.MatchingLabelsSelector{Selector: selector})
	}

	if err := s.client.List(ctx, &list, opts...); err != nil {
		return nil, SanitizeK8sError(s.logger, err)
	}

	var pbs []*pb.Environment
	for i := range list.Items {
		dom, err := CRDEnvToProto(&list.Items[i])
		if err != nil {
			s.logger.Warn("mapper error", "resource", list.Items[i].Name, "error", err)
			continue
		}
		if dom != nil {
			pbs = append(pbs, dom)
		}
	}

	return connect.NewResponse(&pb.ListEnvironmentsResponse{
		Environments:  pbs,
		NextPageToken: list.Continue,
	}), nil
}

func (s *EnvironmentService) UpdateEnvironment(ctx context.Context, req *connect.Request[pb.UpdateEnvironmentRequest]) (*connect.Response[pb.UpdateEnvironmentResponse], error) {
	msg := req.Msg
	if msg.Environment == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("environment is required"))
	}

	if msg.Environment.ResourceVersion == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("resource_version is required; fetch the current resource first and include its resource_version to prevent concurrent modification"))
	}

	// Validate name
	if msg.Environment.Name != "" {
		if err := ValidateDNS1123Label(msg.Environment.Name, "name"); err != nil {
			return nil, err
		}
	}

	namespace := msg.Environment.Namespace
	if namespace == "" {
		namespace = "default"
	}
	if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
		return nil, err
	}

	// RBAC check
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "update", namespace, "environments"); err != nil {
		return nil, err
	}
	if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "update", namespace, "environments"); err != nil {
		return nil, err
	}

	var existingCrd v1alpha1.Environment
	if err := s.client.Get(ctx, client.ObjectKey{Name: msg.Environment.Name, Namespace: namespace}, &existingCrd); err != nil {
		return nil, SanitizeK8sError(s.logger, err)
	}

	if msg.Environment.ResourceVersion != "" {
		existingCrd.ResourceVersion = msg.Environment.ResourceVersion
	}

	newCrd, err := ProtoEnvToCRD(msg.Environment)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal server error"))
	}

	wasHibernated := existingCrd.Annotations[metrics.AnnotationHibernated] == "true"
	priorHibAt := existingCrd.Annotations[metrics.AnnotationHibernatedAt]
	priorHibSec := existingCrd.Annotations[metrics.AnnotationHibernatedSeconds]
	priorClusterRef := existingCrd.Spec.Deploy.ClusterRef.DeepCopy()

	// NOTE: FieldMask currently supports top-level paths only (spec, labels, annotations).
	// Nested paths like "spec.source" are not supported and will be rejected.
	// Full sub-field updates require replacing the entire parent (e.g., path="spec").
	annotationsUpdated := false
	if msg.UpdateMask != nil && len(msg.UpdateMask.Paths) > 0 {
		allowedPaths := map[string]bool{
			"spec":                    true,
			"spec.features":           true,
			"spec.features.overrides": true,
			"labels":                  true,
			"annotations":             true,
		}
		for _, path := range msg.UpdateMask.Paths {
			if !allowedPaths[path] {
				return nil, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("unsupported field mask path: %q; allowed paths are: spec, spec.features, spec.features.overrides, labels, annotations", path))
			}
		}

		for _, path := range msg.UpdateMask.Paths {
			switch path {
			case "spec":
				existingCrd.Spec = newCrd.Spec
			case "spec.features":
				existingCrd.Spec.Features = newCrd.Spec.Features
			case "spec.features.overrides":
				if existingCrd.Spec.Features == nil {
					existingCrd.Spec.Features = &v1alpha1.FeatureSpec{}
				}
				if newCrd.Spec.Features != nil {
					existingCrd.Spec.Features.Overrides = newCrd.Spec.Features.Overrides
				} else {
					existingCrd.Spec.Features.Overrides = nil
				}
			case "labels":
				existingCrd.Labels = newCrd.Labels
			case "annotations":
				existingCrd.Annotations = newCrd.Annotations
				annotationsUpdated = true
			}
		}
	} else {
		existingCrd.Spec = newCrd.Spec
		existingCrd.Labels = newCrd.Labels
		existingCrd.Annotations = newCrd.Annotations
		annotationsUpdated = true
	}

	if annotationsUpdated {
		nowUTC := time.Now().UTC()
		isNowHibernated := existingCrd.Annotations[metrics.AnnotationHibernated] == "true"
		if priorHibSec != "" && (existingCrd.Annotations == nil || existingCrd.Annotations[metrics.AnnotationHibernatedSeconds] == "") {
			if existingCrd.Annotations == nil {
				existingCrd.Annotations = make(map[string]string)
			}
			existingCrd.Annotations[metrics.AnnotationHibernatedSeconds] = priorHibSec
		}
		switch {
		case !wasHibernated && isNowHibernated:
			existingCrd.Annotations = metrics.RecordEnvironmentHibernated(existingCrd.Annotations, nowUTC)
		case wasHibernated && !isNowHibernated:
			if priorHibAt != "" {
				if existingCrd.Annotations == nil {
					existingCrd.Annotations = make(map[string]string)
				}
				if existingCrd.Annotations[metrics.AnnotationHibernatedAt] == "" {
					existingCrd.Annotations[metrics.AnnotationHibernatedAt] = priorHibAt
				}
			}
			existingCrd.Annotations = metrics.RecordEnvironmentWake(existingCrd.Annotations, nowUTC)
		case wasHibernated && isNowHibernated && priorHibAt != "" && existingCrd.Annotations[metrics.AnnotationHibernatedAt] == "":
			existingCrd.Annotations[metrics.AnnotationHibernatedAt] = priorHibAt
		}
	}

	if err := validateClusterRefNamespace(&existingCrd, existingCrd.Namespace); err != nil {
		return nil, err
	}
	if strings.TrimSpace(existingCrd.Status.TargetCluster) != "" &&
		!v1alpha1.EqualClusterTargetRef(priorClusterRef, existingCrd.Spec.Deploy.ClusterRef, existingCrd.Namespace) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("spec.deploy.cluster_ref is immutable once target_cluster (%q) has been assigned; recreate the environment to move clusters", existingCrd.Status.TargetCluster))
	}

	if err := s.client.Update(ctx, &existingCrd); err != nil {
		return nil, SanitizeK8sError(s.logger, err)
	}

	if msg.UpdateMask != nil && len(msg.UpdateMask.Paths) > 0 {
		s.logger.Info("partial update applied", "resource", "environment", "name", existingCrd.Name, "paths", msg.UpdateMask.Paths)
	}

	s.auditLogger.LogMutation(ctx, "resource.updated", "environment", existingCrd.Name, existingCrd.Namespace)

	domBack, err := CRDEnvToProto(&existingCrd)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal server error"))
	}
	if domBack == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal server error"))
	}
	return connect.NewResponse(&pb.UpdateEnvironmentResponse{
		Environment: domBack,
	}), nil
}

func (s *EnvironmentService) DeleteEnvironment(ctx context.Context, req *connect.Request[pb.DeleteEnvironmentRequest]) (*connect.Response[pb.DeleteEnvironmentResponse], error) {
	if err := ValidateDNS1123Label(req.Msg.Name, "name"); err != nil {
		return nil, err
	}
	if err := ValidateDNS1123Label(req.Msg.Namespace, "namespace"); err != nil {
		return nil, err
	}

	// RBAC check
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "delete", req.Msg.Namespace, "environments"); err != nil {
		return nil, err
	}
	if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "delete", req.Msg.Namespace, "environments"); err != nil {
		return nil, err
	}

	var crd v1alpha1.Environment
	crd.Name = req.Msg.Name
	crd.Namespace = req.Msg.Namespace
	var delOpts []client.DeleteOption
	if policy, ok := mcpMutationPolicyFromContext(ctx); ok {
		if err := s.client.Get(ctx, client.ObjectKey{Name: req.Msg.Name, Namespace: req.Msg.Namespace}, &crd); err != nil {
			return nil, SanitizeK8sError(s.logger, err)
		}
		if policy.expectedUID != "" && crd.UID != policy.expectedUID {
			return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("environment %q was replaced concurrently; refresh and retry", crd.Name))
		}
		if !isCallerOwner(policy.expectedOwnerUsername, policy.expectedCallerHash, "", crd.Annotations, crd.Labels) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("permission denied: caller does not own this resource"))
		}
		if crd.UID != "" || crd.ResourceVersion != "" {
			precond := &metav1.Preconditions{}
			if crd.UID != "" {
				uid := crd.UID
				precond.UID = &uid
			}
			if crd.ResourceVersion != "" {
				rv := crd.ResourceVersion
				precond.ResourceVersion = &rv
			}
			delOpts = append(delOpts, &client.DeleteOptions{Preconditions: precond})
		}
	}
	if err := s.client.Delete(ctx, &crd, delOpts...); err != nil {
		return nil, SanitizeK8sError(s.logger, err)
	}

	s.auditLogger.LogMutation(ctx, "resource.deleted", "environment", req.Msg.Name, req.Msg.Namespace)

	return connect.NewResponse(&pb.DeleteEnvironmentResponse{}), nil
}

func (s *EnvironmentService) ExtendTTL(ctx context.Context, req *connect.Request[pb.ExtendTTLRequest]) (*connect.Response[pb.ExtendTTLResponse], error) {
	if err := ValidateDNS1123Label(req.Msg.Name, "name"); err != nil {
		return nil, err
	}
	if err := ValidateDNS1123Label(req.Msg.Namespace, "namespace"); err != nil {
		return nil, err
	}

	// RBAC check
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "update", req.Msg.Namespace, "environments"); err != nil {
		return nil, err
	}
	if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "update", req.Msg.Namespace, "environments"); err != nil {
		return nil, err
	}

	if req.Msg.ExtendBy == nil || req.Msg.ExtendBy.AsDuration() <= 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("extend_by must be a positive duration"))
	}

	extendBy := req.Msg.ExtendBy.AsDuration()
	if extendBy > 168*time.Hour { // 7 days
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("extend_by cannot exceed 7 days"))
	}

	var envProto *pb.Environment

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var env v1alpha1.Environment
		if err := s.client.Get(ctx, client.ObjectKey{Name: req.Msg.Name, Namespace: req.Msg.Namespace}, &env); err != nil {
			return SanitizeK8sError(s.logger, err)
		}

		policy, hasMCPPolicy := mcpMutationPolicyFromContext(ctx)
		if hasMCPPolicy {
			if policy.expectedUID != "" && env.UID != policy.expectedUID {
				return connect.NewError(connect.CodeAborted, fmt.Errorf("environment %q was replaced concurrently; refresh and retry", env.Name))
			}
			if !isCallerOwner(policy.expectedOwnerUsername, policy.expectedCallerHash, "", env.Annotations, env.Labels) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied: caller does not own this resource"))
			}
		}

		if env.DeletionTimestamp != nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("environment is being deleted"))
		}

		if env.Spec.Lifecycle.TTL == nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("environment has no TTL configured"))
		}

		// Compute new expiry and new TTL
		now := time.Now()

		var expiresAt time.Time
		if env.Status.ExpiresAt != nil {
			expiresAt = env.Status.ExpiresAt.Time
		}
		if expiresAt.Before(now) {
			expiresAt = now
		}

		var createdAt time.Time
		if env.Status.CreatedAt != nil {
			createdAt = env.Status.CreatedAt.Time
		} else {
			createdAt = env.CreationTimestamp.Time
		}

		anchor := previewgroup.EffectiveTTLAnchor(env.Status.CreatedAt, env.Annotations)
		if anchor.IsZero() {
			anchor = createdAt
		}

		newExpiry := expiresAt.Add(extendBy)
		if s.maxEnvironmentTTL > 0 && newExpiry.After(createdAt.Add(s.maxEnvironmentTTL)) {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("requested extension exceeds max environment lifetime (%s)", s.maxEnvironmentTTL))
		}
		newTTL := newExpiry.Sub(anchor)
		if hasMCPPolicy && policy.maxTTLFromAnchor > 0 && (newTTL > policy.maxTTLFromAnchor || newExpiry.Sub(now) > policy.maxTTLFromAnchor) {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("requested extension exceeds maximum MCP TTL ceiling (%s from creation)", policy.maxTTLFromAnchor))
		}

		env.Spec.Lifecycle.TTL = &metav1.Duration{Duration: newTTL}

		if err := s.client.Update(ctx, &env); err != nil {
			return err
		}

		// Convert to proto
		converted, err := CRDEnvToProto(&env)
		if err != nil {
			return err
		}
		envProto = converted
		return nil
	})

	if err != nil {
		return nil, err
	}

	s.auditLogger.LogMutation(ctx, "resource.ttl_extended", "environment", req.Msg.Name, req.Msg.Namespace)

	return connect.NewResponse(&pb.ExtendTTLResponse{
		Environment: envProto,
	}), nil
}

func (s *EnvironmentService) WakeEnvironment(ctx context.Context, req *connect.Request[pb.WakeEnvironmentRequest]) (*connect.Response[pb.WakeEnvironmentResponse], error) {
	if err := ValidateDNS1123Label(req.Msg.Name, "name"); err != nil {
		return nil, err
	}
	if err := ValidateDNS1123Label(req.Msg.Namespace, "namespace"); err != nil {
		return nil, err
	}

	// RBAC check matching ExtendTTL
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "update", req.Msg.Namespace, "environments"); err != nil {
		return nil, err
	}
	if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "update", req.Msg.Namespace, "environments"); err != nil {
		return nil, err
	}

	tracker := s.getWakeTracker()
	var (
		envProto     *pb.Environment
		status       string
		deduplicated bool
		woke         bool
	)

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deduplicated = false
		woke = false

		var env v1alpha1.Environment
		if err := s.client.Get(ctx, client.ObjectKey{Name: req.Msg.Name, Namespace: req.Msg.Namespace}, &env); err != nil {
			return SanitizeK8sError(s.logger, err)
		}

		policy, hasMCPPolicy := mcpMutationPolicyFromContext(ctx)
		if hasMCPPolicy {
			if policy.expectedUID != "" && env.UID != policy.expectedUID {
				return connect.NewError(connect.CodeAborted, fmt.Errorf("environment %q was replaced concurrently; refresh and retry", env.Name))
			}
			if !isCallerOwner(policy.expectedOwnerUsername, policy.expectedCallerHash, "", env.Annotations, env.Labels) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied: caller does not own this resource"))
			}
		}

		if env.DeletionTimestamp != nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("environment is being deleted"))
		}

		if strings.TrimSpace(env.Annotations[previewgroup.AnnotationAttachedPreviewGroup]) != "" {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("environment is attached to a PreviewGroup and cannot be woken standalone"))
		}

		if env.Annotations[metrics.AnnotationHibernated] != "true" {
			converted, err := CRDEnvToProto(&env)
			if err != nil {
				return err
			}
			envProto = converted
			status = "awake"
			return nil
		}

		now := tracker.now()
		key := wakeKey{
			namespace:    env.Namespace,
			name:         env.Name,
			uid:          string(env.UID),
			hibernatedAt: strings.TrimSpace(env.Annotations[metrics.AnnotationHibernatedAt]),
		}
		switch tracker.reserve(key, now) {
		case wakeDeduplicated:
			converted, err := CRDEnvToProto(&env)
			if err != nil {
				return err
			}
			envProto = converted
			status = "waking"
			deduplicated = true
			return nil
		case wakeAtCapacity:
			return connect.NewError(connect.CodeResourceExhausted, errors.New("wake cooldown tracker at capacity, please retry"))
		}

		delete(env.Annotations, metrics.AnnotationHibernated)
		if env.Annotations == nil {
			env.Annotations = make(map[string]string)
		}
		env.Annotations[metrics.AnnotationLastTrafficAt] = now.Format(time.RFC3339)
		env.Annotations = metrics.RecordEnvironmentWake(env.Annotations, now)

		if err := s.client.Update(ctx, &env); err != nil {
			tracker.release(key, now)
			return err
		}

		converted, err := CRDEnvToProto(&env)
		if err != nil {
			return err
		}
		envProto = converted
		status = "waking"
		woke = true
		return nil
	})

	if err != nil {
		return nil, err
	}

	if woke && s.auditLogger != nil {
		s.auditLogger.LogMutation(ctx, "resource.woken", "environment", req.Msg.Name, req.Msg.Namespace)
	}

	return connect.NewResponse(&pb.WakeEnvironmentResponse{
		Environment:  envProto,
		Status:       status,
		Deduplicated: deduplicated,
	}), nil
}

func (s *EnvironmentService) WatchEnvironments(ctx context.Context, req *connect.Request[pb.WatchEnvironmentsRequest], stream *connect.ServerStream[pb.WatchEnvironmentsResponse]) error {
	if s.informerMgr == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("informer manager is not configured"))
	}

	release, err := s.limiter.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()

	namespace := req.Msg.Namespace
	if namespace != "" {
		if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
			return err
		}
	}

	// RBAC check — required even for cluster-wide watches
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "watch", namespace, "environments"); err != nil {
		return err
	}
	if namespace != "" {
		if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "watch", namespace, "environments"); err != nil {
			return err
		}
	} else {
		// Cluster-wide watch: check watch permission at cluster scope (empty namespace)
		if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "watch", "", "environments"); err != nil {
			return err
		}
	}

	// Subscribe FIRST to prevent race condition (Subscribe → List → deduplicate)
	sub, err := s.informerMgr.EnvBroadcaster.Subscribe(ctx)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, errors.New("server is shutting down"))
	}
	defer s.informerMgr.EnvBroadcaster.Unsubscribe(sub.ID())

	// List current state
	var list v1alpha1.EnvironmentList
	opts := []client.ListOption{}
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := s.client.List(ctx, &list, opts...); err != nil {
		return SanitizeK8sError(s.logger, err)
	}

	// Track resource versions sent during initial List for deduplication
	sentRVs := make(map[string]struct{}, len(list.Items))

	// Send current state as ADDED
	for i := range list.Items {
		crd := &list.Items[i]
		dom, err := CRDEnvToProto(crd)
		if err != nil {
			s.logger.Warn("mapper error", "resource", crd.Name, "error", err)
			continue
		}
		if dom != nil {
			sentRVs[crd.Namespace+"/"+crd.Name+"@"+crd.ResourceVersion] = struct{}{}
			if err := stream.Send(&pb.WatchEnvironmentsResponse{
				Type:            pb.WatchEventType_WATCH_EVENT_TYPE_ADDED,
				Environment:     dom,
				ResourceVersion: crd.ResourceVersion,
			}); err != nil {
				return err
			}
		}
	}

	keepaliveCh, stopKeepalive := newKeepaliveTicker(s.streamKeepaliveInterval)
	defer stopKeepalive()

	// Stream deltas, deduplicating events already covered by the List
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-keepaliveCh:
			if err := stream.Send(&pb.WatchEnvironmentsResponse{}); err != nil {
				return err
			}
		case event, ok := <-sub.Events():
			if !ok {
				if s.informerMgr.EnvBroadcaster.IsClosed() {
					return connect.NewError(connect.CodeUnavailable, errors.New("server shutting down"))
				}
				return connect.NewError(connect.CodeResourceExhausted, errors.New("event buffer overflow, please reconnect"))
			}

			// Deduplicate: skip events already sent during the initial List
			if event.Object != nil && event.Version != "" {
				key := event.Object.Namespace + "/" + event.Object.Name + "@" + event.Version
				if _, sent := sentRVs[key]; sent {
					continue
				}
			}

			if namespace != "" && event.Object.Namespace != namespace {
				continue
			}

			dom, err := CRDEnvToProto(event.Object)
			if err != nil {
				s.logger.Warn("mapper error", "resource", event.Object.Name, "error", err)
				continue
			}
			if dom == nil {
				continue
			}

			var eventType pb.WatchEventType
			switch event.Type {
			case "ADDED":
				eventType = pb.WatchEventType_WATCH_EVENT_TYPE_ADDED
			case "MODIFIED":
				eventType = pb.WatchEventType_WATCH_EVENT_TYPE_MODIFIED
			case "DELETED":
				eventType = pb.WatchEventType_WATCH_EVENT_TYPE_DELETED
			default:
				eventType = pb.WatchEventType_WATCH_EVENT_TYPE_UNSPECIFIED
			}

			if err := stream.Send(&pb.WatchEnvironmentsResponse{
				Type:            eventType,
				Environment:     dom,
				ResourceVersion: event.Version,
			}); err != nil {
				return err
			}
		}
	}
}

type logMessage struct {
	pod       string
	container string
	content   string
	timestamp *timestamppb.Timestamp
}

func (s *EnvironmentService) StreamLogs(ctx context.Context, req *connect.Request[pb.StreamLogsRequest], stream *connect.ServerStream[pb.StreamLogsResponse]) error {
	if s.logStreamer == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("log streamer is not configured"))
	}

	release, err := s.limiter.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()

	msg := req.Msg
	if msg.EnvironmentName == "" || msg.Namespace == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("environment name and namespace are required"))
	}
	if err := ValidateDNS1123Label(msg.Namespace, "namespace"); err != nil {
		return err
	}
	if err := ValidateDNS1123Label(msg.EnvironmentName, "environment_name"); err != nil {
		return err
	}

	// RBAC: check environment read AND pods/log access
	if err := EnforceCRDVerb(ctx, s.auditLogger, s.allowedCRDVerbs, "get", msg.Namespace, "environments"); err != nil {
		return err
	}
	if err := AuthorizeAction(ctx, s.k8sClient, s.auditLogger, "get", msg.Namespace, "environments"); err != nil {
		return err
	}
	if err := AuthorizePodLogs(ctx, s.k8sClient, s.auditLogger, msg.Namespace); err != nil {
		return err
	}

	labels := map[string]string{}
	if msg.HookType != "" {
		if err := ValidateDNS1123Label(msg.HookType, "hook_type"); err != nil {
			return err
		}
		// Hook pods use divergedev.com/ labels (set by hook_runner.go)
		labels["divergedev.com/environment"] = msg.EnvironmentName
		labels["divergedev.com/hook-type"] = msg.HookType
	} else {
		// Service pods use divergedev.com/ labels (set by deployer)
		labels["divergedev.com/environment"] = msg.EnvironmentName
	}
	podClient := s.client
	podNamespace := msg.Namespace
	authzK8sClient := s.k8sClient
	activeLogStreamer := s.logStreamer
	isRemoteTarget := false

	var envCRD v1alpha1.Environment
	// Hook Jobs run on the hub in msg.Namespace (except PreviewGroup postdeploy Jobs on remote children).
	// Apply PreviewNamespace() and spoke cluster lookup only where the target pods actually run.
	if getErr := s.client.Get(ctx, client.ObjectKey{Name: msg.EnvironmentName, Namespace: msg.Namespace}, &envCRD); getErr == nil {
		if msg.HookType == "" {
			podNamespace = envCRD.WorkloadNamespace()
			if envCRD.Spec.ServiceConfig != nil && envCRD.Spec.ServiceConfig.CloneBaseline {
				labels[v1alpha1.LabelEnvironmentNamespace] = envCRD.Namespace
			}
		}
		if (msg.HookType == "" || msg.HookType == "postdeploy") && multicluster.IsRemoteEnv(&envCRD) {
			if msg.HookType == "postdeploy" && envCRD.Spec.Deploy.Namespace == "create" {
				podNamespace = envCRD.PreviewNamespace()
			}
			resolver := s.clusterClients
			if resolver == nil && s.client != nil {
				resolver = multicluster.NewManager(s.client, s.k8sClient, nil, s.client.Scheme())
			}
			if resolver == nil {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("multi-cluster resolver is not configured"))
			}
			target, resolveErr := resolver.Resolve(ctx, &envCRD)
			if resolveErr != nil {
				if ve, ok := multicluster.IsValidationError(resolveErr); ok {
					return connect.NewError(connect.CodeInvalidArgument, errors.New(ve.Message))
				}
				return SanitizeK8sError(s.logger, resolveErr)
			}
			isRemoteTarget = target.IsRemote
			podClient = target.Client
			authzK8sClient = target.Clientset
			streamCS := target.Clientset
			if msg.Follow && target.StreamingClientset != nil {
				streamCS = target.StreamingClientset
			} else if msg.Follow && target.RESTConfig != nil {
				streamCfg := rest.CopyConfig(target.RESTConfig)
				streamCfg.Timeout = 0
				if scs, scErr := kubernetes.NewForConfig(streamCfg); scErr == nil {
					streamCS = scs
				} else {
					return SanitizeK8sError(s.logger, scErr)
				}
			}
			if streamCS != nil {
				activeLogStreamer = streaming.NewLogStreamer(streamCS)
			}
		}
	} else if getErr != nil && !apierrors.IsNotFound(getErr) {
		return SanitizeK8sError(s.logger, getErr)
	}

	if isRemoteTarget {
		if user, ok := auth.UserInfoFromContext(ctx); ok && isMacaroonUser(user) {
			if s.auditLogger != nil {
				s.auditLogger.LogAuthz(ctx, "authz.denied", user, "get", "pods/log", podNamespace)
			}
			return connect.NewError(connect.CodePermissionDenied, errors.New("capability tokens cannot stream pod logs from remote target clusters"))
		}
	}
	if podNamespace != msg.Namespace || isRemoteTarget {
		if authzK8sClient == nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("target cluster kubernetes clientset is not configured"))
		}
		if err := AuthorizePodLogs(ctx, authzK8sClient, s.auditLogger, podNamespace); err != nil {
			return err
		}
	}

	opts := []client.ListOption{
		client.InNamespace(podNamespace),
		client.MatchingLabels(labels),
	}
	var podList corev1.PodList
	if err := podClient.List(ctx, &podList, opts...); err != nil {
		return SanitizeK8sError(s.logger, err)
	}

	var targetPods []corev1.Pod
	for _, pod := range podList.Items {
		if msg.HookType == "" && msg.ServiceName != "" {
			svcName := pod.Labels["app.kubernetes.io/name"]
			if svcName == "" {
				svcName = pod.Labels["divergedev.com/service"]
			}
			if svcName == "" && envCRD.Spec.ServiceConfig != nil && envCRD.Spec.ServiceConfig.CloneBaseline {
				svcName = envCRD.Spec.ServiceConfig.ServiceName
			}
			if svcName != "" && svcName != msg.ServiceName {
				continue
			}
		}
		targetPods = append(targetPods, pod)
	}

	if len(targetPods) == 0 {
		return connect.NewError(connect.CodeNotFound, errors.New("no pods found for environment and service"))
	}

	// Cap at MaxStreamLogsPods to prevent goroutine bomb
	if len(targetPods) > MaxStreamLogsPods {
		s.logger.Warn("pod count exceeds StreamLogs limit",
			"requested", len(targetPods),
			"limit", MaxStreamLogsPods,
			"environment", msg.EnvironmentName,
			"namespace", msg.Namespace,
		)
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("too many pods (%d), limit is %d; narrow your request using service_name", len(targetPods), MaxStreamLogsPods))
	}

	logCh := make(chan logMessage, 256) // Bounded buffer with backpressure
	errCh := make(chan error, len(targetPods))

	var wg sync.WaitGroup

	// Child context: cancelled on any exit path to unblock all worker goroutines.
	streamCtx, streamCancel := context.WithCancel(ctx)
	// LIFO defer order: streamCancel+wg.Wait runs BEFORE semaphore release (L463).
	defer func() {
		streamCancel()
		wg.Wait()
	}()

	for _, pod := range targetPods {
		wg.Add(1)
		go func(p corev1.Pod) {
			defer wg.Done()

			containerName := msg.Container

			var since *time.Time
			if msg.SinceTime != nil {
				t := msg.SinceTime.AsTime()
				since = &t
			}

			logsStream, err := activeLogStreamer.StreamPodLogs(streamCtx, p.Namespace, p.Name, containerName, msg.Follow, msg.TailLines, since)
			if err != nil {
				select {
				case errCh <- fmt.Errorf("failed to open stream for pod %s: %w", p.Name, err):
				default:
				}
				return
			}
			defer func() {
				_ = logsStream.Close()
			}()

			// Use 64KB initial buffer, allow up to 1MB for long log lines
			scanner := bufio.NewScanner(logsStream)
			buf := make([]byte, 64*1024)
			scanner.Buffer(buf, 1024*1024)

			for scanner.Scan() {
				line := scanner.Text()

				var ts *timestamppb.Timestamp
				content := line
				if msg.Timestamps {
					timestamp, rest, found := strings.Cut(line, " ")
					if found {
						if parsedTime, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
							ts = timestamppb.New(parsedTime)
							content = rest
						}
					}
				}

				select {
				case <-streamCtx.Done():
					return
				case logCh <- logMessage{
					pod:       p.Name,
					container: containerName,
					content:   content,
					timestamp: ts,
				}:
				}
			}
			if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
				select {
				case errCh <- fmt.Errorf("log scan error: %w", err):
				default:
				}
			}
		}(pod)
	}

	go func() {
		wg.Wait()
		close(logCh)
	}()

	keepaliveCh, stopKeepalive := newKeepaliveTicker(s.streamKeepaliveInterval)
	defer stopKeepalive()

	// Send logs to stream
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-keepaliveCh:
			if err := stream.Send(&pb.StreamLogsResponse{}); err != nil {
				return err
			}
		case err := <-errCh:
			return SanitizeK8sError(s.logger, err)
		case msg, ok := <-logCh:
			if !ok {
				// All streams completed
				return nil
			}

			resp := &pb.StreamLogsResponse{
				PodName:       msg.pod,
				ContainerName: msg.container,
				Content:       msg.content,
				Timestamp:     msg.timestamp,
				ServiceName:   req.Msg.ServiceName,
			}

			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	}
}
