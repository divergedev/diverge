package controller

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

type blockingListClient struct {
	client.Client
	calls   atomic.Int32
	inFirst chan struct{}
	release chan struct{}
	overlap atomic.Bool
	active  atomic.Int32
}

func (b *blockingListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if b.active.Add(1) > 1 {
		b.overlap.Store(true)
	}
	defer b.active.Add(-1)

	if b.calls.Add(1) == 1 {
		close(b.inFirst)
		<-b.release
	}
	return b.Client.List(ctx, list, opts...)
}

func TestSyncActiveMetrics_SerializesConcurrentSyncs(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))

	base := fake.NewClientBuilder().WithScheme(scheme).Build()
	bc := &blockingListClient{
		Client:  base,
		inFirst: make(chan struct{}),
		release: make(chan struct{}),
	}

	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		syncActiveEnvironmentsMetric(ctx, bc)
	}()

	<-bc.inFirst

	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		syncActiveEnvironmentsMetric(ctx, bc)
	}()

	// Give goroutine 2 a moment to contend on the mutex while goroutine 1 is blocked inside List.
	time.Sleep(20 * time.Millisecond)
	assert.False(t, bc.overlap.Load(), "concurrent syncActiveEnvironmentsMetric calls must be serialized")

	close(bc.release)
	<-done1
	<-done2
	assert.False(t, bc.overlap.Load())
	assert.Equal(t, int32(2), bc.calls.Load())
}

type fakeSyncCache struct {
	cache.Cache
	synced bool
}

func (f fakeSyncCache) WaitForCacheSync(_ context.Context) bool {
	return f.synced
}

type fakeSyncManager struct {
	ctrl.Manager
	c     client.Client
	cache cache.Cache
}

func (m fakeSyncManager) GetClient() client.Client { return m.c }
func (m fakeSyncManager) GetCache() cache.Cache    { return m.cache }

func TestStartupMetricSyncRunnable_InitializesGaugesWithoutFinalizerOrSweeper(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))

	env := &divergeiov1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "env-1", Namespace: "default"}}
	pg := &divergeiov1alpha1.PreviewGroup{ObjectMeta: metav1.ObjectMeta{Name: "pg-1"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(env, pg).Build()

	envRunnable := startupMetricSyncRunnable{
		mgr:    fakeSyncManager{c: c, cache: fakeSyncCache{synced: true}},
		syncFn: syncActiveEnvironmentsMetric,
	}
	pgRunnable := startupMetricSyncRunnable{
		mgr:    fakeSyncManager{c: c, cache: fakeSyncCache{synced: true}},
		syncFn: syncActivePreviewGroupsMetric,
	}

	assert.True(t, envRunnable.NeedLeaderElection())
	assert.True(t, pgRunnable.NeedLeaderElection())

	metrics.EnvironmentsActive.Set(-10)
	metrics.PreviewGroupsActive.Set(-4)

	require.NoError(t, envRunnable.Start(ctx))
	require.NoError(t, pgRunnable.Start(ctx))

	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.EnvironmentsActive))
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.PreviewGroupsActive))
}
