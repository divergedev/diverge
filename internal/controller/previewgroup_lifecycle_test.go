package controller

import (
	"context"
	"testing"
	"time"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func newTestPreviewGroupReconcilerWithNotifier(notifier *mockNotifier, objs ...client.Object) (*PreviewGroupReconciler, client.Client) {
	r, c := newTestPreviewGroupReconciler(objs...)
	r.Notifier = notifier
	return r, c
}

func TestPreviewGroupLifecycle_FullCycle(t *testing.T) {
	pg := &divergeiov1alpha1.PreviewGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pg",
			Namespace: "default",
		},
		Spec: divergeiov1alpha1.PreviewGroupSpec{
			Services: []divergeiov1alpha1.PreviewGroupServiceSpec{
				{Name: "web", Image: "web:latest"},
				{Name: "api", Image: "api:latest"},
			},
		},
	}

	notifier := &mockNotifier{}
	r, c := newTestPreviewGroupReconcilerWithNotifier(notifier, pg)
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-pg", Namespace: "default"}}

	// 1. Create -> Reconcile (adds finalizer)
	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	// 2. Reconcile again -> creates children
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	// Verify 2 child environments created
	envList := &divergeiov1alpha1.EnvironmentList{}
	err = c.List(context.Background(), envList, client.InNamespace("default"))
	require.NoError(t, err)
	require.Len(t, envList.Items, 2)

	// 3. Update PG spec to remove 'api' service
	err = c.Get(context.Background(), req.NamespacedName, pg)
	require.NoError(t, err)
	pg.Spec.Services = []divergeiov1alpha1.PreviewGroupServiceSpec{
		{Name: "web", Image: "web:latest"},
	}
	err = c.Update(context.Background(), pg)
	require.NoError(t, err)

	// 4. Reconcile -> verify orphaned 'api' Environment is deleted
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	err = c.List(context.Background(), envList, client.InNamespace("default"))
	require.NoError(t, err)
	require.Len(t, envList.Items, 1)
	assert.Equal(t, "web:latest", envList.Items[0].Spec.ServiceConfig.Image)

	// 5. Verify mock notifier received UpdateGroupStatus call
	assert.NotEmpty(t, notifier.statusCalls)

	// 6. Delete PreviewGroup (set DeletionTimestamp + finalizer)
	err = c.Get(context.Background(), req.NamespacedName, pg)
	require.NoError(t, err)
	err = c.Delete(context.Background(), pg)
	require.NoError(t, err)

	// 7. Reconcile -> verify remaining child is deleted
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	err = c.List(context.Background(), envList, client.InNamespace("default"))
	require.NoError(t, err)
	require.Len(t, envList.Items, 0)

	// 8. Reconcile again -> verify finalizer removed, PG deleted
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	err = c.Get(context.Background(), req.NamespacedName, pg)
	require.Error(t, err) // Should be not found

	// 9. Verify mock notifier received PostGroupTeardown call
	assert.NotEmpty(t, notifier.teardownCalls)
}

func TestPreviewGroupLifecycle_HardeningCapsAndLocalLease(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("MaxLifetime clamps ExpiresAt and DefaultTTL applies when nil", func(t *testing.T) {
		pg := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "pg-clamped",
				Finalizers: []string{previewGroupFinalizer},
				Annotations: map[string]string{
					"divergedev.com/ttl-renewed-at": now.Add(-1 * time.Hour).Format(time.RFC3339),
				},
			},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Lifecycle: &divergeiov1alpha1.PreviewGroupLifecycle{
					TTL: &metav1.Duration{Duration: 48 * time.Hour},
				},
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{
					{Name: "web", Image: "web:latest"},
				},
			},
			Status: divergeiov1alpha1.PreviewGroupStatus{
				CreatedAt: &metav1.Time{Time: now.Add(-10 * time.Hour)},
			},
		}
		r, c := newTestPreviewGroupReconciler(pg)
		r.Lifecycle = PreviewGroupLifecycleConfig{
			DefaultTTL:  24 * time.Hour,
			MaxLifetime: 24 * time.Hour,
		}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-clamped"}})
		require.NoError(t, err)
		assert.InDelta(t, (14 * time.Hour).Seconds(), res.RequeueAfter.Seconds(), 15)

		var got divergeiov1alpha1.PreviewGroup
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-clamped"}, &got))
		require.NotNil(t, got.Status.MaxExpiresAt)
		require.NotNil(t, got.Status.ExpiresAt)
		assert.Equal(t, got.Status.MaxExpiresAt.Time, got.Status.ExpiresAt.Time)
	})

	t.Run("UnstartedLocalLeaseTTL reaps local group without LeaseRenewedAt", func(t *testing.T) {
		pg := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "pg-local-unstarted",
				Finalizers: []string{previewGroupFinalizer},
			},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Source: divergeiov1alpha1.EnvironmentSource{Provider: "local"},
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{
					{Name: "web", Image: "web:latest"},
				},
			},
			Status: divergeiov1alpha1.PreviewGroupStatus{
				CreatedAt: &metav1.Time{Time: now.Add(-30 * time.Minute)},
			},
		}
		r, c := newTestPreviewGroupReconciler(pg)
		r.Lifecycle = PreviewGroupLifecycleConfig{
			UnstartedLocalLeaseTTL: 15 * time.Minute,
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-local-unstarted"}})
		require.NoError(t, err)

		var got divergeiov1alpha1.PreviewGroup
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-local-unstarted"}, &got))
		assert.False(t, got.DeletionTimestamp.IsZero(), "unstarted local group should be marked for deletion")
	})

	t.Run("MaxPreviewGroups rejects excess group without creating children", func(t *testing.T) {
		pgExisting := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-existing", Finalizers: []string{previewGroupFinalizer}},
			Status:     divergeiov1alpha1.PreviewGroupStatus{Phase: divergeiov1alpha1.PreviewGroupPhaseRunning},
		}
		pgNew := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-excess", Finalizers: []string{previewGroupFinalizer}},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{{Name: "api", Image: "api:latest"}},
			},
		}
		r, c := newTestPreviewGroupReconciler(pgExisting, pgNew)
		r.Lifecycle = PreviewGroupLifecycleConfig{
			MaxPreviewGroups: 1,
			FailedTTL:        2 * time.Hour,
		}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-excess"}})
		require.NoError(t, err)
		assert.Equal(t, 2*time.Hour, res.RequeueAfter)

		var got divergeiov1alpha1.PreviewGroup
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-excess"}, &got))
		assert.Equal(t, divergeiov1alpha1.PreviewGroupPhaseFailed, got.Status.Phase)
		cond := meta.FindStatusCondition(got.Status.Conditions, "Ready")
		require.NotNil(t, cond)
		assert.Equal(t, "MaxPreviewGroupsExceeded", cond.Reason)

		var envList divergeiov1alpha1.EnvironmentList
		require.NoError(t, c.List(ctx, &envList))
		assert.Empty(t, envList.Items)
	})

	t.Run("MaxPreviewGroups does not deadlock two un-admitted PreviewGroups", func(t *testing.T) {
		pg1 := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-first", Finalizers: []string{previewGroupFinalizer}, CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Minute))},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{{Name: "web", Image: "web:latest"}},
			},
		}
		pg2 := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-second", Finalizers: []string{previewGroupFinalizer}, CreationTimestamp: metav1.NewTime(now.Add(-1 * time.Minute))},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{{Name: "api", Image: "api:latest"}},
			},
		}
		r, c := newTestPreviewGroupReconciler(pg1, pg2)
		r.Lifecycle = PreviewGroupLifecycleConfig{MaxPreviewGroups: 1}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-first"}})
		require.NoError(t, err)
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-second"}})
		require.NoError(t, err)

		var got1, got2 divergeiov1alpha1.PreviewGroup
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-first"}, &got1))
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-second"}, &got2))
		assert.NotEqual(t, divergeiov1alpha1.PreviewGroupPhaseFailed, got1.Status.Phase)
		assert.Equal(t, divergeiov1alpha1.PreviewGroupPhaseFailed, got2.Status.Phase)
	})

	t.Run("MaxPreviewGroupsPerOwner rejects excess owner group and remains sticky across self-requeue and slot release", func(t *testing.T) {
		pgOwnerActive := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-bot-1", Finalizers: []string{previewGroupFinalizer}},
			Spec:       divergeiov1alpha1.PreviewGroupSpec{Owner: "azra-factory-worker"},
			Status:     divergeiov1alpha1.PreviewGroupStatus{Phase: divergeiov1alpha1.PreviewGroupPhaseRunning, ServiceCount: 1},
		}
		pgZeroFootprintFailed := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-bot-badname", Finalizers: []string{previewGroupFinalizer}},
			Spec:       divergeiov1alpha1.PreviewGroupSpec{Owner: "azra-factory-worker"},
			Status: divergeiov1alpha1.PreviewGroupStatus{
				Phase:        divergeiov1alpha1.PreviewGroupPhaseFailed,
				ServiceCount: 0,
			},
		}
		pgOwnerAllowed := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-bot-2", Finalizers: []string{previewGroupFinalizer}, CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Minute))},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Owner:    "azra-factory-worker",
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{{Name: "api", Image: "api:latest"}},
			},
		}
		pgOwnerExcess := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-bot-3", Finalizers: []string{previewGroupFinalizer}, CreationTimestamp: metav1.NewTime(now.Add(-1 * time.Minute))},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Owner:    "azra-factory-worker",
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{{Name: "web", Image: "web:latest"}},
			},
		}
		r, c := newTestPreviewGroupReconciler(pgOwnerActive, pgZeroFootprintFailed, pgOwnerAllowed, pgOwnerExcess)
		r.Lifecycle = PreviewGroupLifecycleConfig{
			MaxPreviewGroups:         10,
			MaxPreviewGroupsPerOwner: 2,
			FailedTTL:                2 * time.Hour,
		}

		// Zero-footprint Failed CR must not consume the 2nd owner slot.
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-bot-2"}})
		require.NoError(t, err)
		var gotAllowed divergeiov1alpha1.PreviewGroup
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-bot-2"}, &gotAllowed))
		assert.NotEqual(t, divergeiov1alpha1.PreviewGroupPhaseFailed, gotAllowed.Status.Phase)

		// 3rd active group for azra-factory-worker must be rejected with MaxPreviewGroupsPerOwnerExceeded.
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-bot-3"}})
		require.NoError(t, err)
		var gotExcess divergeiov1alpha1.PreviewGroup
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-bot-3"}, &gotExcess))
		assert.Equal(t, divergeiov1alpha1.PreviewGroupPhaseFailed, gotExcess.Status.Phase)
		cond := meta.FindStatusCondition(gotExcess.Status.Conditions, "Ready")
		require.NotNil(t, cond)
		assert.Equal(t, "MaxPreviewGroupsPerOwnerExceeded", cond.Reason)

		// Self-requeue AND subsequent slot release must NEVER resurrect pg-bot-3 into deploying children.
		require.NoError(t, c.Delete(ctx, pgOwnerActive))
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-bot-3"}})
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-bot-3"}, &gotExcess))
		assert.Equal(t, divergeiov1alpha1.PreviewGroupPhaseFailed, gotExcess.Status.Phase)
		assert.Equal(t, int32(0), gotExcess.Status.ServiceCount)
	})

	t.Run("Joint two-pass filter prevents over-cap owner burst from starving human PreviewGroups", func(t *testing.T) {
		// Cluster has 2/3 global slots taken: 1 by bot (at per-owner cap=1), 1 by human-a.
		// Remaining global slots = 1. Bot bursts an over-cap CR earlier than human-b's CR.
		// Even if human-b reconciles first, bot's over-cap CR is filtered out in Pass 1 and
		// must NOT steal the last global slot from human-b.
		pgBotAdmitted := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-bot-existing", Finalizers: []string{previewGroupFinalizer}},
			Spec:       divergeiov1alpha1.PreviewGroupSpec{Owner: "azra-factory-worker"},
			Status:     divergeiov1alpha1.PreviewGroupStatus{Phase: divergeiov1alpha1.PreviewGroupPhaseRunning, ServiceCount: 1},
		}
		pgHumanAdmitted := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-alice-existing", Finalizers: []string{previewGroupFinalizer}},
			Spec:       divergeiov1alpha1.PreviewGroupSpec{Owner: "alice"},
			Status:     divergeiov1alpha1.PreviewGroupStatus{Phase: divergeiov1alpha1.PreviewGroupPhaseRunning, ServiceCount: 1},
		}
		pgBotBurst := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-bot-burst", Finalizers: []string{previewGroupFinalizer}, CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Minute))},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Owner:    "azra-factory-worker",
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{{Name: "api", Image: "api:latest"}},
			},
		}
		pgHumanNew := &divergeiov1alpha1.PreviewGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-bob-new", Finalizers: []string{previewGroupFinalizer}, CreationTimestamp: metav1.NewTime(now.Add(-1 * time.Minute))},
			Spec: divergeiov1alpha1.PreviewGroupSpec{
				Owner:    "bob",
				Services: []divergeiov1alpha1.PreviewGroupServiceSpec{{Name: "web", Image: "web:latest"}},
			},
		}
		r, c := newTestPreviewGroupReconciler(pgBotAdmitted, pgHumanAdmitted, pgBotBurst, pgHumanNew)
		r.Lifecycle = PreviewGroupLifecycleConfig{
			MaxPreviewGroups:         3,
			MaxPreviewGroupsPerOwner: 1,
		}

		// Reconcile human-b FIRST while pg-bot-burst is still un-admitted with an older timestamp!
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-bob-new"}})
		require.NoError(t, err)
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "pg-bot-burst"}})
		require.NoError(t, err)

		var gotHuman, gotBot divergeiov1alpha1.PreviewGroup
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-bob-new"}, &gotHuman))
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "pg-bot-burst"}, &gotBot))
		assert.NotEqual(t, divergeiov1alpha1.PreviewGroupPhaseFailed, gotHuman.Status.Phase, "human PreviewGroup must not be starved by over-cap bot burst")
		assert.Equal(t, divergeiov1alpha1.PreviewGroupPhaseFailed, gotBot.Status.Phase)
		botCond := meta.FindStatusCondition(gotBot.Status.Conditions, "Ready")
		require.NotNil(t, botCond)
		assert.Equal(t, "MaxPreviewGroupsPerOwnerExceeded", botCond.Reason)
	})
}
