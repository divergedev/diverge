package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/notifier"
	"github.com/divergedev/diverge/internal/previewgroup"
)

type stubSCMChecker struct {
	results map[string]struct {
		state notifier.ChangeState
		err   error
	}
	calls int
}

func (s *stubSCMChecker) CheckChangeState(_ context.Context, provider, project string, number int) (notifier.ChangeState, error) {
	s.calls++
	res, ok := s.results[fmt.Sprintf("%s/%s#%d", provider, project, number)]
	if !ok {
		return notifier.ChangeStateUnknown, nil
	}
	return res.state, res.err
}

func TestLifecycleSweeper_NeedLeaderElection(t *testing.T) {
	s := &LifecycleSweeper{}
	assert.True(t, s.NeedLeaderElection())
}

func TestLifecycleSweeper_BackstopAndSCMOrphans(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))

	envHibExpired := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "env-hib-expired",
			Namespace: "default",
			Annotations: map[string]string{
				metrics.AnnotationHibernated:   "true",
				metrics.AnnotationHibernatedAt: now.Add(-80 * time.Hour).Format(time.RFC3339),
			},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			CreatedAt: &metav1.Time{Time: now.Add(-90 * time.Hour)},
		},
	}
	envFailedExpired := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "env-failed-expired", Namespace: "default"},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase:          divergeiov1alpha1.PhaseFailed,
			PhaseChangedAt: &metav1.Time{Time: now.Add(-4 * time.Hour)},
		},
	}
	envMerged := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "env-merged-mr", Namespace: "default"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/api", MR: 101},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{Phase: divergeiov1alpha1.PhaseRunning},
	}
	envOpen := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "env-open-mr", Namespace: "default"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/api", MR: 102},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{Phase: divergeiov1alpha1.PhaseRunning},
	}
	envErrFailOpen := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "env-err-mr", Namespace: "default"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Source: divergeiov1alpha1.EnvironmentSource{Provider: "github", Project: "acme/web", MR: 103},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{Phase: divergeiov1alpha1.PhaseRunning},
	}
	envNotFound := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "env-404-mr", Namespace: "default"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/api", MR: 104},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{Phase: divergeiov1alpha1.PhaseRunning},
	}

	membersBytes, err := json.Marshal([]previewgroup.MemberRecord{{
		Service:              "billing",
		Provider:             "gitlab",
		Project:              "acme/billing",
		MR:                   55,
		EnvironmentName:      "env-billing-55",
		EnvironmentNamespace: "default",
	}})
	require.NoError(t, err)
	pgComposed := &divergeiov1alpha1.PreviewGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pg-composed",
			Annotations: map[string]string{
				previewgroup.AnnotationGroupMembers: string(membersBytes),
			},
		},
		Spec: divergeiov1alpha1.PreviewGroupSpec{
			Services: []divergeiov1alpha1.PreviewGroupServiceSpec{{Name: "billing", Image: "billing:1"}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		envHibExpired, envFailedExpired, envMerged, envOpen, envErrFailOpen, envNotFound, pgComposed,
	).Build()

	checker := &stubSCMChecker{
		results: map[string]struct {
			state notifier.ChangeState
			err   error
		}{
			"gitlab/acme/api#101":    {state: notifier.ChangeStateMerged},
			"gitlab/acme/api#102":    {state: notifier.ChangeStateOpen},
			"github/acme/web#103":    {state: notifier.ChangeStateUnknown, err: errors.New("429 rate limited")},
			"gitlab/acme/api#104":    {state: notifier.ChangeStateNotFound},
			"gitlab/acme/billing#55": {state: notifier.ChangeStateClosed},
		},
	}

	sweeper := &LifecycleSweeper{
		Client:        c,
		ChangeChecker: checker,
		EnvLifecycle: EnvironmentLifecycleConfig{
			DeleteAfterHibernated: 72 * time.Hour,
			FailedTTL:             2 * time.Hour,
		},
		Now: func() time.Time { return now },
	}

	beforeReaped := testutil.ToFloat64(metrics.SweeperReapedTotal.WithLabelValues("scm_merged"))

	// First sweep: hibExpired, failedExpired, merged (#101), composed closed member (#55) reaped;
	// open (#102), error (#103), and first-time 404 (#104) MUST remain.
	require.NoError(t, sweeper.SweepOnce(ctx))

	var check divergeiov1alpha1.Environment
	assert.Error(t, c.Get(ctx, types.NamespacedName{Name: "env-hib-expired", Namespace: "default"}, &check))
	assert.Error(t, c.Get(ctx, types.NamespacedName{Name: "env-failed-expired", Namespace: "default"}, &check))
	assert.Error(t, c.Get(ctx, types.NamespacedName{Name: "env-merged-mr", Namespace: "default"}, &check))
	assert.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-open-mr", Namespace: "default"}, &check))
	assert.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-err-mr", Namespace: "default"}, &check))
	assert.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-404-mr", Namespace: "default"}, &check), "1st 404 must not delete yet")

	var pgCheck divergeiov1alpha1.PreviewGroup
	assert.Error(t, c.Get(ctx, types.NamespacedName{Name: "pg-composed"}, &pgCheck), "last closed member detached -> PreviewGroup deleted")
	assert.Equal(t, beforeReaped+1, testutil.ToFloat64(metrics.SweeperReapedTotal.WithLabelValues("scm_merged")))

	// Second sweep: 2nd consecutive 404 for #104 MUST reap env-404-mr.
	require.NoError(t, sweeper.SweepOnce(ctx))
	assert.Error(t, c.Get(ctx, types.NamespacedName{Name: "env-404-mr", Namespace: "default"}, &check), "2nd consecutive 404 must reap")
}

func TestLifecycleSweeper_SCMBudgetCap(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))

	var envs []divergeiov1alpha1.Environment
	for i := 1; i <= 5; i++ {
		envs = append(envs, divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("env-%d", i), Namespace: "default"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/api", MR: i},
			},
		})
	}
	b := fake.NewClientBuilder().WithScheme(scheme)
	for i := range envs {
		b = b.WithObjects(&envs[i])
	}
	c := b.Build()

	checker := &stubSCMChecker{}
	sweeper := &LifecycleSweeper{
		Client:                 c,
		ChangeChecker:          checker,
		SCMMaxRequestsPerSweep: 2,
	}
	require.NoError(t, sweeper.SweepOnce(ctx))
	assert.Equal(t, 2, checker.calls, "must respect SCMMaxRequestsPerSweep")
}

func TestLifecycleSweeper_ReviewFindings(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))

	t.Run("shared 404 MR across two Environments counts once per sweep", func(t *testing.T) {
		e1 := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-404-a", Namespace: "ns-a"},
			Spec:       divergeiov1alpha1.EnvironmentSpec{Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/api", MR: 77}},
		}
		e2 := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-404-b", Namespace: "ns-b"},
			Spec:       divergeiov1alpha1.EnvironmentSpec{Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/api", MR: 77}},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(e1, e2).Build()
		checker := &stubSCMChecker{
			results: map[string]struct {
				state notifier.ChangeState
				err   error
			}{
				"gitlab/acme/api#77": {state: notifier.ChangeStateNotFound},
			},
		}
		sweeper := &LifecycleSweeper{Client: c, ChangeChecker: checker}

		// Sweep 1: both must remain (count reaches 1, not 2!)
		require.NoError(t, sweeper.SweepOnce(ctx))
		assert.Equal(t, 1, checker.calls)
		assert.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-404-a", Namespace: "ns-a"}, &divergeiov1alpha1.Environment{}))
		assert.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-404-b", Namespace: "ns-b"}, &divergeiov1alpha1.Environment{}))

		// Sweep 2: both reaped cleanly on 2nd consecutive 404
		require.NoError(t, sweeper.SweepOnce(ctx))
		assert.Error(t, c.Get(ctx, types.NamespacedName{Name: "env-404-a", Namespace: "ns-a"}, &divergeiov1alpha1.Environment{}))
		assert.Error(t, c.Get(ctx, types.NamespacedName{Name: "env-404-b", Namespace: "ns-b"}, &divergeiov1alpha1.Environment{}))
	})

	t.Run("rotates SCM budget across Environments and PreviewGroups and honors CleanupOnMerge=false", func(t *testing.T) {
		eOpen := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-open-1", Namespace: "default"},
			Spec:       divergeiov1alpha1.EnvironmentSpec{Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/a", MR: 1}},
		}
		pgClosedKeep := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-keep-on-merge"},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Source:    divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/b", MR: 2},
				Lifecycle: &divergeiov1alpha1.PreviewGroupLifecycle{CleanupOnMerge: false},
			},
		}
		pgClosedDelete := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-delete-on-merge"},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/z", MR: 9},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(eOpen, pgClosedKeep, pgClosedDelete).Build()
		checker := &stubSCMChecker{
			results: map[string]struct {
				state notifier.ChangeState
				err   error
			}{
				"gitlab/acme/a#1": {state: notifier.ChangeStateOpen},
				"gitlab/acme/b#2": {state: notifier.ChangeStateClosed},
				"gitlab/acme/z#9": {state: notifier.ChangeStateMerged},
			},
		}
		cur := now
		sweeper := &LifecycleSweeper{
			Client:                 c,
			ChangeChecker:          checker,
			SCMMaxRequestsPerSweep: 1,
			Now:                    func() time.Time { return cur },
		}

		// Sweep 1 checks acme/a#1 (open); pgClosedDelete (acme/z#9) still waits
		require.NoError(t, sweeper.SweepOnce(ctx))
		assert.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-delete-on-merge"}, &divergeiov1alpha1.PreviewGroup{}))

		// Sweep 2 rotates budget to acme/z#9 (since acme/b#2 has CleanupOnMerge=false) and deletes pg-delete-on-merge!
		cur = cur.Add(15 * time.Minute)
		require.NoError(t, sweeper.SweepOnce(ctx))
		assert.Error(t, c.Get(ctx, types.NamespacedName{Name: "pg-delete-on-merge"}, &divergeiov1alpha1.PreviewGroup{}))
		assert.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-keep-on-merge"}, &divergeiov1alpha1.PreviewGroup{}))
	})

	t.Run("renewed Spec.Lifecycle.TTL overrides stale Status.ExpiresAt", func(t *testing.T) {
		envRenewed := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-renewed-stale-status", Namespace: "default"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 3 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: now.Add(-2 * time.Hour)},
				ExpiresAt: &metav1.Time{Time: now.Add(-5 * time.Minute)}, // stale! Spec TTL was already extended to 3h
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envRenewed).Build()
		sweeper := &LifecycleSweeper{
			Client: c,
			Now:    func() time.Time { return now },
		}
		require.NoError(t, sweeper.SweepOnce(ctx))
		assert.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-renewed-stale-status", Namespace: "default"}, &divergeiov1alpha1.Environment{}), "must recompute from live Spec.Lifecycle.TTL before deleting")
	})
}

type stubCommentPoster struct {
	calls []struct {
		provider string
		project  string
		mr       int
		marker   string
		body     string
	}
	err error
}

func (p *stubCommentPoster) PostChangeComment(_ context.Context, provider, project string, number int, dedupeMarker, body string) error {
	p.calls = append(p.calls, struct {
		provider string
		project  string
		mr       int
		marker   string
		body     string
	}{provider: provider, project: project, mr: number, marker: dedupeMarker, body: body})
	return p.err
}

func TestLifecycleSweeper_PreExpiryWarnings(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))

	baseNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("posts idempotent TTL warning within window and re-warns after renewal", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-warn-ttl", Namespace: "diverge-previews"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/app", MR: 42},
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 24 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: baseNow.Add(-22*time.Hour - 30*time.Minute)},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(env).Build()
		poster := &stubCommentPoster{}
		cur := baseNow
		sweeper := &LifecycleSweeper{
			Client:              c,
			CommentPoster:       poster,
			ExpiryWarningWindow: 2 * time.Hour,
			Now:                 func() time.Time { return cur },
		}

		// Sweep 1: 1h30m before deadline -> warns once with /diverge extend-ttl and marker.
		require.NoError(t, sweeper.SweepOnce(ctx))
		require.Len(t, poster.calls, 1)
		firstDeadline := baseNow.Add(90 * time.Minute).UTC().Format(time.RFC3339)
		expectedMarker := "<!-- diverge-expiry-warning:diverge-previews/env-warn-ttl:" + firstDeadline + " -->"
		assert.Equal(t, expectedMarker, poster.calls[0].marker)
		assert.Contains(t, poster.calls[0].body, "1h30m")
		assert.Contains(t, poster.calls[0].body, "/diverge extend-ttl")
		assert.Contains(t, poster.calls[0].body, expectedMarker)

		var got divergeiov1alpha1.Environment
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-warn-ttl", Namespace: "diverge-previews"}, &got))
		assert.Equal(t, firstDeadline, got.Annotations[AnnotationExpiryWarnedFor])

		// Sweep 2 (15m later): same deadline -> no duplicate comment.
		cur = cur.Add(15 * time.Minute)
		require.NoError(t, sweeper.SweepOnce(ctx))
		assert.Len(t, poster.calls, 1)

		// User renews TTL now, pushing expiry 24h out (outside 2h window).
		renewedAt := cur
		got.Annotations[previewgroup.AnnotationTTLRenewedAt] = renewedAt.UTC().Format(time.RFC3339)
		require.NoError(t, c.Update(ctx, &got))
		require.NoError(t, sweeper.SweepOnce(ctx))
		assert.Len(t, poster.calls, 1)

		// Advance to 1h before the renewed deadline -> new warning posted for new deadline.
		cur = renewedAt.Add(23 * time.Hour)
		require.NoError(t, sweeper.SweepOnce(ctx))
		require.Len(t, poster.calls, 2)
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-warn-ttl", Namespace: "diverge-previews"}, &got))
		assert.Equal(t, renewedAt.Add(24*time.Hour).UTC().Format(time.RFC3339), got.Annotations[AnnotationExpiryWarnedFor])
	})

	t.Run("warns non-renewable max_lifetime and wake-specific hibernated deadlines", func(t *testing.T) {
		envMax := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "env-warn-max",
				Namespace: "default",
				Annotations: map[string]string{
					previewgroup.AnnotationTTLRenewedAt: baseNow.Add(-20 * time.Hour).UTC().Format(time.RFC3339),
				},
			},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/app", MR: 7},
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 24 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: baseNow.Add(-167 * time.Hour)},
			},
		}
		envHib := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "env-warn-hib",
				Namespace: "default",
				Annotations: map[string]string{
					metrics.AnnotationHibernated:   "true",
					metrics.AnnotationHibernatedAt: baseNow.Add(-71 * time.Hour).UTC().Format(time.RFC3339),
				},
			},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "github", Project: "acme/web", MR: 8},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: baseNow.Add(-80 * time.Hour)},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envMax, envHib).Build()
		poster := &stubCommentPoster{}
		sweeper := &LifecycleSweeper{
			Client:              c,
			CommentPoster:       poster,
			ExpiryWarningWindow: 2 * time.Hour,
			EnvLifecycle: EnvironmentLifecycleConfig{
				MaxLifetime:           168 * time.Hour,
				DeleteAfterHibernated: 72 * time.Hour,
			},
			Now: func() time.Time { return baseNow },
		}

		require.NoError(t, sweeper.SweepOnce(ctx))
		require.Len(t, poster.calls, 2)
		byMR := map[int]string{}
		for _, call := range poster.calls {
			byMR[call.mr] = call.body
		}
		assert.Contains(t, byMR[7], "non-renewable maximum lifetime")
		assert.NotContains(t, byMR[7], "/diverge extend-ttl")
		assert.Contains(t, byMR[8], "hibernated retention limit")
		assert.Contains(t, byMR[8], "clicking **Wake**")
		assert.NotContains(t, byMR[8], "/diverge extend-ttl")
	})

	t.Run("skips outside window, when disabled, or when reaped in same sweep", func(t *testing.T) {
		envFar := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-far", Namespace: "default"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/app", MR: 9},
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 24 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: baseNow.Add(-1 * time.Hour)},
			},
		}
		envExpired := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-expired", Namespace: "default"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/app", MR: 10},
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 2 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: baseNow.Add(-3 * time.Hour)},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envFar, envExpired).Build()
		poster := &stubCommentPoster{}

		disabled := &LifecycleSweeper{
			Client:              c,
			CommentPoster:       poster,
			ExpiryWarningWindow: 0,
			Now:                 func() time.Time { return baseNow },
		}
		require.NoError(t, disabled.SweepOnce(ctx))
		assert.Empty(t, poster.calls)

		enabled := &LifecycleSweeper{
			Client:              c,
			CommentPoster:       poster,
			ExpiryWarningWindow: 2 * time.Hour,
			Now:                 func() time.Time { return baseNow },
		}
		require.NoError(t, enabled.SweepOnce(ctx))
		assert.Empty(t, poster.calls)
	})

	t.Run("shares request budget fairly between SCM checks and warnings", func(t *testing.T) {
		envs := make([]metav1.Object, 0)
		_ = envs
		objs := make([]*divergeiov1alpha1.Environment, 0, 5)
		for i := 0; i < 4; i++ {
			objs = append(objs, &divergeiov1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("env-check-%d", i), Namespace: "default"},
				Spec: divergeiov1alpha1.EnvironmentSpec{
					Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/app", MR: 100 + i},
					Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
						TTL: &metav1.Duration{Duration: 24 * time.Hour},
					},
				},
				Status: divergeiov1alpha1.EnvironmentStatus{
					CreatedAt: &metav1.Time{Time: baseNow.Add(-1 * time.Hour)},
				},
			})
		}
		envWarn := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-warn-budget", Namespace: "default"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/app", MR: 200},
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 24 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: baseNow.Add(-23 * time.Hour)},
			},
		}
		objs = append(objs, envWarn)

		cb := fake.NewClientBuilder().WithScheme(scheme)
		for _, o := range objs {
			cb = cb.WithObjects(o)
		}
		c := cb.Build()
		checker := &stubSCMChecker{}
		poster := &stubCommentPoster{}
		sweeper := &LifecycleSweeper{
			Client:                 c,
			ChangeChecker:          checker,
			CommentPoster:          poster,
			ExpiryWarningWindow:    2 * time.Hour,
			SCMMaxRequestsPerSweep: 4,
			Now:                    func() time.Time { return baseNow },
		}
		require.NoError(t, sweeper.SweepOnce(ctx))
		// Budget 4 reserves 2 requests (Find+Post) for the eligible warning, so Pass 2 performs 2 checks and Pass 3 warns 1.
		assert.Equal(t, 2, checker.calls)
		assert.Len(t, poster.calls, 1)
	})

	t.Run("ErrNoCommentPoster does not stamp annotation or increment metric and stale clock is skipped", func(t *testing.T) {
		envNoPoster := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-no-poster", Namespace: "default"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "github", Project: "acme/web", MR: 11},
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 24 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: baseNow.Add(-23 * time.Hour)},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envNoPoster).Build()
		beforeMetric := testutil.ToFloat64(metrics.SweeperExpiryWarningsTotal.WithLabelValues("ttl"))
		posterErr := &stubCommentPoster{err: notifier.ErrNoCommentPoster}
		sweeper := &LifecycleSweeper{
			Client:              c,
			CommentPoster:       posterErr,
			ExpiryWarningWindow: 2 * time.Hour,
			Now:                 func() time.Time { return baseNow },
		}
		require.NoError(t, sweeper.SweepOnce(ctx))
		var got divergeiov1alpha1.Environment
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "env-no-poster", Namespace: "default"}, &got))
		assert.Empty(t, got.Annotations[AnnotationExpiryWarnedFor])
		assert.Equal(t, beforeMetric, testutil.ToFloat64(metrics.SweeperExpiryWarningsTotal.WithLabelValues("ttl")))

		// Clock advancing past deadline between Pass 1 and Pass 3 suppresses stale warning.
		tick := 0
		envJustInTime := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-clock-skew", Namespace: "default"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "gitlab", Project: "acme/app", MR: 12},
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 24 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: baseNow.Add(-23*time.Hour - 58*time.Minute)},
			},
		}
		c2 := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envJustInTime).Build()
		posterOK := &stubCommentPoster{}
		sweeperClock := &LifecycleSweeper{
			Client:              c2,
			CommentPoster:       posterOK,
			ExpiryWarningWindow: 2 * time.Hour,
			Now: func() time.Time {
				tick++
				if tick > 1 {
					return baseNow.Add(5 * time.Minute)
				}
				return baseNow
			},
		}
		require.NoError(t, sweeperClock.SweepOnce(ctx))
		assert.Empty(t, posterOK.calls)
	})
}
