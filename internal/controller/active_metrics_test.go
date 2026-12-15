package controller

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
)

func TestSyncActiveMetrics_SelfHealsDriftedGauges(t *testing.T) {
	ctx := context.Background()
	now := metav1.NewTime(time.Now().UTC())

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))

	envActive := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "env-active", Namespace: "default"},
	}
	envTerminating := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "env-term",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{environmentFinalizer},
		},
	}
	pgActive := &divergeiov1alpha1.PreviewGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-active"},
	}
	pgTerminating := &divergeiov1alpha1.PreviewGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pg-term",
			DeletionTimestamp: &now,
			Finalizers:        []string{previewGroupFinalizer},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envActive, envTerminating, pgActive, pgTerminating).Build()

	metrics.EnvironmentsActive.Set(-10)
	metrics.PreviewGroupsActive.Set(-3)

	syncActiveEnvironmentsMetric(ctx, c)
	syncActivePreviewGroupsMetric(ctx, c)

	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.EnvironmentsActive))
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.PreviewGroupsActive))

	// When zero non-terminating resources exist, drifted gauges reset cleanly to 0.
	cEmpty := fake.NewClientBuilder().WithScheme(scheme).Build()
	metrics.EnvironmentsActive.Set(-4)
	metrics.PreviewGroupsActive.Set(-2)

	syncActiveEnvironmentsMetric(ctx, cEmpty)
	syncActivePreviewGroupsMetric(ctx, cEmpty)

	assert.Equal(t, float64(0), testutil.ToFloat64(metrics.EnvironmentsActive))
	assert.Equal(t, float64(0), testutil.ToFloat64(metrics.PreviewGroupsActive))
}

func TestLifecycleSweeper_ReconcilesActiveGauges(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))

	envRunning := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "env-running", Namespace: "default"},
		Status:     divergeiov1alpha1.EnvironmentStatus{Phase: divergeiov1alpha1.PhaseRunning},
	}
	pgRunning := &divergeiov1alpha1.PreviewGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-running"},
		Status:     divergeiov1alpha1.PreviewGroupStatus{Phase: divergeiov1alpha1.PreviewGroupPhaseRunning},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envRunning, pgRunning).Build()
	sweeper := &LifecycleSweeper{
		Client: c,
		Now:    func() time.Time { return now },
	}

	metrics.EnvironmentsActive.Set(-10)
	metrics.PreviewGroupsActive.Set(-5)

	require.NoError(t, sweeper.SweepOnce(ctx))

	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.EnvironmentsActive))
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.PreviewGroupsActive))
}
