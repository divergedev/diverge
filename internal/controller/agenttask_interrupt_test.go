package controller

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/pkg/registry"
	pkgsandbox "github.com/divergedev/diverge/pkg/sandbox"
)

type fakeInterruptProvider struct {
	status           *pkgsandbox.SandboxStatus
	interruptCalls   []v1alpha1.AgentTaskInterruptMode
	releaseHoldCalls int
	teardownCalls    int
	releaseHoldErr   error
	teardownErr      error
}

func (f *fakeInterruptProvider) Provision(_ context.Context, _ *v1alpha1.AgentTask) (*pkgsandbox.SandboxResult, error) {
	return &pkgsandbox.SandboxResult{ClaimName: "sb-1", PodName: "pod-1", Ready: true}, nil
}
func (f *fakeInterruptProvider) Teardown(_ context.Context, _ *v1alpha1.AgentTask) error {
	f.teardownCalls++
	return f.teardownErr
}
func (f *fakeInterruptProvider) Status(_ context.Context, _ *v1alpha1.AgentTask) (*pkgsandbox.SandboxStatus, error) {
	return f.status, nil
}
func (f *fakeInterruptProvider) StreamLogs(_ context.Context, _ *v1alpha1.AgentTask, _ pkgsandbox.LogOptions) (io.ReadCloser, error) {
	return nil, nil
}
func (f *fakeInterruptProvider) Interrupt(_ context.Context, _ *v1alpha1.AgentTask, mode v1alpha1.AgentTaskInterruptMode) error {
	f.interruptCalls = append(f.interruptCalls, mode)
	return nil
}
func (f *fakeInterruptProvider) ReleaseInterruptHold(_ context.Context, _ *v1alpha1.AgentTask) error {
	f.releaseHoldCalls++
	return f.releaseHoldErr
}

func withTempSandboxProvider(t *testing.T, name string, prov pkgsandbox.SandboxProvider) {
	t.Helper()
	// Override registry entry if present, otherwise register.
	old := pkgsandbox.Providers
	reg := registry.New[pkgsandbox.SandboxProvider]("sandbox")
	reg.Register(name, registry.Provider[pkgsandbox.SandboxProvider]{
		Create: func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) { return prov, nil },
	})
	pkgsandbox.Providers = reg
	t.Cleanup(func() { pkgsandbox.Providers = old })
}

func TestAgentTaskReconciler_DeclarativeInterruptCheckpointAndTerminate(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	t.Run("checkpoint transitions Active -> Pausing -> Checkpointed and persists digest", func(t *testing.T) {
		prov := &fakeInterruptProvider{
			status: &pkgsandbox.SandboxStatus{ClaimName: "sb-1", PodName: "pod-1", Phase: "Running", Ready: true},
		}
		withTempSandboxProvider(t, "fake-chk", prov)

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Name: "task-int-1", Namespace: "default", Finalizers: []string{agentTaskFinalizer}},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Test checkpoint",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Interrupt:         v1alpha1.AgentTaskInterruptCheckpoint,
				Sandbox:           v1alpha1.AgentTaskSandbox{Provider: "fake-chk"},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhaseActive, SandboxPodName: "pod-1"},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(task).WithObjects(task).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}

		// Step 1: initiates Interrupt(checkpoint) and enters Pausing.
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.NoError(t, err)
		assert.True(t, res.RequeueAfter > 0)
		assert.Equal(t, []v1alpha1.AgentTaskInterruptMode{v1alpha1.AgentTaskInterruptCheckpoint}, prov.interruptCalls)

		got := &v1alpha1.AgentTask{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: task.Name, Namespace: task.Namespace}, got))
		assert.Equal(t, v1alpha1.AgentTaskPhasePausing, got.Status.Phase)

		// Step 2: container exits 143 with checkpointSha256 -> Checkpointed, hold released, torn down.
		exit143 := int32(143)
		prov.status = &pkgsandbox.SandboxStatus{
			ClaimName:        "sb-1",
			PodName:          "pod-1",
			Phase:            "Failed",
			ExitCode:         &exit143,
			Interrupted:      true,
			CheckpointSHA256: "abc123def456",
		}
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.NoError(t, err)

		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: task.Name, Namespace: task.Namespace}, got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseCheckpointed, got.Status.Phase)
		require.NotNil(t, got.Status.Artifacts)
		assert.Equal(t, "abc123def456", got.Status.Artifacts.CheckpointSHA256)
		assert.NotNil(t, got.Status.CompletionTime)
		assert.Equal(t, 1, prov.releaseHoldCalls)
		assert.Equal(t, 1, prov.teardownCalls)
	})

	t.Run("checkpoint with clean Succeeded+patchSha256 resolves to Completed", func(t *testing.T) {
		exit0 := int32(0)
		prov := &fakeInterruptProvider{
			status: &pkgsandbox.SandboxStatus{
				ClaimName:   "sb-2",
				PodName:     "pod-2",
				Phase:       "Succeeded",
				ExitCode:    &exit0,
				Interrupted: false,
				PatchSHA256: "patch-sha-ok",
			},
		}
		withTempSandboxProvider(t, "fake-chk-clean", prov)

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Name: "task-int-2", Namespace: "default", Finalizers: []string{agentTaskFinalizer}},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Test clean completion race",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Interrupt:         v1alpha1.AgentTaskInterruptCheckpoint,
				Sandbox:           v1alpha1.AgentTaskSandbox{Provider: "fake-chk-clean"},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhaseActive},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(task).WithObjects(task).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.NoError(t, err)

		got := &v1alpha1.AgentTask{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: task.Name, Namespace: task.Namespace}, got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseCompleted, got.Status.Phase)
		require.NotNil(t, got.Status.Artifacts)
		assert.Equal(t, "patch-sha-ok", got.Status.Artifacts.PatchSHA256)
		assert.Equal(t, 1, prov.releaseHoldCalls)
	})

	t.Run("terminate tears down immediately and marks Failed/Terminated", func(t *testing.T) {
		prov := &fakeInterruptProvider{}
		withTempSandboxProvider(t, "fake-term", prov)

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Name: "task-term-1", Namespace: "default", Finalizers: []string{agentTaskFinalizer}},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Test terminate",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Interrupt:         v1alpha1.AgentTaskInterruptTerminate,
				Sandbox:           v1alpha1.AgentTaskSandbox{Provider: "fake-term"},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhaseActive},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(task).WithObjects(task).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.NoError(t, err)

		got := &v1alpha1.AgentTask{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: task.Name, Namespace: task.Namespace}, got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseFailed, got.Status.Phase)
		assert.Equal(t, "Terminated", got.Status.TerminationReason)
		assert.Equal(t, 1, prov.releaseHoldCalls)
		assert.Equal(t, 1, prov.teardownCalls)
	})

	t.Run("deleting AgentTask releases interrupt hold before teardown", func(t *testing.T) {
		prov := &fakeInterruptProvider{}
		withTempSandboxProvider(t, "fake-del", prov)

		now := metav1.Now()
		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "task-del-1",
				Namespace:         "default",
				Finalizers:        []string{agentTaskFinalizer},
				DeletionTimestamp: &now,
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Test delete releases hold",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Sandbox:           v1alpha1.AgentTaskSandbox{Provider: "fake-del"},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhasePausing},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(task).WithObjects(task).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.NoError(t, err)
		assert.Equal(t, 1, prov.releaseHoldCalls)
		assert.Equal(t, 1, prov.teardownCalls)
	})

	t.Run("Pausing continues to Checkpointed even if spec.interrupt is reset to none", func(t *testing.T) {
		exit143 := int32(143)
		prov := &fakeInterruptProvider{
			status: &pkgsandbox.SandboxStatus{
				ClaimName:        "sb-p",
				PodName:          "pod-p",
				Phase:            "Failed",
				ExitCode:         &exit143,
				Interrupted:      true,
				CheckpointSHA256: "chk-after-clear",
			},
		}
		withTempSandboxProvider(t, "fake-pausing-clear", prov)

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Name: "task-pausing-clear", Namespace: "default", Finalizers: []string{agentTaskFinalizer}},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Test pausing with cleared interrupt",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Interrupt:         v1alpha1.AgentTaskInterruptNone,
				Sandbox:           v1alpha1.AgentTaskSandbox{Provider: "fake-pausing-clear"},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhasePausing, SandboxPodName: "pod-p"},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(task).WithObjects(task).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.NoError(t, err)

		got := &v1alpha1.AgentTask{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: task.Name, Namespace: task.Namespace}, got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseCheckpointed, got.Status.Phase)
		require.NotNil(t, got.Status.Artifacts)
		assert.Equal(t, "chk-after-clear", got.Status.Artifacts.CheckpointSHA256)
		assert.Equal(t, 1, prov.releaseHoldCalls)
		assert.Equal(t, 1, prov.teardownCalls)
	})

	t.Run("unassigned claim tears down immediately as Checkpointed", func(t *testing.T) {
		prov := &fakeInterruptProvider{
			status: &pkgsandbox.SandboxStatus{
				ClaimName: "sb-unassigned",
				PodName:   "",
				Phase:     "Pending",
				Message:   "Waiting for sandbox assignment",
			},
		}
		withTempSandboxProvider(t, "fake-unassigned", prov)

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Name: "task-unassigned", Namespace: "default", Finalizers: []string{agentTaskFinalizer}},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Test unassigned claim",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Interrupt:         v1alpha1.AgentTaskInterruptCheckpoint,
				Sandbox:           v1alpha1.AgentTaskSandbox{Provider: "fake-unassigned"},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhaseProvisioning},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(task).WithObjects(task).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.NoError(t, err)

		got := &v1alpha1.AgentTask{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: task.Name, Namespace: task.Namespace}, got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseCheckpointed, got.Status.Phase)
		assert.Empty(t, prov.interruptCalls)
		assert.Equal(t, 1, prov.teardownCalls)
	})

	t.Run("terminal Checkpointed retries failed hold release and teardown", func(t *testing.T) {
		exit143 := int32(143)
		prov := &fakeInterruptProvider{
			status: &pkgsandbox.SandboxStatus{
				ClaimName:   "sb-retry",
				PodName:     "pod-retry",
				Phase:       "Failed",
				ExitCode:    &exit143,
				Interrupted: true,
			},
			releaseHoldErr: assert.AnError,
		}
		withTempSandboxProvider(t, "fake-retry", prov)

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Name: "task-retry-cleanup", Namespace: "default", Finalizers: []string{agentTaskFinalizer}},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Test retryable cleanup",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Interrupt:         v1alpha1.AgentTaskInterruptCheckpoint,
				Sandbox:           v1alpha1.AgentTaskSandbox{Provider: "fake-retry"},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhasePausing, SandboxPodName: "pod-retry"},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(task).WithObjects(task).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}

		// First reconcile writes Checkpointed then fails ReleaseInterruptHold.
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.Error(t, err)
		assert.Equal(t, 1, prov.releaseHoldCalls)
		assert.Equal(t, 0, prov.teardownCalls)

		// Second reconcile enters terminal guard and retries ReleaseInterruptHold + Teardown.
		prov.releaseHoldErr = nil
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: task.Name, Namespace: task.Namespace}})
		require.NoError(t, err)
		assert.Equal(t, 2, prov.releaseHoldCalls)
		assert.Equal(t, 1, prov.teardownCalls)
	})
}
