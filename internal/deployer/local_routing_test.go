package deployer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/divergedev/diverge/api/v1alpha1"
)

type stubDeployer struct {
	deployCalls   int
	teardownCalls int
	statusCalls   int
}

func (s *stubDeployer) Deploy(context.Context, *v1alpha1.Environment) error {
	s.deployCalls++
	return nil
}

func (s *stubDeployer) Teardown(context.Context, *v1alpha1.Environment) error {
	s.teardownCalls++
	return nil
}

func (s *stubDeployer) Status(context.Context, *v1alpha1.Environment) ([]ServiceStatus, error) {
	s.statusCalls++
	return []ServiceStatus{{Name: "stub", Health: "Healthy"}}, nil
}

func TestLocalRoutingDeployer_Routing(t *testing.T) {
	ctx := context.Background()

	t.Run("routes tunnel environment to Local", func(t *testing.T) {
		primary := &stubDeployer{}
		local := &stubDeployer{}
		d := &LocalRoutingDeployer{Primary: primary, Local: local}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-1", Namespace: "apps"},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "api",
					Port:        8080,
					Tunnel:      true,
				},
			},
		}

		require.NoError(t, d.Deploy(ctx, env))
		statuses, err := d.Status(ctx, env)
		require.NoError(t, err)
		require.Len(t, statuses, 1)
		require.NoError(t, d.Teardown(ctx, env))

		assert.Equal(t, 1, local.deployCalls)
		assert.Equal(t, 1, local.statusCalls)
		assert.Equal(t, 1, local.teardownCalls)
		assert.Zero(t, primary.deployCalls)
		assert.Zero(t, primary.statusCalls)
		assert.Zero(t, primary.teardownCalls)
	})

	t.Run("routes static endpoint environment to Local", func(t *testing.T) {
		primary := &stubDeployer{}
		local := &stubDeployer{}
		d := &LocalRoutingDeployer{Primary: primary, Local: local}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-2", Namespace: "apps"},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "api",
					Port:        8080,
					Endpoint:    "100.64.0.1:8080",
				},
			},
		}

		require.NoError(t, d.Deploy(ctx, env))
		assert.Equal(t, 1, local.deployCalls)
		assert.Zero(t, primary.deployCalls)
	})

	t.Run("routes image environment to Primary", func(t *testing.T) {
		primary := &stubDeployer{}
		local := &stubDeployer{}
		d := &LocalRoutingDeployer{Primary: primary, Local: local}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-3", Namespace: "apps"},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "api",
					Port:        8080,
					Image:       "ghcr.io/example/api:pr-1",
				},
			},
		}

		require.NoError(t, d.Deploy(ctx, env))
		_, err := d.Status(ctx, env)
		require.NoError(t, err)
		require.NoError(t, d.Teardown(ctx, env))

		assert.Equal(t, 1, primary.deployCalls)
		assert.Equal(t, 1, primary.statusCalls)
		assert.Equal(t, 1, primary.teardownCalls)
		assert.Zero(t, local.deployCalls)
	})

	t.Run("handles nil Primary safely", func(t *testing.T) {
		d := &LocalRoutingDeployer{Local: &stubDeployer{}}
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-4", Namespace: "apps"},
		}
		require.NoError(t, d.Deploy(ctx, env))
		statuses, err := d.Status(ctx, env)
		require.NoError(t, err)
		assert.Empty(t, statuses)
		require.NoError(t, d.Teardown(ctx, env))
	})
}
