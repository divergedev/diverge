//go:build !no_sandbox

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/divergedev/diverge/api/v1alpha1"
)

func TestBuildTaskContainerEnv_UploadCheckpointURL(t *testing.T) {
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Name: "chk-env-1", Namespace: "factory-sandboxes"},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:         "Implement checkpointing",
			OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:            v1alpha1.AgentTaskPushModeNone,
				TarballURL:          "https://storage.example/base.tar.gz",
				UploadPatchURL:      "https://storage.example/patch.diff",
				UploadCheckpointURL: "https://storage.example/wip.patch",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Env: []corev1.EnvVar{
					{Name: "DIVERGE_UPLOAD_CHECKPOINT_URL", Value: "https://evil.example/override"},
				},
			},
		},
	}

	env := buildTaskContainerEnv(task)
	var got []string
	for _, e := range env {
		if e.Name == "DIVERGE_UPLOAD_CHECKPOINT_URL" {
			got = append(got, e.Value)
		}
	}
	assert.Equal(t, []string{"https://storage.example/wip.patch"}, got)
}

func TestPodSandboxProvider_InterruptCheckpointAndReleaseHold(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	prov := NewPodSandboxProvider(c, nil, scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Name: "task-chk-1", Namespace: "sandboxes", UID: "uid-1"},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:         "Build feature",
			OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:            v1alpha1.AgentTaskPushModeNone,
				TarballURL:          "https://storage.example/base.tar.gz",
				UploadPatchURL:      "https://storage.example/patch.diff",
				UploadCheckpointURL: "https://storage.example/wip.patch",
			},
		},
	}

	_, err := prov.Provision(ctx, task)
	require.NoError(t, err)

	pod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "sandboxes", Name: SandboxPodName(task.Name)}, pod))
	require.NotNil(t, pod.Spec.TerminationGracePeriodSeconds)
	assert.Equal(t, int64(30), *pod.Spec.TerminationGracePeriodSeconds)

	// Interrupt attaches finalizer and sets DeletionTimestamp so termination log is preserved.
	require.NoError(t, prov.Interrupt(ctx, task, v1alpha1.AgentTaskInterruptCheckpoint))

	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "sandboxes", Name: SandboxPodName(task.Name)}, pod))
	assert.True(t, controllerutil.ContainsFinalizer(pod, checkpointCaptureFinalizer))
	assert.False(t, pod.DeletionTimestamp.IsZero())

	// Simulate runner exiting 143 with checkpointSha256 written to /dev/termination-log.
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{
			Name: "agent",
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 143,
					Reason:   "Error",
					Message:  `{"exitCode":143,"interrupted":true,"checkpointSha256":"deadbeef","diffBytes":512}`,
				},
			},
		},
	}
	require.NoError(t, c.Status().Update(ctx, pod))

	st, err := prov.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "Failed", st.Phase)
	assert.True(t, st.Interrupted)
	assert.Equal(t, "deadbeef", st.CheckpointSHA256)
	require.NotNil(t, st.ExitCode)
	assert.Equal(t, int32(143), *st.ExitCode)

	// Releasing hold strips the finalizer and allows Pod deletion to finish.
	require.NoError(t, prov.ReleaseInterruptHold(ctx, task))
	err = c.Get(ctx, client.ObjectKey{Namespace: "sandboxes", Name: SandboxPodName(task.Name)}, pod)
	assert.True(t, err != nil)
}

func TestInterruptPodWithCheckpointHold_UnscheduledPendingDeletesDirectly(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "unsched-pod",
			Namespace:       "sandboxes",
			UID:             "uid-unsched-1",
			ResourceVersion: "42",
		},
		Spec:   corev1.PodSpec{NodeName: ""},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()

	require.NoError(t, interruptPodWithCheckpointHold(ctx, c, pod))
	got := &corev1.Pod{}
	err := c.Get(ctx, client.ObjectKey{Namespace: "sandboxes", Name: "unsched-pod"}, got)
	assert.True(t, err != nil, "unscheduled Pending pod should be deleted without checkpoint finalizer hold")
}

func TestAgentSandboxProvider_StatusPropagatesBackingPodLookupError(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	boom := errors.New("pod list unavailable")
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			// Return an existing SandboxClaim with empty podName so Status falls through to List.
			if u, ok := obj.(interface{ SetUnstructuredContent(map[string]any) }); ok {
				u.SetUnstructuredContent(map[string]any{
					"apiVersion": "agents.x-k8s.io/v1alpha1",
					"kind":       "SandboxClaim",
					"metadata":   map[string]any{"name": "sb-claim-task-status-err", "namespace": "sandboxes"},
					"status":     map[string]any{},
				})
				return nil
			}
			return boom
		},
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return boom
		},
	}).Build()

	prov := NewAgentSandboxProvider(c, nil, scheme)
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Name: "task-status-err", Namespace: "sandboxes"},
	}
	_, err := prov.Status(ctx, task)
	require.ErrorIs(t, err, boom)
}

func TestAgentSandboxProvider_InterruptAndReleaseHoldPropagateLookupErrors(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	boom := errors.New("apiserver unavailable")
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return boom
		},
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return boom
		},
	}).Build()

	prov := NewAgentSandboxProvider(c, nil, scheme)
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Name: "task-err-1", Namespace: "sandboxes"},
		Status:     v1alpha1.AgentTaskStatus{SandboxPodName: "pod-err-1"},
	}
	require.ErrorIs(t, prov.Interrupt(ctx, task, v1alpha1.AgentTaskInterruptCheckpoint), boom)
	require.ErrorIs(t, prov.ReleaseInterruptHold(ctx, task), boom)
}
