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
