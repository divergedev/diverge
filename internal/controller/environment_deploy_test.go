package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/deployer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReconcileDeploy_Success(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
	}
	r, _, dep, _, _ := newTestReconciler(t, env, nil, "")
	dep.deployErr = nil

	statusBase := env.DeepCopy()
	res, done, err := r.reconcileDeploy(context.Background(), env, statusBase)
	assert.Empty(t, res)
	assert.False(t, done)
	require.NoError(t, err)

	cond := meta.FindStatusCondition(env.Status.Conditions, "ServicesReady")
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
}

func TestReconcileDeploy_Failure(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
	}
	r, _, dep, _, _ := newTestReconciler(t, env, nil, "")
	dep.deployErr = errors.New("deploy failure")

	statusBase := env.DeepCopy()
	res, done, err := r.reconcileDeploy(context.Background(), env, statusBase)
	assert.Empty(t, res)
	assert.True(t, done)
	require.Error(t, err)

	cond := meta.FindStatusCondition(env.Status.Conditions, "ServicesReady")
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "DeployFailed", cond.Reason)
}

func TestReconcileDeploy_NilDeployer(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
	}
	r, _, _, _, _ := newTestReconciler(t, env, nil, "")
	r.Deployer = nil

	statusBase := env.DeepCopy()
	res, done, err := r.reconcileDeploy(context.Background(), env, statusBase)
	assert.Empty(t, res)
	assert.False(t, done)
	require.NoError(t, err)

	cond := meta.FindStatusCondition(env.Status.Conditions, "ServicesReady")
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
}

func TestReconcileDeploy_WaitForServicesReady(t *testing.T) {
	t.Run("stays Deploying while Progressing with ImagePullBackOff", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
		}
		r, _, dep, _, _ := newTestReconciler(t, env, nil, "")
		r.WaitForServicesReady = true
		dep.status = []deployer.ServiceStatus{
			{Name: "api", Health: "Progressing", Message: "api: 0/1 ready; ImagePullBackOff"},
		}

		res, done, err := r.reconcileDeploy(context.Background(), env, env.DeepCopy())
		require.NoError(t, err)
		assert.True(t, done)
		assert.Equal(t, 5*time.Second, res.RequeueAfter)
		assert.Equal(t, divergeiov1alpha1.PhaseDeploying, env.Status.Phase)

		cond := meta.FindStatusCondition(env.Status.Conditions, "ServicesReady")
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionUnknown, cond.Status)
		assert.Equal(t, "ServicesProgressing", cond.Reason)
		assert.Contains(t, cond.Message, "ImagePullBackOff")
	})

	t.Run("transitions to ready when Healthy", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
		}
		r, _, dep, _, _ := newTestReconciler(t, env, nil, "")
		r.WaitForServicesReady = true
		dep.status = []deployer.ServiceStatus{
			{Name: "api", Health: "Healthy"},
		}

		res, done, err := r.reconcileDeploy(context.Background(), env, env.DeepCopy())
		require.NoError(t, err)
		assert.False(t, done)
		assert.Empty(t, res)

		cond := meta.FindStatusCondition(env.Status.Conditions, "ServicesReady")
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, "ServicesDeployed", cond.Reason)
		assert.Equal(t, divergeiov1alpha1.PhaseRunning, derivePhase(env.Status.Conditions))
	})

	t.Run("transitions to Failed when Degraded", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
		}
		r, _, dep, _, _ := newTestReconciler(t, env, nil, "")
		r.WaitForServicesReady = true
		dep.status = []deployer.ServiceStatus{
			{Name: "api", Health: "Degraded", Message: "api: 0/1 ready; ProgressDeadlineExceeded"},
		}

		res, done, err := r.reconcileDeploy(context.Background(), env, env.DeepCopy())
		require.NoError(t, err)
		assert.True(t, done)
		assert.Empty(t, res)
		assert.Equal(t, divergeiov1alpha1.PhaseFailed, env.Status.Phase)

		cond := meta.FindStatusCondition(env.Status.Conditions, "ServicesReady")
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, "ServicesDegraded", cond.Reason)
		assert.Contains(t, cond.Message, "ProgressDeadlineExceeded")
	})

	t.Run("stays Deploying on statusErr and requeues", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
		}
		r, _, dep, _, _ := newTestReconciler(t, env, nil, "")
		r.WaitForServicesReady = true
		dep.statusErr = errors.New("apiserver timeout")

		res, done, err := r.reconcileDeploy(context.Background(), env, env.DeepCopy())
		require.NoError(t, err)
		assert.True(t, done)
		assert.Equal(t, 5*time.Second, res.RequeueAfter)
		assert.Equal(t, divergeiov1alpha1.PhaseDeploying, env.Status.Phase)

		cond := meta.FindStatusCondition(env.Status.Conditions, "ServicesReady")
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionUnknown, cond.Status)
		assert.Equal(t, "StatusCheckFailed", cond.Reason)
		assert.Contains(t, cond.Message, "apiserver timeout")
	})

	t.Run("disabled WaitForServicesReady skips status check", func(t *testing.T) {
		env := &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
		}
		r, _, dep, _, _ := newTestReconciler(t, env, nil, "")
		r.WaitForServicesReady = false
		dep.status = []deployer.ServiceStatus{
			{Name: "api", Health: "Degraded", Message: "should be ignored"},
		}

		res, done, err := r.reconcileDeploy(context.Background(), env, env.DeepCopy())
		require.NoError(t, err)
		assert.False(t, done)
		assert.Empty(t, res)

		cond := meta.FindStatusCondition(env.Status.Conditions, "ServicesReady")
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
	})
}
