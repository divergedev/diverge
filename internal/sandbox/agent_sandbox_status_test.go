//go:build !no_sandbox

package sandbox

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
	pkgsandbox "github.com/divergedev/diverge/pkg/sandbox"
)

type trackingReadCloser struct {
	io.Reader
	closed bool
}

func (t *trackingReadCloser) Close() error {
	t.closed = true
	return nil
}

func TestAgentSandboxProvider_StatusConditionsAndPodDetails(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-status-1",
			Namespace: "default",
		},
	}

	// 1. SandboxClaim not found -> Pending, Ready=false
	emptyClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	provider := NewAgentSandboxProvider(emptyClient, nil, scheme)

	st, err := provider.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "sb-claim-task-status-1", st.ClaimName)
	assert.Equal(t, "Pending", st.Phase)
	assert.False(t, st.Ready)
	assert.Equal(t, "SandboxClaim not found", st.Message)

	// 2. SandboxClaim with Ready=False condition and Pod details
	claimNotReady := &unstructured.Unstructured{}
	claimNotReady.SetGroupVersionKind(sandboxClaimGVK)
	claimNotReady.SetName("sb-claim-task-status-1")
	claimNotReady.SetNamespace("default")
	claimNotReady.Object["status"] = map[string]interface{}{
		"podName": "sandbox-pod-1",
		"podIP":   "10.244.0.15",
		"phase":   "Bound",
		"conditions": []interface{}{
			map[string]interface{}{
				"type":   "Ready",
				"status": "False",
			},
		},
	}

	clientNotReady := fake.NewClientBuilder().WithScheme(scheme).WithObjects(claimNotReady).Build()
	providerNotReady := NewAgentSandboxProvider(clientNotReady, nil, scheme)

	st, err = providerNotReady.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "sb-claim-task-status-1", st.ClaimName)
	assert.Equal(t, "sandbox-pod-1", st.PodName)
	assert.Equal(t, "10.244.0.15", st.PodIP)
	assert.Equal(t, "Bound", st.Phase)
	assert.False(t, st.Ready)
	assert.Equal(t, "Sandbox phase: Bound", st.Message)

	// 3. SandboxClaim with Ready=True condition and empty phase (defaults to Pending)
	claimReady := &unstructured.Unstructured{}
	claimReady.SetGroupVersionKind(sandboxClaimGVK)
	claimReady.SetName("sb-claim-task-status-1")
	claimReady.SetNamespace("default")
	claimReady.Object["status"] = map[string]interface{}{
		"podName": "sandbox-pod-ready",
		"podIP":   "10.244.0.99",
		"phase":   "Running",
		"conditions": []interface{}{
			map[string]interface{}{
				"type":   "Initialized",
				"status": "True",
			},
			map[string]interface{}{
				"type":   "Ready",
				"status": "True",
			},
		},
	}

	clientReady := fake.NewClientBuilder().WithScheme(scheme).WithObjects(claimReady).Build()
	providerReady := NewAgentSandboxProvider(clientReady, nil, scheme)

	st, err = providerReady.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "sandbox-pod-ready", st.PodName)
	assert.Equal(t, "10.244.0.99", st.PodIP)
	assert.Equal(t, "Running", st.Phase)
	assert.True(t, st.Ready)
	assert.Equal(t, "Sandbox phase: Running", st.Message)

	// 4. StreamLogs fallback when clientset is nil and pod is scheduled
	rc, err := providerReady.StreamLogs(ctx, task, pkgsandbox.LogOptions{Follow: true})
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	assert.Contains(t, string(data), "clientset not available")
	require.NoError(t, rc.Close())

	// 5. StreamLogs error when podName is empty
	_, err = provider.StreamLogs(ctx, task, pkgsandbox.LogOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sandbox pod not yet scheduled")
}

func TestCancelableReadCloser_Close(t *testing.T) {
	canceled := false
	inner := &trackingReadCloser{Reader: bytes.NewBufferString("log line\n")}
	crc := &cancelableReadCloser{
		ReadCloser: inner,
		cancel: func() {
			canceled = true
		},
	}

	buf, err := io.ReadAll(crc)
	require.NoError(t, err)
	assert.Equal(t, "log line\n", string(buf))

	require.NoError(t, crc.Close())
	assert.True(t, canceled, "cancel function must be called on Close()")
	assert.True(t, inner.closed, "underlying ReadCloser must be closed on Close()")
}

func TestAgentSandboxProvider_V1Beta1StatusAndSandboxContainer(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-v1beta1-1",
			Namespace: "factory-sandboxes",
		},
	}

	makeClaim := func(sandboxName string, podIPs []interface{}) *unstructured.Unstructured {
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(sandboxClaimGVK)
		claim.SetName("sb-claim-task-v1beta1-1")
		claim.SetNamespace("factory-sandboxes")
		claim.Object["status"] = map[string]interface{}{
			"sandbox": map[string]interface{}{
				"name":        sandboxName,
				"podIPs":      podIPs,
				"serviceFQDN": "sb-claim-task-v1beta1-1.factory-sandboxes.svc.cluster.local",
			},
			"conditions": []interface{}{
				map[string]interface{}{
					"type":   "Ready",
					"status": "True",
				},
			},
		}
		return claim
	}

	// 1. v1beta1 SandboxClaim with Running pod named via status.sandbox.name
	runningPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sb-v1beta1-pod",
			Namespace: "factory-sandboxes",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "sandbox"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.20.30.40",
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	cRunning := fake.NewClientBuilder().WithScheme(scheme).WithObjects(makeClaim("sb-v1beta1-pod", []interface{}{"10.20.30.40"}), runningPod).Build()
	pRunning := NewAgentSandboxProvider(cRunning, nil, scheme)

	st, err := pRunning.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "sb-v1beta1-pod", st.PodName)
	assert.Equal(t, "10.20.30.40", st.PodIP)
	assert.Equal(t, "Running", st.Phase)
	assert.True(t, st.Ready)
	assert.Equal(t, "Sandbox pod phase: Running", st.Message)
	assert.Equal(t, "sandbox", selectAgentContainerName(runningPod))

	// 1b. Phase-less v1beta1 SandboxClaim with Ready=True but Running Pod with PodReady=False -> Ready=false
	unreadyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sb-v1beta1-pod-unready",
			Namespace: "factory-sandboxes",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "sandbox"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.20.30.41",
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse},
			},
		},
	}
	cUnready := fake.NewClientBuilder().WithScheme(scheme).WithObjects(makeClaim("sb-v1beta1-pod-unready", []interface{}{"10.20.30.41"}), unreadyPod).Build()
	pUnready := NewAgentSandboxProvider(cUnready, nil, scheme)

	st, err = pUnready.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "sb-v1beta1-pod-unready", st.PodName)
	assert.Equal(t, "Running", st.Phase)
	assert.False(t, st.Ready)

	// 2. Succeeded pod with "sandbox" container and termination summary JSON
	succeededPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sb-v1beta1-pod",
			Namespace: "factory-sandboxes",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "sandbox",
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 0,
							Reason:   "Completed",
							Message:  `{"patchSha256":"p-sha","metaSha256":"m-sha"}`,
						},
					},
				},
			},
		},
	}
	cSucceeded := fake.NewClientBuilder().WithScheme(scheme).WithObjects(makeClaim("sb-v1beta1-pod", nil), succeededPod).Build()
	pSucceeded := NewAgentSandboxProvider(cSucceeded, nil, scheme)

	st, err = pSucceeded.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "Succeeded", st.Phase)
	assert.False(t, st.Ready)
	require.NotNil(t, st.ExitCode)
	assert.Equal(t, int32(0), *st.ExitCode)
	assert.Equal(t, "Completed", st.TerminationReason)
	assert.Equal(t, "p-sha", st.PatchSHA256)
	assert.Equal(t, "m-sha", st.MetaSHA256)

	// 3. Label-selector fallback when status.sandbox.name does not match the warmpool Pod name,
	// and PodFailed with non-zero "sandbox" container exit.
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "warmpool-pod-99",
			Namespace: "factory-sandboxes",
			Labels: map[string]string{
				"divergedev.com/agent-task": pkgauth.TaskLabelValue(task.Name),
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			PodIP: "10.20.30.55",
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "sandbox",
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 1,
							Reason:   "Error",
						},
					},
				},
			},
		},
	}
	cFailed := fake.NewClientBuilder().WithScheme(scheme).WithObjects(makeClaim("sb-sandbox-wrapper", nil), failedPod).Build()
	pFailed := NewAgentSandboxProvider(cFailed, nil, scheme)

	st, err = pFailed.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "warmpool-pod-99", st.PodName)
	assert.Equal(t, "10.20.30.55", st.PodIP)
	assert.Equal(t, "Failed", st.Phase)
	assert.False(t, st.Ready)
	require.NotNil(t, st.ExitCode)
	assert.Equal(t, int32(1), *st.ExitCode)
	assert.Equal(t, "Error", st.TerminationReason)

	// 4. PushModeNone cross-informer skew guard: if SandboxClaim reports phase=Succeeded
	// while the cached Pod has not yet recorded ContainerStateTerminated, Status holds
	// Phase=Running until termination summary (patchSha256) is observable.
	pushNoneTask := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-v1beta1-1",
			Namespace: "factory-sandboxes",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Repository: v1alpha1.AgentTaskRepository{
				PushMode: v1alpha1.AgentTaskPushModeNone,
			},
		},
	}
	skewedClaim := makeClaim("sb-v1beta1-pod", []interface{}{"10.20.30.40"})
	skewedClaim.Object["status"].(map[string]interface{})["phase"] = "Succeeded"
	cSkewed := fake.NewClientBuilder().WithScheme(scheme).WithObjects(skewedClaim, runningPod).Build()
	pSkewed := NewAgentSandboxProvider(cSkewed, nil, scheme)

	st, err = pSkewed.Status(ctx, pushNoneTask)
	require.NoError(t, err)
	assert.Equal(t, "Running", st.Phase)

	cResolved := fake.NewClientBuilder().WithScheme(scheme).WithObjects(skewedClaim, succeededPod).Build()
	pResolved := NewAgentSandboxProvider(cResolved, nil, scheme)
	st, err = pResolved.Status(ctx, pushNoneTask)
	require.NoError(t, err)
	assert.Equal(t, "Succeeded", st.Phase)
	assert.Equal(t, "p-sha", st.PatchSHA256)
}
