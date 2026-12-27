package server

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pb "github.com/divergedev/diverge/api/gen/diverge/v1alpha1"
	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/previewgroup"
	"github.com/divergedev/diverge/internal/server/auth"
)

func TestWakeEnvironment(t *testing.T) {
	_, c, k8s, logger := buildEnvTestSetup()
	audit := NewAuditLogger(logger)
	svc := NewEnvironmentService(c, k8s, nil, nil, NewStreamLimiter(250, 20), logger, audit)

	ctx := auth.ContextWithUserInfo(context.Background(), &auth.UserInfo{Username: "dev-user"})

	t.Run("rejects invalid DNS labels", func(t *testing.T) {
		_, err := svc.WakeEnvironment(ctx, connect.NewRequest(&pb.WakeEnvironmentRequest{
			Namespace: "default",
			Name:      "INVALID_NAME",
		}))
		require.Error(t, err)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	})

	t.Run("enforces read-only CRDVerbPolicy", func(t *testing.T) {
		svcRO := NewEnvironmentService(c, k8s, nil, nil, NewStreamLimiter(250, 20), logger, audit).(*EnvironmentService)
		svcRO.allowedCRDVerbs = CRDVerbPolicy{"get": true, "list": true}
		_, err := svcRO.WakeEnvironment(ctx, connect.NewRequest(&pb.WakeEnvironmentRequest{
			Namespace: "default",
			Name:      "hibernated-env",
		}))
		require.Error(t, err)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	})

	t.Run("already awake env returns awake without mutating", func(t *testing.T) {
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "awake-env",
				Namespace: "default",
			},
			Status: v1alpha1.EnvironmentStatus{Phase: v1alpha1.PhaseRunning},
		}
		require.NoError(t, c.Create(ctx, env))

		resp, err := svc.WakeEnvironment(ctx, connect.NewRequest(&pb.WakeEnvironmentRequest{
			Namespace: "default",
			Name:      "awake-env",
		}))
		require.NoError(t, err)
		assert.Equal(t, "awake", resp.Msg.Status)
		assert.False(t, resp.Msg.Deduplicated)
	})

	t.Run("rejects PreviewGroup-attached hibernated env", func(t *testing.T) {
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pg-env",
				Namespace: "default",
				Annotations: map[string]string{
					metrics.AnnotationHibernated:                "true",
					previewgroup.AnnotationAttachedPreviewGroup: "my-group",
				},
			},
		}
		require.NoError(t, c.Create(ctx, env))

		_, err := svc.WakeEnvironment(ctx, connect.NewRequest(&pb.WakeEnvironmentRequest{
			Namespace: "default",
			Name:      "pg-env",
		}))
		require.Error(t, err)
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	})

	t.Run("wakes hibernated env and deduplicates within cooldown", func(t *testing.T) {
		now := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
		es := svc.(*EnvironmentService)
		es.wakeTracker = newWakeCooldownTracker(15*time.Second, 16, func() time.Time { return now })

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "hibernated-env",
				Namespace: "default",
				UID:       "uid-123",
				Annotations: map[string]string{
					metrics.AnnotationHibernated:   "true",
					metrics.AnnotationHibernatedAt: now.Add(-10 * time.Minute).Format(time.RFC3339),
				},
			},
		}
		require.NoError(t, c.Create(ctx, env))

		resp, err := svc.WakeEnvironment(ctx, connect.NewRequest(&pb.WakeEnvironmentRequest{
			Namespace: "default",
			Name:      "hibernated-env",
		}))
		require.NoError(t, err)
		assert.Equal(t, "waking", resp.Msg.Status)
		assert.False(t, resp.Msg.Deduplicated)

		var updated v1alpha1.Environment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "hibernated-env", Namespace: "default"}, &updated))
		assert.Empty(t, updated.Annotations[metrics.AnnotationHibernated])
		assert.NotEmpty(t, updated.Annotations[metrics.AnnotationLastTrafficAt])

		// Simulate re-hibernation marker on same UID/hibernatedAt inside cooldown: returns deduplicated.
		updated.Annotations[metrics.AnnotationHibernated] = "true"
		updated.Annotations[metrics.AnnotationHibernatedAt] = now.Add(-10 * time.Minute).Format(time.RFC3339)
		require.NoError(t, c.Update(ctx, &updated))

		resp2, err := svc.WakeEnvironment(ctx, connect.NewRequest(&pb.WakeEnvironmentRequest{
			Namespace: "default",
			Name:      "hibernated-env",
		}))
		require.NoError(t, err)
		assert.Equal(t, "waking", resp2.Msg.Status)
		assert.True(t, resp2.Msg.Deduplicated)
	})
}
