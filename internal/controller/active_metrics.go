package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
)

// syncActiveEnvironmentsMetric sets diverge_environments_active to the exact count of
// non-terminating Environments currently in the controller cache, preventing negative
// gauge drift across controller restarts.
func syncActiveEnvironmentsMetric(ctx context.Context, c client.Client) {
	if c == nil {
		return
	}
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
// gauge drift across controller restarts.
func syncActivePreviewGroupsMetric(ctx context.Context, c client.Client) {
	if c == nil {
		return
	}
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
