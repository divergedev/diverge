package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/previewgroup"
)

// EnvironmentLifecycleConfig defines controller-wide lifecycle defaults, hard
// ceilings, and quota fallbacks for Environment resources.
type EnvironmentLifecycleConfig struct {
	DefaultTTL                   time.Duration
	MaxLifetime                  time.Duration
	DefaultHibernateAfter        time.Duration
	DeleteAfterHibernated        time.Duration
	FailedTTL                    time.Duration
	DefaultMaxActiveEnvironments int
	DefaultMaxTotalEnvironments  int
	DefaultQuotaExceedPolicy     string
}

func minPositiveRequeue(current, candidate time.Duration) time.Duration {
	if candidate <= 0 {
		return current
	}
	if current <= 0 || candidate < current {
		return candidate
	}
	return current
}

func recordEnvironmentPhaseChange(env *divergeiov1alpha1.Environment, oldPhase divergeiov1alpha1.EnvironmentPhase, now time.Time) {
	if env == nil {
		return
	}
	if env.Status.Phase != oldPhase || (env.Status.Phase != "" && env.Status.PhaseChangedAt == nil) {
		t := metav1.NewTime(now)
		env.Status.PhaseChangedAt = &t
	}
}

func resolveEnvironmentLastActivity(env *divergeiov1alpha1.Environment) time.Time {
	if env == nil {
		return time.Time{}
	}
	if raw := strings.TrimSpace(env.Annotations[metrics.AnnotationLastTrafficAt]); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			return parsed
		}
	}
	if !env.CreationTimestamp.IsZero() {
		return env.CreationTimestamp.Time
	}
	if env.Status.CreatedAt != nil && !env.Status.CreatedAt.IsZero() {
		return env.Status.CreatedAt.Time
	}
	return time.Time{}
}

func failedEnvironmentAnchor(env *divergeiov1alpha1.Environment) time.Time {
	if env == nil {
		return time.Time{}
	}
	if env.Status.PhaseChangedAt != nil && !env.Status.PhaseChangedAt.IsZero() {
		return env.Status.PhaseChangedAt.Time
	}
	if env.Status.CreatedAt != nil && !env.Status.CreatedAt.IsZero() {
		return env.Status.CreatedAt.Time
	}
	if !env.CreationTimestamp.IsZero() {
		return env.CreationTimestamp.Time
	}
	return time.Time{}
}

func (r *EnvironmentReconciler) failedTTLRequeue(env *divergeiov1alpha1.Environment, now time.Time) time.Duration {
	if r == nil || r.Lifecycle.FailedTTL <= 0 || env == nil || isPreviewGroupChildEnvironment(env) {
		return 0
	}
	if env.Status.Phase != divergeiov1alpha1.PhaseFailed {
		return 0
	}
	anchor := failedEnvironmentAnchor(env)
	if anchor.IsZero() {
		return r.Lifecycle.FailedTTL
	}
	rem := r.Lifecycle.FailedTTL - now.Sub(anchor)
	if rem < time.Second {
		return time.Second
	}
	return rem
}

// reapIfTTLExpired deletes a standalone Environment whose regular TTL or
// MaxLifetime ceiling has elapsed. Returns done=true when deletion was
// triggered (or failed).
func (r *EnvironmentReconciler) reapIfTTLExpired(ctx context.Context, env *divergeiov1alpha1.Environment, now time.Time) (ctrl.Result, bool, error) {
	if r == nil || env == nil || isPreviewGroupChildEnvironment(env) {
		return ctrl.Result{}, false, nil
	}
	var effectiveTTL time.Duration
	if env.Spec.Lifecycle.TTL != nil && env.Spec.Lifecycle.TTL.Duration > 0 {
		effectiveTTL = env.Spec.Lifecycle.TTL.Duration
	} else if r.Lifecycle.DefaultTTL > 0 {
		effectiveTTL = r.Lifecycle.DefaultTTL
	}

	var expiryTime time.Time
	hasExpiry := false
	if effectiveTTL > 0 {
		anchorTime := previewgroup.EffectiveTTLAnchor(env.Status.CreatedAt, env.Annotations)
		expiryTime = anchorTime.Add(effectiveTTL)
		hasExpiry = true
	}
	if r.Lifecycle.MaxLifetime > 0 && env.Status.CreatedAt != nil && !env.Status.CreatedAt.IsZero() {
		maxExpiry := env.Status.CreatedAt.Add(r.Lifecycle.MaxLifetime)
		if !hasExpiry || maxExpiry.Before(expiryTime) {
			expiryTime = maxExpiry
			hasExpiry = true
		}
	}
	if !hasExpiry || !now.After(expiryTime) {
		return ctrl.Result{}, false, nil
	}
	log.FromContext(ctx).Info("Environment TTL expired, triggering deletion")
	deleteCtx, cancelDelete := context.WithTimeout(ctx, 15*time.Second)
	err := r.Delete(deleteCtx, env)
	cancelDelete()
	if err != nil {
		return ctrl.Result{}, true, fmt.Errorf("failed to delete expired environment: %w", err)
	}
	return ctrl.Result{}, true, nil
}

func (r *EnvironmentReconciler) reapIfHardLifetimeExpired(ctx context.Context, env *divergeiov1alpha1.Environment, now time.Time) (ctrl.Result, bool, error) {
	if r == nil || r.Lifecycle.MaxLifetime <= 0 || env == nil || isPreviewGroupChildEnvironment(env) {
		return ctrl.Result{}, false, nil
	}
	var anchor time.Time
	if env.Status.CreatedAt != nil && !env.Status.CreatedAt.IsZero() {
		anchor = env.Status.CreatedAt.Time
	} else if !env.CreationTimestamp.IsZero() {
		anchor = env.CreationTimestamp.Time
	}
	if anchor.IsZero() || !now.After(anchor.Add(r.Lifecycle.MaxLifetime)) {
		return ctrl.Result{}, false, nil
	}
	log.FromContext(ctx).Info("Environment hard max lifetime exceeded, triggering deletion", "createdAt", anchor)
	deleteCtx, cancelDelete := context.WithTimeout(ctx, 15*time.Second)
	err := r.Delete(deleteCtx, env)
	cancelDelete()
	if err != nil {
		return ctrl.Result{}, true, fmt.Errorf("failed to delete environment exceeding max lifetime: %w", err)
	}
	return ctrl.Result{}, true, nil
}

func (r *EnvironmentReconciler) reapIfFailedTTLExpired(ctx context.Context, env *divergeiov1alpha1.Environment, now time.Time) (ctrl.Result, bool, error) {
	if r == nil || r.Lifecycle.FailedTTL <= 0 || env == nil || isPreviewGroupChildEnvironment(env) {
		return ctrl.Result{}, false, nil
	}
	if env.Status.Phase != divergeiov1alpha1.PhaseFailed {
		return ctrl.Result{}, false, nil
	}
	anchor := failedEnvironmentAnchor(env)
	if anchor.IsZero() || now.Sub(anchor) < r.Lifecycle.FailedTTL {
		return ctrl.Result{}, false, nil
	}
	log.FromContext(ctx).Info("Failed environment TTL expired, triggering deletion", "failedSince", anchor)
	deleteCtx, cancelDelete := context.WithTimeout(ctx, 15*time.Second)
	err := r.Delete(deleteCtx, env)
	cancelDelete()
	if err != nil {
		return ctrl.Result{}, true, fmt.Errorf("failed to delete expired failed environment: %w", err)
	}
	return ctrl.Result{}, true, nil
}

func (r *EnvironmentReconciler) reconcileLifecycle(ctx context.Context, env *divergeiov1alpha1.Environment, statusBase *divergeiov1alpha1.Environment, oldPhase divergeiov1alpha1.EnvironmentPhase) (time.Duration, ctrl.Result, bool, error) {
	ctx, span := otel.Tracer("diverge").Start(ctx, "reconcileLifecycle")
	defer span.End()

	logger := log.FromContext(ctx)
	newPhase := env.Status.Phase

	// 11. Check TTL expiry and set timestamps
	now := time.Now()
	var requeueAfter time.Duration
	if env.Status.CreatedAt == nil {
		if !env.CreationTimestamp.IsZero() {
			created := env.CreationTimestamp
			env.Status.CreatedAt = &created
		} else {
			created := metav1.NewTime(now)
			env.Status.CreatedAt = &created
		}
	}
	recordEnvironmentPhaseChange(env, oldPhase, now)

	// Clock 3: TTL + hard non-renewable MaxLifetime ceiling
	var effectiveTTL time.Duration
	if env.Spec.Lifecycle.TTL != nil && env.Spec.Lifecycle.TTL.Duration > 0 {
		effectiveTTL = env.Spec.Lifecycle.TTL.Duration
	} else if r.Lifecycle.DefaultTTL > 0 {
		effectiveTTL = r.Lifecycle.DefaultTTL
	}

	var expiryTime time.Time
	hasExpiry := false
	if effectiveTTL > 0 {
		anchorTime := previewgroup.EffectiveTTLAnchor(env.Status.CreatedAt, env.Annotations)
		expiryTime = anchorTime.Add(effectiveTTL)
		hasExpiry = true
	}
	if r.Lifecycle.MaxLifetime > 0 {
		maxExpiry := env.Status.CreatedAt.Add(r.Lifecycle.MaxLifetime)
		maxMT := metav1.NewTime(maxExpiry)
		env.Status.MaxExpiresAt = &maxMT
		if !hasExpiry || maxExpiry.Before(expiryTime) {
			expiryTime = maxExpiry
			hasExpiry = true
		}
	} else {
		env.Status.MaxExpiresAt = nil
	}

	if hasExpiry {
		env.Status.ExpiresAt = &metav1.Time{Time: expiryTime}
		// Child Environments of a PreviewGroup never self-delete independently; PreviewGroupReconciler
		// enforces the group-wide TTL (including group-level ttl-renewed-at renewals) atomically.
		if !isPreviewGroupChildEnvironment(env) {
			if now.After(expiryTime) {
				logger.Info("Environment TTL expired, triggering deletion")
				deleteCtx, cancelDelete := context.WithTimeout(ctx, 15*time.Second)
				err := r.Delete(deleteCtx, env)
				cancelDelete()
				if err != nil {
					return 0, ctrl.Result{}, true, fmt.Errorf("failed to delete expired environment: %w", err)
				}
				return 0, ctrl.Result{}, true, nil
			}
			// C1: Requeue when TTL expires so the controller wakes up to delete
			requeueAfter = minPositiveRequeue(requeueAfter, expiryTime.Sub(now))
		}
	} else {
		env.Status.ExpiresAt = nil
	}

	if env.Annotations[metrics.AnnotationHibernated] != "true" && env.Annotations[metrics.AnnotationHibernatedAt] != "" {
		patchTarget := env.DeepCopy()
		base := patchTarget.DeepCopy()
		patchTarget.Annotations = metrics.RecordEnvironmentWake(patchTarget.Annotations, now)
		if err := r.Patch(ctx, patchTarget, client.MergeFrom(base)); err != nil {
			logger.Error(err, "failed to record environment wake transition")
		} else {
			env.Annotations = patchTarget.Annotations
			env.ResourceVersion = patchTarget.ResourceVersion
		}
	}

	// Clock 1: Last activity tracking & idle hibernation (with requeue scheduling)
	lastActivity := resolveEnvironmentLastActivity(env)
	if !lastActivity.IsZero() {
		la := metav1.NewTime(lastActivity)
		env.Status.LastActivityAt = &la
	}
	if env.Annotations[metrics.AnnotationHibernated] != "true" && env.Status.Phase == divergeiov1alpha1.PhaseRunning {
		threshold, hibEnabled := metrics.EffectiveIdleHibernateThreshold(env, r.Lifecycle.DefaultHibernateAfter)
		if hibEnabled {
			if !lastActivity.IsZero() {
				hibAt := metav1.NewTime(lastActivity.Add(threshold))
				env.Status.HibernateAt = &hibAt
			}
			if metrics.ShouldHibernateIdleEnvironment(env, time.Time{}, now, r.Lifecycle.DefaultHibernateAfter) {
				if err := r.hibernateEnvironment(ctx, env, now, metrics.CostRateCardFromEnv()); err != nil {
					logger.Error(err, "failed to hibernate idle environment")
				} else {
					env.Status.HibernateAt = nil
					if r.Recorder != nil {
						r.Recorder.Event(env, "Normal", "Hibernated", "Environment idle threshold exceeded; marked for scale-to-zero hibernation")
					}
				}
			} else if !lastActivity.IsZero() && (r.Lifecycle.DefaultHibernateAfter > 0 || strings.TrimSpace(env.Annotations[metrics.AnnotationHibernateAfter]) != "") {
				requeueAfter = minPositiveRequeue(requeueAfter, lastActivity.Add(threshold).Sub(now))
			}
		} else {
			env.Status.HibernateAt = nil
		}
	} else {
		env.Status.HibernateAt = nil
	}

	// Clock 2: Delete after being hibernated beyond DeleteAfterHibernated
	if env.Annotations[metrics.AnnotationHibernated] == "true" {
		hibStart := now
		if rawAt := strings.TrimSpace(env.Annotations[metrics.AnnotationHibernatedAt]); rawAt != "" {
			if parsed, err := time.Parse(time.RFC3339, rawAt); err == nil {
				hibStart = parsed
			}
		}
		hibMT := metav1.NewTime(hibStart)
		env.Status.HibernatedAt = &hibMT
		if r.Lifecycle.DeleteAfterHibernated > 0 {
			delAt := hibStart.Add(r.Lifecycle.DeleteAfterHibernated)
			delMT := metav1.NewTime(delAt)
			env.Status.DeleteAfterHibernatedAt = &delMT
			if !isPreviewGroupChildEnvironment(env) {
				if !now.Before(delAt) {
					logger.Info("Hibernated environment exceeded delete-after-hibernated threshold, triggering deletion", "hibernatedAt", hibStart)
					deleteCtx, cancelDelete := context.WithTimeout(ctx, 15*time.Second)
					err := r.Delete(deleteCtx, env)
					cancelDelete()
					if err != nil {
						return 0, ctrl.Result{}, true, fmt.Errorf("failed to delete expired hibernated environment: %w", err)
					}
					return 0, ctrl.Result{}, true, nil
				}
				requeueAfter = minPositiveRequeue(requeueAfter, delAt.Sub(now))
			}
		} else {
			env.Status.DeleteAfterHibernatedAt = nil
		}
	} else {
		env.Status.HibernatedAt = nil
		env.Status.DeleteAfterHibernatedAt = nil
	}

	// Clock 4: Failed environment TTL
	if env.Status.Phase == divergeiov1alpha1.PhaseFailed && r.Lifecycle.FailedTTL > 0 && !isPreviewGroupChildEnvironment(env) {
		failedSince := failedEnvironmentAnchor(env)
		if failedSince.IsZero() {
			failedSince = now
		}
		if now.Sub(failedSince) >= r.Lifecycle.FailedTTL {
			logger.Info("Failed environment TTL expired, triggering deletion", "failedSince", failedSince)
			deleteCtx, cancelDelete := context.WithTimeout(ctx, 15*time.Second)
			err := r.Delete(deleteCtx, env)
			cancelDelete()
			if err != nil {
				return 0, ctrl.Result{}, true, fmt.Errorf("failed to delete expired failed environment: %w", err)
			}
			return 0, ctrl.Result{}, true, nil
		}
		requeueAfter = minPositiveRequeue(requeueAfter, r.Lifecycle.FailedTTL-now.Sub(failedSince))
	}

	// A push re-renders the note and posts the commit status on the new commit even when the phase stays Running.
	commitAdvanced := statusBase.Status.CommitSHA != "" && statusBase.Status.CommitSHA != env.Status.CommitSHA
	if r.Notifier != nil && (oldPhase != newPhase || commitAdvanced) && !isPreviewGroupChildEnvironment(env) {
		switch newPhase {
		case divergeiov1alpha1.PhaseRunning:
			if r.StatusReporter != nil {
				notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				if err := r.StatusReporter.PostCommitStatus(notifyCtx, env, "success", "Preview environment ready"); err != nil {
					logger.Error(err, "failed to post commit status")
				}
			}
			tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := r.Notifier.PostEnvironmentReady(tCtx, env); err != nil {
				logger.Error(err, "failed to post environment ready notification")
				r.Recorder.Event(env, "Warning", "NotificationFailed", err.Error())
			}
		case divergeiov1alpha1.PhaseFailed:
			if r.StatusReporter != nil {
				notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				if err := r.StatusReporter.PostCommitStatus(notifyCtx, env, "failed", "Preview environment failed"); err != nil {
					logger.Error(err, "failed to post commit status")
				}
			}
			tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := r.Notifier.PostEnvironmentFailed(tCtx, env, "Environment failed to deploy"); err != nil {
				logger.Error(err, "failed to post environment failed notification")
				r.Recorder.Event(env, "Warning", "NotificationFailed", err.Error())
			}
		}
	}

	// Trigger tests independently of notifier (CR1: notifier may be noop)
	if oldPhase != newPhase && newPhase == divergeiov1alpha1.PhaseRunning {
		if r.TestRunner != nil && env.Spec.Testing != nil && env.Spec.Testing.Enabled {
			tCtxT, cancelT := context.WithTimeout(ctx, 15*time.Second)
			defer cancelT()
			runID, err := r.TestRunner.Trigger(tCtxT, env)
			if err != nil {
				logger.Error(err, "failed to trigger tests")
				r.Recorder.Event(env, "Warning", "TestTriggerFailed", err.Error())
				now := metav1.Now()
				env.Status.TestStatus = &divergeiov1alpha1.TestStatus{
					State:       divergeiov1alpha1.TestStateFailed,
					Summary:     fmt.Sprintf("Failed to trigger: %v", err),
					CompletedAt: &now,
				}
				if r.StatusReporter != nil && !isPreviewGroupChildEnvironment(env) {
					commitState := "failed"
					if env.Spec.Testing == nil || !env.Spec.Testing.Required {
						commitState = "success"
					}
					notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
					_ = r.StatusReporter.PostCommitStatus(notifyCtx, env, commitState, err.Error())
					cancel()
				}
			} else {
				now := metav1.Now()
				env.Status.TestStatus = &divergeiov1alpha1.TestStatus{
					State:     divergeiov1alpha1.TestStatePending,
					RunID:     runID,
					StartedAt: &now,
				}
				r.Recorder.Event(env, "Normal", "TestsTriggered", "Test run triggered")
				if r.StatusReporter != nil && !isPreviewGroupChildEnvironment(env) {
					notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
					_ = r.StatusReporter.PostCommitStatus(notifyCtx, env, "pending", "Tests running...")
					cancel()
				}
				if runID == "dispatch-pending" {
					res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, nil, 5*time.Second)
					return requeueAfter, res, true, retErr
				}
			}
		}
	}

	// Poll test status if a test run is active
	if r.TestRunner != nil && env.Status.TestStatus != nil {
		ts := env.Status.TestStatus
		// Determine if test failures should block merge
		testRequired := env.Spec.Testing != nil && env.Spec.Testing.Required

		if ts.State == divergeiov1alpha1.TestStatePending || ts.State == divergeiov1alpha1.TestStateRunning {
			// Check for timeout
			testTimeout := 30 * time.Minute // default
			if env.Spec.Testing != nil && env.Spec.Testing.Timeout != nil {
				testTimeout = env.Spec.Testing.Timeout.Duration
			}
			if ts.StartedAt != nil && time.Since(ts.StartedAt.Time) > testTimeout {
				now := metav1.Now()
				ts.State = divergeiov1alpha1.TestStateTimedOut
				ts.Summary = "Tests timed out"
				ts.CompletedAt = &now
				logger.Info("Test run timed out", "runID", ts.RunID)
				r.Recorder.Event(env, "Warning", "TestsTimedOut", "Test run timed out")
				if r.StatusReporter != nil && !isPreviewGroupChildEnvironment(env) {
					commitState := "failed"
					if !testRequired {
						commitState = "success" // non-blocking: don't prevent merge
					}
					notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
					_ = r.StatusReporter.PostCommitStatus(notifyCtx, env, commitState, "Tests timed out")
					cancel()
				}
			} else {
				// Poll CI for status
				tCtxP, cancelP := context.WithTimeout(ctx, 15*time.Second)
				defer cancelP()
				result, err := r.TestRunner.Status(tCtxP, env, ts.RunID)
				if err != nil {
					logger.Error(err, "failed to poll test status", "runID", ts.RunID)
				} else if result != nil {
					ts.State = result.State
					ts.Summary = result.Summary
					if result.URL != "" {
						ts.URL = result.URL
					}
					if result.ResolvedRunID != "" {
						ts.RunID = result.ResolvedRunID
					}

					switch result.State {
					case divergeiov1alpha1.TestStatePassed:
						now := metav1.Now()
						ts.CompletedAt = &now
						r.Recorder.Event(env, "Normal", "TestsPassed", result.Summary)
						if r.StatusReporter != nil && !isPreviewGroupChildEnvironment(env) {
							notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
							_ = r.StatusReporter.PostCommitStatus(notifyCtx, env, "success", result.Summary)
							cancel()
						}
					case divergeiov1alpha1.TestStateFailed:
						now := metav1.Now()
						ts.CompletedAt = &now
						r.Recorder.Event(env, "Warning", "TestsFailed", result.Summary)
						if r.StatusReporter != nil && !isPreviewGroupChildEnvironment(env) {
							commitState := "failed"
							if !testRequired {
								commitState = "success" // non-blocking
							}
							notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
							_ = r.StatusReporter.PostCommitStatus(notifyCtx, env, commitState, result.Summary)
							cancel()
						}
					}
				}

				// Requeue to poll again if still running
				switch ts.State {
				case divergeiov1alpha1.TestStatePending:
					if ts.StartedAt == nil {
						requeueAfter = 5 * time.Second
					} else {
						elapsed := time.Since(ts.StartedAt.Time)
						if elapsed < 30*time.Second {
							requeueAfter = 5 * time.Second
						} else if elapsed < 60*time.Second {
							requeueAfter = 10 * time.Second
						} else {
							requeueAfter = 30 * time.Second
						}
					}
				case divergeiov1alpha1.TestStateRunning:
					if requeueAfter == 0 || requeueAfter > 15*time.Second {
						requeueAfter = 30 * time.Second
					}
				}
			}
		}
	}

	return requeueAfter, ctrl.Result{}, false, nil
}
