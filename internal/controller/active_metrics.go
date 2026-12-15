package controller

import (
	"context"
	"sync"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
)

var (
	activeEnvsMetricMu sync.Mutex
	activePGsMetricMu  sync.Mutex
)

// syncActiveEnvironmentsMetric sets diverge_environments_active to the exact count of
// non-terminating Environments currently in the controller cache, preventing negative
// gauge drift across controller restarts and concurrent snapshot races.
func syncActiveEnvironmentsMetric(ctx context.Context, c client.Client) {
	if c == nil {
		return
	}
	activeEnvsMetricMu.Lock()
	defer activeEnvsMetricMu.Unlock()

	var list divergeiov1alpha1.EnvironmentList
	if err := c.List(ctx, &list); err != nil {
		return
	}
	setActiveEnvironmentsMetric(list.Items)
}

func setActiveEnvironmentsMetric(items []divergeiov1alpha1.Environment) {
	active := 0
	for i := range items {
		if items[i].DeletionTimestamp.IsZero() {
			active++
		}
	}
	metrics.EnvironmentsActive.Set(float64(active))
}

// syncActivePreviewGroupsMetric sets diverge_previewgroups_active to the exact count of
// non-terminating PreviewGroups currently in the controller cache, preventing negative
// gauge drift across controller restarts and concurrent snapshot races.
func syncActivePreviewGroupsMetric(ctx context.Context, c client.Client) {
	if c == nil {
		return
	}
	activePGsMetricMu.Lock()
	defer activePGsMetricMu.Unlock()

	var list divergeiov1alpha1.PreviewGroupList
	if err := c.List(ctx, &list); err != nil {
		return
	}
	setActivePreviewGroupsMetric(list.Items)
}

func setActivePreviewGroupsMetric(items []divergeiov1alpha1.PreviewGroup) {
	active := 0
	for i := range items {
		if items[i].DeletionTimestamp.IsZero() {
			active++
		}
	}
	metrics.PreviewGroupsActive.Set(float64(active))
}

type startupMetricSyncRunnable struct {
	mgr    ctrl.Manager
	syncFn func(context.Context, client.Client)
}

func (r startupMetricSyncRunnable) NeedLeaderElection() bool {
	return true
}

func (r startupMetricSyncRunnable) Start(ctx context.Context) error {
	if r.mgr == nil || r.syncFn == nil {
		return nil
	}
	if cache := r.mgr.GetCache(); cache != nil {
		if !cache.WaitForCacheSync(ctx) {
			return ctx.Err()
		}
	}
	r.syncFn(ctx, r.mgr.GetClient())
	return nil
}

var _ manager.LeaderElectionRunnable = startupMetricSyncRunnable{}
