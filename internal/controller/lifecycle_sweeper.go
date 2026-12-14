package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/events"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/notifier"
	"github.com/divergedev/diverge/internal/previewgroup"
)

const (
	defaultSweepInterval      = 15 * time.Minute
	defaultSCMMaxReqPerSweep  = 30
	notFoundConfirmationCount = 2
)

// LifecycleSweeper is a leader-elected background runnable that serves as:
//   - a backstop for Clocks 2, 3, and 4 (TTL/MaxLifetime, DeleteAfterHibernated, FailedTTL)
//   - Clock 5: polling upstream GitLab/GitHub PR/MR states to reap orphaned Environments and PreviewGroups
//   - stuck-terminating and hibernated-duration gauge publisher
type LifecycleSweeper struct {
	Client                 client.Client
	Recorder               *events.Recorder
	ChangeChecker          notifier.SCMChangeChecker
	Interval               time.Duration
	EnvLifecycle           EnvironmentLifecycleConfig
	PGLifecycle            PreviewGroupLifecycleConfig
	SCMMaxRequestsPerSweep int
	Now                    func() time.Time

	mu             sync.Mutex
	notFoundCounts map[string]int
}

// NeedLeaderElection ensures only the active controller leader runs sweeps.
func (s *LifecycleSweeper) NeedLeaderElection() bool {
	return true
}

// Start runs periodic lifecycle sweeps until ctx is cancelled.
func (s *LifecycleSweeper) Start(ctx context.Context) error {
	interval := s.Interval
	if interval <= 0 {
		interval = defaultSweepInterval
	}

	logger := log.FromContext(ctx).WithName("lifecycle-sweeper")
	logger.Info("Starting periodic lifecycle sweeper", "interval", interval)

	// Run an initial sweep promptly so restarts recover missed timers quickly.
	if err := s.SweepOnce(ctx); err != nil {
		logger.Error(err, "initial lifecycle sweep failed")
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.SweepOnce(ctx); err != nil {
				logger.Error(err, "periodic lifecycle sweep failed")
			}
		}
	}
}

func (s *LifecycleSweeper) currentTime() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func scmKey(provider, project string, mr int) string {
	return fmt.Sprintf("%s|%s|%d", strings.ToLower(strings.TrimSpace(provider)), strings.TrimSpace(project), mr)
}

func isKnownRemoteSCM(provider, project string, mr int) bool {
	if mr <= 0 || strings.TrimSpace(project) == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gitlab", "github":
		return true
	default:
		return false
	}
}

// SweepOnce executes one full sweep across Environments and PreviewGroups.
func (s *LifecycleSweeper) SweepOnce(ctx context.Context) error {
	if s == nil || s.Client == nil {
		return nil
	}
	now := s.currentTime()
	logger := log.FromContext(ctx).WithName("lifecycle-sweeper")

	maxReqs := s.SCMMaxRequestsPerSweep
	if maxReqs <= 0 {
		maxReqs = defaultSCMMaxReqPerSweep
	}
	reqsUsed := 0
	sweepCache := make(map[string]notifier.ChangeState)

	checkSCM := func(provider, project string, mr int) (bool, string) {
		if s.ChangeChecker == nil || !isKnownRemoteSCM(provider, project, mr) {
			return false, ""
		}
		key := scmKey(provider, project, mr)
		state, cached := sweepCache[key]
		if !cached {
			if reqsUsed >= maxReqs {
				return false, ""
			}
			reqsUsed++
			qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			st, err := s.ChangeChecker.CheckChangeState(qCtx, provider, project, mr)
			cancel()
			if err != nil {
				logger.V(1).Info("SCM change state check failed (failing open)", "provider", provider, "project", project, "mr", mr, "error", err)
				sweepCache[key] = notifier.ChangeStateUnknown
				return false, ""
			}
			state = st
			sweepCache[key] = st
		}

		s.mu.Lock()
		if s.notFoundCounts == nil {
			s.notFoundCounts = make(map[string]int)
		}
		switch state {
		case notifier.ChangeStateMerged, notifier.ChangeStateClosed:
			delete(s.notFoundCounts, key)
			s.mu.Unlock()
			return true, "scm_" + string(state)
		case notifier.ChangeStateNotFound:
			s.notFoundCounts[key]++
			count := s.notFoundCounts[key]
			if count >= notFoundConfirmationCount {
				delete(s.notFoundCounts, key)
				s.mu.Unlock()
				return true, "scm_not_found"
			}
			s.mu.Unlock()
			return false, ""
		case notifier.ChangeStateOpen:
			delete(s.notFoundCounts, key)
			s.mu.Unlock()
			return false, ""
		default:
			s.mu.Unlock()
			return false, ""
		}
	}

	// 1. Sweep Environments
	var envList divergeiov1alpha1.EnvironmentList
	if err := s.Client.List(ctx, &envList); err != nil {
		return fmt.Errorf("sweep list environments: %w", err)
	}
	for i := range envList.Items {
		env := &envList.Items[i]
		if !env.DeletionTimestamp.IsZero() {
			termSec := now.Sub(env.DeletionTimestamp.Time).Seconds()
			if termSec < 0 {
				termSec = 0
			}
			metrics.EnvironmentTerminatingSeconds.WithLabelValues(env.Name, env.Namespace).Set(termSec)
			continue
		}
		if env.Annotations[metrics.AnnotationHibernated] == "true" {
			hibStart := time.Time{}
			if env.Status.HibernatedAt != nil && !env.Status.HibernatedAt.IsZero() {
				hibStart = env.Status.HibernatedAt.Time
			} else if raw := strings.TrimSpace(env.Annotations[metrics.AnnotationHibernatedAt]); raw != "" {
				if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
					hibStart = parsed
				}
			}
			if !hibStart.IsZero() && now.After(hibStart) {
				metrics.EnvironmentHibernatedSeconds.WithLabelValues(env.Name, env.Namespace).Set(now.Sub(hibStart).Seconds())
			}
		}

		if isPreviewGroupChildEnvironment(env) {
			continue
		}

		reapReason := s.backstopEnvironmentReason(env, now)
		if reapReason == "" {
			if shouldReap, reason := checkSCM(env.Spec.Source.Provider, env.Spec.Source.Project, env.Spec.Source.MR); shouldReap {
				reapReason = reason
				_, _ = previewgroup.DetachMemberByPR(ctx, s.Client, env.Spec.Source.Provider, env.Spec.Source.Project, env.Spec.Source.MR, env.Namespace+"/"+env.Name)
			}
		}
		if reapReason != "" {
			if err := s.Client.Delete(ctx, env); err != nil && !apierrors.IsNotFound(err) {
				logger.Error(err, "failed to delete environment during sweep", "environment", env.Name, "namespace", env.Namespace, "reason", reapReason)
				continue
			}
			metrics.SweeperReapedTotal.WithLabelValues(reapReason).Inc()
			if s.Recorder != nil {
				s.Recorder.Event(env, "Normal", "SweeperReaped", fmt.Sprintf("Reaped by lifecycle sweeper (%s)", reapReason))
			}
		}
	}

	// 2. Sweep PreviewGroups
	var pgList divergeiov1alpha1.PreviewGroupList
	if err := s.Client.List(ctx, &pgList); err != nil {
		return fmt.Errorf("sweep list previewgroups: %w", err)
	}
	for i := range pgList.Items {
		pg := &pgList.Items[i]
		if !pg.DeletionTimestamp.IsZero() {
			continue
		}

		reapReason := s.backstopPreviewGroupReason(pg, now)
		if reapReason != "" {
			if err := s.Client.Delete(ctx, pg); err != nil && !apierrors.IsNotFound(err) {
				logger.Error(err, "failed to delete previewgroup during sweep", "previewgroup", pg.Name, "reason", reapReason)
				continue
			}
			metrics.SweeperReapedTotal.WithLabelValues(reapReason).Inc()
			continue
		}

		// Clock 5 for composed members and/or primary PreviewGroup PR/MR source
		members := previewgroup.ParseMembers(pg)
		for _, m := range members {
			if shouldDetach, reason := checkSCM(m.Provider, m.Project, m.MR); shouldDetach {
				envRef := ""
				if m.EnvironmentNamespace != "" && m.EnvironmentName != "" {
					envRef = m.EnvironmentNamespace + "/" + m.EnvironmentName
				}
				results, err := previewgroup.DetachMemberByPR(ctx, s.Client, m.Provider, m.Project, m.MR, envRef)
				if err != nil {
					logger.Error(err, "failed to detach closed/merged member from PreviewGroup", "previewgroup", pg.Name, "provider", m.Provider, "project", m.Project, "mr", m.MR)
					continue
				}
				for _, res := range results {
					if len(res.RemovedServices) > 0 || res.DeletedGroup {
						metrics.SweeperReapedTotal.WithLabelValues(reason).Inc()
					}
				}
			}
		}

		// Refresh check: if group had no composed members and uses a direct PR/MR source, check it directly.
		if len(members) == 0 && isKnownRemoteSCM(pg.Spec.Source.Provider, pg.Spec.Source.Project, pg.Spec.Source.MR) {
			if shouldReap, reason := checkSCM(pg.Spec.Source.Provider, pg.Spec.Source.Project, pg.Spec.Source.MR); shouldReap {
				if err := s.Client.Delete(ctx, pg); err != nil && !apierrors.IsNotFound(err) {
					logger.Error(err, "failed to delete orphaned PreviewGroup during sweep", "previewgroup", pg.Name, "reason", reason)
					continue
				}
				metrics.SweeperReapedTotal.WithLabelValues(reason).Inc()
			}
		}
	}

	return nil
}

func (s *LifecycleSweeper) backstopEnvironmentReason(env *divergeiov1alpha1.Environment, now time.Time) string {
	// Clock 3: ExpiresAt / MaxExpiresAt / DefaultTTL / MaxLifetime
	if env.Status.ExpiresAt != nil && !env.Status.ExpiresAt.IsZero() && now.After(env.Status.ExpiresAt.Time) {
		return "ttl_expired"
	}
	if env.Status.MaxExpiresAt != nil && !env.Status.MaxExpiresAt.IsZero() && now.After(env.Status.MaxExpiresAt.Time) {
		return "max_lifetime_expired"
	}
	if env.Status.CreatedAt != nil && !env.Status.CreatedAt.IsZero() {
		if s.EnvLifecycle.MaxLifetime > 0 && now.After(env.Status.CreatedAt.Add(s.EnvLifecycle.MaxLifetime)) {
			return "max_lifetime_expired"
		}
		if s.EnvLifecycle.DefaultTTL > 0 && env.Spec.Lifecycle.TTL == nil {
			anchor := previewgroup.EffectiveTTLAnchor(env.Status.CreatedAt, env.Annotations)
			if now.After(anchor.Add(s.EnvLifecycle.DefaultTTL)) {
				return "ttl_expired"
			}
		}
	}

	// Clock 2: DeleteAfterHibernated
	if env.Annotations[metrics.AnnotationHibernated] == "true" && s.EnvLifecycle.DeleteAfterHibernated > 0 {
		hibStart := time.Time{}
		if env.Status.HibernatedAt != nil && !env.Status.HibernatedAt.IsZero() {
			hibStart = env.Status.HibernatedAt.Time
		} else if raw := strings.TrimSpace(env.Annotations[metrics.AnnotationHibernatedAt]); raw != "" {
			if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
				hibStart = parsed
			}
		}
		if !hibStart.IsZero() && !now.Before(hibStart.Add(s.EnvLifecycle.DeleteAfterHibernated)) {
			return "hibernated_expired"
		}
	}

	// Clock 4: FailedTTL
	if env.Status.Phase == divergeiov1alpha1.PhaseFailed && s.EnvLifecycle.FailedTTL > 0 {
		anchor := failedEnvironmentAnchor(env)
		if !anchor.IsZero() && now.Sub(anchor) >= s.EnvLifecycle.FailedTTL {
			return "failed_expired"
		}
	}
	return ""
}

func (s *LifecycleSweeper) backstopPreviewGroupReason(pg *divergeiov1alpha1.PreviewGroup, now time.Time) string {
	if pg.Status.ExpiresAt != nil && !pg.Status.ExpiresAt.IsZero() && now.After(pg.Status.ExpiresAt.Time) {
		return "ttl_expired"
	}
	if pg.Status.MaxExpiresAt != nil && !pg.Status.MaxExpiresAt.IsZero() && now.After(pg.Status.MaxExpiresAt.Time) {
		return "max_lifetime_expired"
	}
	if pg.Status.CreatedAt != nil && !pg.Status.CreatedAt.IsZero() {
		if s.PGLifecycle.MaxLifetime > 0 && now.After(pg.Status.CreatedAt.Add(s.PGLifecycle.MaxLifetime)) {
			return "max_lifetime_expired"
		}
		if pg.Status.LeaseRenewedAt == nil && isLocalPreviewGroup(pg) && s.PGLifecycle.UnstartedLocalLeaseTTL > 0 {
			if now.After(pg.Status.CreatedAt.Add(s.PGLifecycle.UnstartedLocalLeaseTTL)) {
				return "unstarted_local_lease_expired"
			}
		}
	}
	if pg.Status.Phase == divergeiov1alpha1.PreviewGroupPhaseFailed && s.PGLifecycle.FailedTTL > 0 {
		anchor := pg.Status.CreatedAt
		if pg.Status.PhaseChangedAt != nil && !pg.Status.PhaseChangedAt.IsZero() {
			anchor = pg.Status.PhaseChangedAt
		}
		if anchor != nil && !anchor.IsZero() && now.Sub(anchor.Time) >= s.PGLifecycle.FailedTTL {
			return "failed_expired"
		}
	}
	return ""
}
