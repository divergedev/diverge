package controller

import (
	"context"
	"testing"
	"time"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReconcileLifecycle_TTLExpired(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
				TTL: &metav1.Duration{Duration: 1 * time.Hour},
			},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			CreatedAt: &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}, // 2 hours ago, expired
		},
	}
	r, _, _, _, _ := newTestReconciler(t, env, nil, "")

	statusBase := env.DeepCopy()
	requeue, res, done, err := r.reconcileLifecycle(context.Background(), env, statusBase, divergeiov1alpha1.PhaseRunning)
	assert.True(t, done)
	require.NoError(t, err)
	assert.Empty(t, res)
	assert.Equal(t, time.Duration(0), requeue)
}

func TestReconcileLifecycle_TTLActive(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
				TTL: &metav1.Duration{Duration: 1 * time.Hour},
			},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			CreatedAt: &metav1.Time{Time: time.Now()}, // just created, active
		},
	}
	r, _, _, _, _ := newTestReconciler(t, env, nil, "")

	statusBase := env.DeepCopy()
	requeue, res, done, err := r.reconcileLifecycle(context.Background(), env, statusBase, divergeiov1alpha1.PhaseRunning)
	assert.False(t, done)
	require.NoError(t, err)
	assert.Empty(t, res)
	assert.Greater(t, requeue, time.Duration(0))
}

type successNotifier struct {
	notified bool
}

func (s *successNotifier) PostEnvironmentCreated(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	return nil
}
func (s *successNotifier) PostEnvironmentReady(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	s.notified = true
	return nil
}
func (s *successNotifier) PostEnvironmentFailed(ctx context.Context, env *divergeiov1alpha1.Environment, reason string) error {
	return nil
}
func (s *successNotifier) PostEnvironmentTeardown(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	return nil
}
func (s *successNotifier) UpdateEnvironmentStatus(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	return nil
}

func TestReconcileLifecycle_PhaseTransitionNotification(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseRunning, // new phase
		},
	}
	r, _, _, _, _ := newTestReconciler(t, env, nil, "")
	n := &successNotifier{}
	r.Notifier = n

	statusBase := env.DeepCopy()
	requeue, res, done, err := r.reconcileLifecycle(context.Background(), env, statusBase, divergeiov1alpha1.PhaseDeploying) // old phase
	assert.False(t, done)
	require.NoError(t, err)
	assert.Empty(t, res)
	assert.Equal(t, time.Duration(0), requeue)

	assert.True(t, n.notified)
}

func TestReconcileLifecycle_FiveClocksAndMaxLifetime(t *testing.T) {
	now := time.Now().UTC()

	t.Run("default TTL and MaxLifetime ceiling clamping", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "env-clamped",
				Namespace: "default",
				Annotations: map[string]string{
					"divergedev.com/ttl-renewed-at": now.Add(-1 * time.Hour).Format(time.RFC3339),
				},
			},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
					TTL: &metav1.Duration{Duration: 48 * time.Hour},
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: now.Add(-10 * time.Hour)},
				Phase:     divergeiov1alpha1.PhaseDeploying,
			},
		}
		r, _, _, _, _ := newTestReconciler(t, env, nil, "")
		r.Lifecycle = EnvironmentLifecycleConfig{
			DefaultTTL:  24 * time.Hour,
			MaxLifetime: 24 * time.Hour,
		}

		requeue, _, done, err := r.reconcileLifecycle(context.Background(), env, env.DeepCopy(), divergeiov1alpha1.PhaseDeploying)
		require.NoError(t, err)
		assert.False(t, done)
		require.NotNil(t, env.Status.MaxExpiresAt)
		require.NotNil(t, env.Status.ExpiresAt)
		// MaxExpiresAt is CreatedAt + 24h (~14h remaining), which is before ttl-renewed-at + 48h (~47h remaining)
		assert.InDelta(t, (14 * time.Hour).Seconds(), time.Until(env.Status.ExpiresAt.Time).Seconds(), 10)
		assert.Equal(t, env.Status.MaxExpiresAt.Time, env.Status.ExpiresAt.Time)
		assert.InDelta(t, (14 * time.Hour).Seconds(), requeue.Seconds(), 10)
	})

	t.Run("default TTL applied when spec lifecycle TTL nil", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "env-default-ttl",
				Namespace: "default",
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: now.Add(-25 * time.Hour)},
				Phase:     divergeiov1alpha1.PhaseDeploying,
			},
		}
		r, _, _, _, _ := newTestReconciler(t, env, nil, "")
		r.Lifecycle = EnvironmentLifecycleConfig{
			DefaultTTL: 24 * time.Hour,
		}

		_, _, done, err := r.reconcileLifecycle(context.Background(), env, env.DeepCopy(), divergeiov1alpha1.PhaseDeploying)
		require.NoError(t, err)
		assert.True(t, done)
	})

	t.Run("idle hibernate schedules requeueAfter and sets HibernateAt", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "env-idle-sched",
				Namespace:         "default",
				CreationTimestamp: metav1.NewTime(now.Add(-10 * time.Minute)),
				Annotations: map[string]string{
					metrics.AnnotationLastTrafficAt: now.Add(-10 * time.Minute).Format(time.RFC3339),
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: now.Add(-10 * time.Minute)},
				Phase:     divergeiov1alpha1.PhaseRunning,
			},
		}
		r, _, _, _, _ := newTestReconciler(t, env, nil, "")
		r.Lifecycle = EnvironmentLifecycleConfig{
			DefaultHibernateAfter: 30 * time.Minute,
		}

		requeue, _, done, err := r.reconcileLifecycle(context.Background(), env, env.DeepCopy(), divergeiov1alpha1.PhaseRunning)
		require.NoError(t, err)
		assert.False(t, done)
		require.NotNil(t, env.Status.LastActivityAt)
		require.NotNil(t, env.Status.HibernateAt)
		assert.InDelta(t, (20 * time.Minute).Seconds(), requeue.Seconds(), 10)
	})

	t.Run("delete after hibernated populates deadline and deletes expired hibernated env", func(t *testing.T) {
		envActiveHib := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "env-hib-wait",
				Namespace: "default",
				Annotations: map[string]string{
					metrics.AnnotationHibernated:   "true",
					metrics.AnnotationHibernatedAt: now.Add(-10 * time.Hour).Format(time.RFC3339),
				},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: now.Add(-12 * time.Hour)},
				Phase:     divergeiov1alpha1.PhaseRunning,
			},
		}
		r, _, _, _, _ := newTestReconciler(t, envActiveHib, nil, "")
		r.Lifecycle = EnvironmentLifecycleConfig{
			DeleteAfterHibernated: 72 * time.Hour,
		}

		requeue, _, done, err := r.reconcileLifecycle(context.Background(), envActiveHib, envActiveHib.DeepCopy(), divergeiov1alpha1.PhaseRunning)
		require.NoError(t, err)
		assert.False(t, done)
		require.NotNil(t, envActiveHib.Status.HibernatedAt)
		require.NotNil(t, envActiveHib.Status.DeleteAfterHibernatedAt)
		assert.InDelta(t, (62 * time.Hour).Seconds(), requeue.Seconds(), 10)

		envExpiredHib := &divergeiov1alpha1.Environment{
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
				Phase:     divergeiov1alpha1.PhaseRunning,
			},
		}
		r2, _, _, _, _ := newTestReconciler(t, envExpiredHib, nil, "")
		r2.Lifecycle = EnvironmentLifecycleConfig{
			DeleteAfterHibernated: 72 * time.Hour,
		}
		_, _, done2, err2 := r2.reconcileLifecycle(context.Background(), envExpiredHib, envExpiredHib.DeepCopy(), divergeiov1alpha1.PhaseRunning)
		require.NoError(t, err2)
		assert.True(t, done2)
	})

	t.Run("failed TTL deletes stuck failed environment", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "env-failed-old",
				Namespace: "default",
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt:      &metav1.Time{Time: now.Add(-3 * time.Hour)},
				Phase:          divergeiov1alpha1.PhaseFailed,
				PhaseChangedAt: &metav1.Time{Time: now.Add(-3 * time.Hour)},
			},
		}
		r, _, _, _, _ := newTestReconciler(t, env, nil, "")
		r.Lifecycle = EnvironmentLifecycleConfig{
			FailedTTL: 2 * time.Hour,
		}
		_, _, done, err := r.reconcileLifecycle(context.Background(), env, env.DeepCopy(), divergeiov1alpha1.PhaseFailed)
		require.NoError(t, err)
		assert.True(t, done)
	})

	t.Run("MaxLifetime expires early before provisioning and clearing TTL clears Status.ExpiresAt", func(t *testing.T) {
		envExpired := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "env-hard-max-early",
				Namespace:         "default",
				CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
			},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: nil,
				Phase:     divergeiov1alpha1.PhaseDeploying,
			},
		}
		rEarly, _, _, _, _ := newTestReconciler(t, envExpired, nil, "")
		rEarly.Lifecycle = EnvironmentLifecycleConfig{MaxLifetime: 1 * time.Hour}
		_, done, err := rEarly.reapIfHardLifetimeExpired(context.Background(), envExpired, now)
		require.NoError(t, err)
		assert.True(t, done)

		envStaleExpiry := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-no-ttl", Namespace: "default"},
			Status: divergeiov1alpha1.EnvironmentStatus{
				CreatedAt: &metav1.Time{Time: now.Add(-1 * time.Hour)},
				ExpiresAt: &metav1.Time{Time: now.Add(10 * time.Hour)},
				Phase:     divergeiov1alpha1.PhaseDeploying,
			},
		}
		rNoTTL, _, _, _, _ := newTestReconciler(t, envStaleExpiry, nil, "")
		_, _, done2, err2 := rNoTTL.reconcileLifecycle(context.Background(), envStaleExpiry, envStaleExpiry.DeepCopy(), divergeiov1alpha1.PhaseDeploying)
		require.NoError(t, err2)
		assert.False(t, done2)
		assert.Nil(t, envStaleExpiry.Status.ExpiresAt, "ExpiresAt must be cleared when neither TTL nor MaxLifetime applies")
	})
}
