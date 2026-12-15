package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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

	// AnnotationExpiryWarnedFor records the UTC RFC3339 deadline already warned about on an Environment.
	AnnotationExpiryWarnedFor = "divergedev.com/expiry-warned-for"
)

// LifecycleSweeper is a leader-elected background runnable that serves as:
//   - a backstop for Clocks 2, 3, and 4 (TTL/MaxLifetime, DeleteAfterHibernated, FailedTTL)
//   - Clock 5: polling upstream GitLab/GitHub PR/MR states to reap orphaned Environments and PreviewGroups
//   - pre-expiry MR/PR warning comments and stuck-terminating / hibernated-duration gauges
type LifecycleSweeper struct {
	Client                 client.Client
	Recorder               *events.Recorder
	ChangeChecker          notifier.SCMChangeChecker
	CommentPoster          notifier.SCMCommentPoster
	Interval               time.Duration
	ExpiryWarningWindow    time.Duration
	EnvLifecycle           EnvironmentLifecycleConfig
	PGLifecycle            PreviewGroupLifecycleConfig
	SCMMaxRequestsPerSweep int
	Now                    func() time.Time

	mu             sync.Mutex
	notFoundCounts map[string]int
	lastCheckedAt  map[string]time.Time
}

type scmTarget struct {
	key      string
	provider string
	project  string
	mr       int
}

type scmSweepDecision struct {
	shouldReap bool
	reason     string
}

type expiryWarningCandidate struct {
	env      *divergeiov1alpha1.Environment
	deadline time.Time
	reason   string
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

func cleanupOnMergeEnabled(pg *divergeiov1alpha1.PreviewGroup) bool {
	if pg == nil || pg.Spec.Lifecycle == nil {
		return true
	}
	return pg.Spec.Lifecycle.CleanupOnMerge
}

func effectiveCreatedTime(createdAt *metav1.Time, creationTS metav1.Time) *metav1.Time {
	if createdAt != nil && !createdAt.IsZero() {
		return createdAt
	}
	if !creationTS.IsZero() {
		return &creationTS
	}
	return nil
}

func objectDeletePreconditions(uid types.UID, rv string) []client.DeleteOption {
	if uid == "" && rv == "" {
		return nil
	}
	precond := &metav1.Preconditions{}
	if uid != "" {
		u := uid
		precond.UID = &u
	}
	if rv != "" {
		r := rv
		precond.ResourceVersion = &r
	}
	return []client.DeleteOption{&client.DeleteOptions{Preconditions: precond}}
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

	var envList divergeiov1alpha1.EnvironmentList
	if err := s.Client.List(ctx, &envList); err != nil {
		return fmt.Errorf("sweep list environments: %w", err)
	}
	var pgList divergeiov1alpha1.PreviewGroupList
	if err := s.Client.List(ctx, &pgList); err != nil {
		return fmt.Errorf("sweep list previewgroups: %w", err)
	}
	syncActiveEnvironmentsMetric(ctx, s.Client)
	syncActivePreviewGroupsMetric(ctx, s.Client)

	envBackstopReasons := make([]string, len(envList.Items))
	pgBackstopReasons := make([]string, len(pgList.Items))
	candidateMap := make(map[string]scmTarget)
	warningEligibleCount := 0

	addCandidate := func(provider, project string, mr int) {
		if s.ChangeChecker == nil || !isKnownRemoteSCM(provider, project, mr) {
			return
		}
		k := scmKey(provider, project, mr)
		if _, exists := candidateMap[k]; !exists {
			candidateMap[k] = scmTarget{key: k, provider: provider, project: project, mr: mr}
		}
	}

	// Pass 1: publish gauges, compute backstop reasons, and collect candidate SCM keys across both kinds.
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
		reason := s.backstopEnvironmentReason(env, now)
		envBackstopReasons[i] = reason
		if reason == "" {
			addCandidate(env.Spec.Source.Provider, env.Spec.Source.Project, env.Spec.Source.MR)
			if _, ok := s.warningCandidate(env, now); ok {
				warningEligibleCount++
			}
		}
	}

	pgMembers := make([][]previewgroup.MemberRecord, len(pgList.Items))
	for i := range pgList.Items {
		pg := &pgList.Items[i]
		if !pg.DeletionTimestamp.IsZero() {
			continue
		}
		reason := s.backstopPreviewGroupReason(pg, now)
		pgBackstopReasons[i] = reason
		if reason != "" {
			continue
		}
		members := previewgroup.ParseMembers(pg)
		pgMembers[i] = members
		for _, m := range members {
			addCandidate(m.Provider, m.Project, m.MR)
		}
		if len(members) == 0 && cleanupOnMergeEnabled(pg) {
			addCandidate(pg.Spec.Source.Provider, pg.Spec.Source.Project, pg.Spec.Source.MR)
		}
	}

	// Pass 2: rotate SCM checks fairly across sweeps using oldest lastCheckedAt first,
	// querying and updating 404 confirmation state at most once per unique key per sweep.
	// Share the per-cycle SCM request budget with pre-expiry warnings so neither starves.
	budgetRemaining := maxReqs
	warnReserve := 0
	if warningEligibleCount > 0 && len(candidateMap) > 0 {
		warnReserve = warningEligibleCount * 2
		half := maxReqs / 2
		if half < 2 && maxReqs >= 2 {
			half = 2
		}
		if warnReserve > half {
			warnReserve = half
		}
		if warnReserve > maxReqs {
			warnReserve = maxReqs
		}
	}

	scmDecisions := make(map[string]scmSweepDecision, len(candidateMap))
	if len(candidateMap) > 0 && s.ChangeChecker != nil {
		candidates := make([]scmTarget, 0, len(candidateMap))
		for _, target := range candidateMap {
			candidates = append(candidates, target)
		}

		s.mu.Lock()
		lastCheckedSnapshot := make(map[string]time.Time, len(candidates))
		for _, c := range candidates {
			lastCheckedSnapshot[c.key] = s.lastCheckedAt[c.key]
		}
		s.mu.Unlock()

		sort.Slice(candidates, func(i, j int) bool {
			ti := lastCheckedSnapshot[candidates[i].key]
			tj := lastCheckedSnapshot[candidates[j].key]
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return candidates[i].key < candidates[j].key
		})

		checkBudget := maxReqs - warnReserve
		limit := len(candidates)
		if limit > checkBudget {
			limit = checkBudget
		}
		for _, target := range candidates[:limit] {
			budgetRemaining--
			qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			st, err := s.ChangeChecker.CheckChangeState(qCtx, target.provider, target.project, target.mr)
			cancel()

			s.mu.Lock()
			if s.lastCheckedAt == nil {
				s.lastCheckedAt = make(map[string]time.Time)
			}
			s.lastCheckedAt[target.key] = now
			if s.notFoundCounts == nil {
				s.notFoundCounts = make(map[string]int)
			}
			if err != nil {
				logger.V(1).Info("SCM change state check failed (failing open)", "provider", target.provider, "project", target.project, "mr", target.mr, "error", err)
				s.mu.Unlock()
				continue
			}

			var dec scmSweepDecision
			switch st {
			case notifier.ChangeStateMerged, notifier.ChangeStateClosed:
				delete(s.notFoundCounts, target.key)
				dec = scmSweepDecision{shouldReap: true, reason: "scm_" + string(st)}
			case notifier.ChangeStateNotFound:
				s.notFoundCounts[target.key]++
				if s.notFoundCounts[target.key] >= notFoundConfirmationCount {
					delete(s.notFoundCounts, target.key)
					dec = scmSweepDecision{shouldReap: true, reason: "scm_not_found"}
				}
			case notifier.ChangeStateOpen:
				delete(s.notFoundCounts, target.key)
			}
			s.mu.Unlock()
			scmDecisions[target.key] = dec
		}
	}

	// Pass 3: execute Environment deletions and collect surviving warning candidates.
	var warnCandidates []expiryWarningCandidate
	for i := range envList.Items {
		env := &envList.Items[i]
		if !env.DeletionTimestamp.IsZero() || isPreviewGroupChildEnvironment(env) {
			continue
		}
		reapReason := envBackstopReasons[i]
		if reapReason == "" && isKnownRemoteSCM(env.Spec.Source.Provider, env.Spec.Source.Project, env.Spec.Source.MR) {
			if dec, ok := scmDecisions[scmKey(env.Spec.Source.Provider, env.Spec.Source.Project, env.Spec.Source.MR)]; ok && dec.shouldReap {
				reapReason = dec.reason
				_, _ = previewgroup.DetachMemberByPR(ctx, s.Client, env.Spec.Source.Provider, env.Spec.Source.Project, env.Spec.Source.MR, env.Namespace+"/"+env.Name)
			}
		}
		if reapReason != "" {
			if err := s.Client.Delete(ctx, env, objectDeletePreconditions(env.UID, env.ResourceVersion)...); err != nil {
				if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
					continue
				}
				logger.Error(err, "failed to delete environment during sweep", "environment", env.Name, "namespace", env.Namespace, "reason", reapReason)
				continue
			}
			metrics.SweeperReapedTotal.WithLabelValues(reapReason).Inc()
			if s.Recorder != nil {
				s.Recorder.Event(env, "Normal", "SweeperReaped", fmt.Sprintf("Reaped by lifecycle sweeper (%s)", reapReason))
			}
			continue
		}
		if cand, ok := s.warningCandidate(env, s.currentTime()); ok {
			warnCandidates = append(warnCandidates, cand)
		}
	}

	sort.Slice(warnCandidates, func(i, j int) bool {
		if !warnCandidates[i].deadline.Equal(warnCandidates[j].deadline) {
			return warnCandidates[i].deadline.Before(warnCandidates[j].deadline)
		}
		if warnCandidates[i].env.Namespace != warnCandidates[j].env.Namespace {
			return warnCandidates[i].env.Namespace < warnCandidates[j].env.Namespace
		}
		return warnCandidates[i].env.Name < warnCandidates[j].env.Name
	})

	for _, cand := range warnCandidates {
		if budgetRemaining < 2 && (maxReqs >= 2 || budgetRemaining <= 0) {
			break
		}
		warnNow := s.currentTime()
		if s.maybeWarnUpcomingExpiry(ctx, cand.env, warnNow) {
			budgetRemaining -= 2
			if budgetRemaining < 0 {
				budgetRemaining = 0
			}
		}
	}

	// Pass 4: execute PreviewGroup deletions and member detachments.
	for i := range pgList.Items {
		pg := &pgList.Items[i]
		if !pg.DeletionTimestamp.IsZero() {
			continue
		}
		reapReason := pgBackstopReasons[i]
		if reapReason != "" {
			if err := s.Client.Delete(ctx, pg, objectDeletePreconditions(pg.UID, pg.ResourceVersion)...); err != nil {
				if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
					continue
				}
				logger.Error(err, "failed to delete previewgroup during sweep", "previewgroup", pg.Name, "reason", reapReason)
				continue
			}
			metrics.SweeperReapedTotal.WithLabelValues(reapReason).Inc()
			continue
		}

		members := pgMembers[i]
		for _, m := range members {
			if !isKnownRemoteSCM(m.Provider, m.Project, m.MR) {
				continue
			}
			dec, ok := scmDecisions[scmKey(m.Provider, m.Project, m.MR)]
			if !ok || !dec.shouldReap {
				continue
			}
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
					metrics.SweeperReapedTotal.WithLabelValues(dec.reason).Inc()
				}
			}
		}

		if len(members) == 0 && cleanupOnMergeEnabled(pg) && isKnownRemoteSCM(pg.Spec.Source.Provider, pg.Spec.Source.Project, pg.Spec.Source.MR) {
			if dec, ok := scmDecisions[scmKey(pg.Spec.Source.Provider, pg.Spec.Source.Project, pg.Spec.Source.MR)]; ok && dec.shouldReap {
				if err := s.Client.Delete(ctx, pg, objectDeletePreconditions(pg.UID, pg.ResourceVersion)...); err != nil {
					if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
						continue
					}
					logger.Error(err, "failed to delete orphaned PreviewGroup during sweep", "previewgroup", pg.Name, "reason", dec.reason)
					continue
				}
				metrics.SweeperReapedTotal.WithLabelValues(dec.reason).Inc()
			}
		}
	}

	return nil
}

func (s *LifecycleSweeper) backstopEnvironmentReason(env *divergeiov1alpha1.Environment, now time.Time) string {
	created := effectiveCreatedTime(env.Status.CreatedAt, env.CreationTimestamp)
	var effectiveTTL time.Duration
	if env.Spec.Lifecycle.TTL != nil && env.Spec.Lifecycle.TTL.Duration > 0 {
		effectiveTTL = env.Spec.Lifecycle.TTL.Duration
	} else if s.EnvLifecycle.DefaultTTL > 0 {
		effectiveTTL = s.EnvLifecycle.DefaultTTL
	}

	// Clock 3: hard MaxLifetime ceiling & live TTL/renewal anchor computation.
	if s.EnvLifecycle.MaxLifetime > 0 && created != nil {
		if now.After(created.Add(s.EnvLifecycle.MaxLifetime)) {
			return "max_lifetime_expired"
		}
	} else if env.Status.MaxExpiresAt != nil && !env.Status.MaxExpiresAt.IsZero() && now.After(env.Status.MaxExpiresAt.Time) {
		return "max_lifetime_expired"
	}

	if effectiveTTL > 0 && created != nil {
		anchor := previewgroup.EffectiveTTLAnchor(created, env.Annotations)
		if now.After(anchor.Add(effectiveTTL)) {
			return "ttl_expired"
		}
	} else if env.Spec.Lifecycle.TTL == nil && env.Status.ExpiresAt != nil && !env.Status.ExpiresAt.IsZero() && now.After(env.Status.ExpiresAt.Time) {
		return "ttl_expired"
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

func (s *LifecycleSweeper) upcomingEnvironmentExpiry(env *divergeiov1alpha1.Environment, now time.Time) (deadline time.Time, reason string) {
	created := effectiveCreatedTime(env.Status.CreatedAt, env.CreationTimestamp)
	consider := func(candidate time.Time, candReason string) {
		if candidate.IsZero() || !candidate.After(now) {
			return
		}
		if deadline.IsZero() || candidate.Before(deadline) || (candidate.Equal(deadline) && candReason == "max_lifetime" && reason != "max_lifetime") {
			deadline = candidate
			reason = candReason
		}
	}

	if s.EnvLifecycle.MaxLifetime > 0 && created != nil {
		consider(created.Add(s.EnvLifecycle.MaxLifetime), "max_lifetime")
	} else if env.Status.MaxExpiresAt != nil && !env.Status.MaxExpiresAt.IsZero() {
		consider(env.Status.MaxExpiresAt.Time, "max_lifetime")
	}

	var effectiveTTL time.Duration
	if env.Spec.Lifecycle.TTL != nil && env.Spec.Lifecycle.TTL.Duration > 0 {
		effectiveTTL = env.Spec.Lifecycle.TTL.Duration
	} else if s.EnvLifecycle.DefaultTTL > 0 {
		effectiveTTL = s.EnvLifecycle.DefaultTTL
	}
	if effectiveTTL > 0 && created != nil {
		anchor := previewgroup.EffectiveTTLAnchor(created, env.Annotations)
		consider(anchor.Add(effectiveTTL), "ttl")
	} else if env.Spec.Lifecycle.TTL == nil && env.Status.ExpiresAt != nil && !env.Status.ExpiresAt.IsZero() {
		consider(env.Status.ExpiresAt.Time, "ttl")
	}

	if env.Annotations[metrics.AnnotationHibernated] == "true" {
		if s.EnvLifecycle.DeleteAfterHibernated > 0 {
			hibStart := time.Time{}
			if env.Status.HibernatedAt != nil && !env.Status.HibernatedAt.IsZero() {
				hibStart = env.Status.HibernatedAt.Time
			} else if raw := strings.TrimSpace(env.Annotations[metrics.AnnotationHibernatedAt]); raw != "" {
				if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
					hibStart = parsed
				}
			}
			if !hibStart.IsZero() {
				consider(hibStart.Add(s.EnvLifecycle.DeleteAfterHibernated), "hibernated")
			}
		} else if env.Status.DeleteAfterHibernatedAt != nil && !env.Status.DeleteAfterHibernatedAt.IsZero() {
			consider(env.Status.DeleteAfterHibernatedAt.Time, "hibernated")
		}
	}

	return deadline, reason
}

func (s *LifecycleSweeper) warningCandidate(env *divergeiov1alpha1.Environment, now time.Time) (expiryWarningCandidate, bool) {
	if s.ExpiryWarningWindow <= 0 || s.CommentPoster == nil || env == nil {
		return expiryWarningCandidate{}, false
	}
	if !isKnownRemoteSCM(env.Spec.Source.Provider, env.Spec.Source.Project, env.Spec.Source.MR) {
		return expiryWarningCandidate{}, false
	}
	deadline, reason := s.upcomingEnvironmentExpiry(env, now)
	if deadline.IsZero() {
		return expiryWarningCandidate{}, false
	}
	remaining := deadline.Sub(now)
	if remaining <= 0 || remaining > s.ExpiryWarningWindow {
		return expiryWarningCandidate{}, false
	}
	deadlineKey := deadline.UTC().Format(time.RFC3339)
	if env.Annotations[AnnotationExpiryWarnedFor] == deadlineKey {
		return expiryWarningCandidate{}, false
	}
	return expiryWarningCandidate{env: env, deadline: deadline, reason: reason}, true
}

func formatExpiryWarningComment(env *divergeiov1alpha1.Environment, deadline time.Time, remaining time.Duration, reason, marker string) string {
	rounded := remaining.Round(time.Minute)
	if rounded < time.Minute {
		rounded = time.Minute
	}
	reasonLabel := "scheduled TTL expiration"
	actionLine := "To extend it, comment `/diverge extend-ttl` on this change or click **Extend TTL** in the Diverge dashboard."
	switch reason {
	case "max_lifetime":
		reasonLabel = "maximum lifetime cap"
		actionLine = "This environment has reached its non-renewable maximum lifetime and cannot be extended further."
	case "hibernated":
		reasonLabel = "hibernated retention limit"
		actionLine = "To prevent deletion, wake this environment by visiting its preview URL or clicking **Wake** in the Diverge dashboard (extending TTL alone does not reset hibernated retention)."
	}

	msg := fmt.Sprintf(
		"⏳ Preview environment `%s/%s` will expire in ~%s (at `%s`) due to **%s**.\n\n%s",
		env.Namespace,
		env.Name,
		rounded,
		deadline.UTC().Format(time.RFC3339),
		reasonLabel,
		actionLine,
	)
	if marker != "" {
		msg += "\n\n" + marker
	}
	return msg
}

func (s *LifecycleSweeper) maybeWarnUpcomingExpiry(ctx context.Context, env *divergeiov1alpha1.Environment, now time.Time) bool {
	cand, ok := s.warningCandidate(env, now)
	if !ok {
		return false
	}
	deadline, reason := cand.deadline, cand.reason
	remaining := deadline.Sub(now)
	deadlineKey := deadline.UTC().Format(time.RFC3339)
	marker := fmt.Sprintf("<!-- diverge-expiry-warning:%s/%s:%s -->", env.Namespace, env.Name, deadlineKey)

	logger := log.FromContext(ctx).WithName("lifecycle-sweeper")
	body := formatExpiryWarningComment(env, deadline, remaining, reason, marker)
	qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := s.CommentPoster.PostChangeComment(qCtx, env.Spec.Source.Provider, env.Spec.Source.Project, env.Spec.Source.MR, marker, body)
	cancel()
	if err != nil {
		logger.V(1).Info("failed to post pre-expiry warning comment", "environment", env.Name, "namespace", env.Namespace, "reason", reason, "error", err)
		return true
	}

	var patchErr error
	target := env
	for attempt := 0; attempt < 3; attempt++ {
		orig := target.DeepCopy()
		if target.Annotations == nil {
			target.Annotations = make(map[string]string)
		}
		target.Annotations[AnnotationExpiryWarnedFor] = deadlineKey
		patchErr = s.Client.Patch(ctx, target, client.MergeFrom(orig))
		if patchErr == nil {
			break
		}
		if apierrors.IsNotFound(patchErr) {
			return true
		}
		if !apierrors.IsConflict(patchErr) || attempt == 2 {
			break
		}
		latest := &divergeiov1alpha1.Environment{}
		if getErr := s.Client.Get(ctx, client.ObjectKeyFromObject(target), latest); getErr != nil {
			patchErr = getErr
			break
		}
		target = latest
	}
	if patchErr != nil {
		logger.Error(patchErr, "failed to stamp expiry warning annotation", "environment", env.Name, "namespace", env.Namespace)
		return true
	}

	metrics.SweeperExpiryWarningsTotal.WithLabelValues(reason).Inc()
	if s.Recorder != nil {
		s.Recorder.Event(target, "Normal", "ExpiryWarningSent", fmt.Sprintf("Posted pre-expiry warning (%s deadline %s)", reason, deadlineKey))
	}
	return true
}

func (s *LifecycleSweeper) backstopPreviewGroupReason(pg *divergeiov1alpha1.PreviewGroup, now time.Time) string {
	created := effectiveCreatedTime(pg.Status.CreatedAt, pg.CreationTimestamp)
	var effectiveTTL time.Duration
	if pg.Spec.Lifecycle != nil && pg.Spec.Lifecycle.TTL != nil && pg.Spec.Lifecycle.TTL.Duration > 0 {
		effectiveTTL = pg.Spec.Lifecycle.TTL.Duration
	} else if s.PGLifecycle.DefaultTTL > 0 {
		effectiveTTL = s.PGLifecycle.DefaultTTL
	}

	if s.PGLifecycle.MaxLifetime > 0 && created != nil {
		if now.After(created.Add(s.PGLifecycle.MaxLifetime)) {
			return "max_lifetime_expired"
		}
	} else if pg.Status.MaxExpiresAt != nil && !pg.Status.MaxExpiresAt.IsZero() && now.After(pg.Status.MaxExpiresAt.Time) {
		return "max_lifetime_expired"
	}

	if effectiveTTL > 0 && created != nil {
		anchor := previewgroup.EffectiveTTLAnchor(created, pg.Annotations)
		if now.After(anchor.Add(effectiveTTL)) {
			return "ttl_expired"
		}
	} else if (pg.Spec.Lifecycle == nil || pg.Spec.Lifecycle.TTL == nil) && pg.Status.ExpiresAt != nil && !pg.Status.ExpiresAt.IsZero() && now.After(pg.Status.ExpiresAt.Time) {
		return "ttl_expired"
	}

	if created != nil && pg.Status.LeaseRenewedAt == nil && isLocalPreviewGroup(pg) && s.PGLifecycle.UnstartedLocalLeaseTTL > 0 {
		if now.After(created.Add(s.PGLifecycle.UnstartedLocalLeaseTTL)) {
			return "unstarted_local_lease_expired"
		}
	}

	if pg.Status.Phase == divergeiov1alpha1.PreviewGroupPhaseFailed && s.PGLifecycle.FailedTTL > 0 {
		anchor := created
		if pg.Status.PhaseChangedAt != nil && !pg.Status.PhaseChangedAt.IsZero() {
			anchor = pg.Status.PhaseChangedAt
		}
		if anchor != nil && !anchor.IsZero() && now.Sub(anchor.Time) >= s.PGLifecycle.FailedTTL {
			return "failed_expired"
		}
	}
	return ""
}
