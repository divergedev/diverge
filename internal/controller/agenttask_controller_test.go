package controller

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/events"
	_ "github.com/divergedev/diverge/internal/sandbox"
	"github.com/divergedev/diverge/pkg/auth"
	"github.com/divergedev/diverge/pkg/registry"
	pkgsandbox "github.com/divergedev/diverge/pkg/sandbox"
)

type mockToken struct{}

func (m *mockToken) ID() string                 { return "test-id" }
func (m *mockToken) Serialize() ([]byte, error) { return []byte("dummy-token"), nil }
func (m *mockToken) Caveats() []auth.Caveat     { return nil }

type mockTokenMinter struct {
	minted bool
}

func (m *mockTokenMinter) Mint(_ context.Context, _ auth.Claims) (auth.Token, error) {
	m.minted = true
	return &mockToken{}, nil
}

type trackingTaskNotifier struct {
	transitions []string
}

func (n *trackingTaskNotifier) NotifyPhaseChange(_ context.Context, _ *v1alpha1.AgentTask, oldPhase, newPhase v1alpha1.AgentTaskPhase) error {
	n.transitions = append(n.transitions, string(oldPhase)+"->"+string(newPhase))
	return nil
}

type trackingLifecycleHook struct {
	preProvision  bool
	postProvision bool
	preTeardown   bool
}

func (h *trackingLifecycleHook) PreProvision(_ context.Context, _ *v1alpha1.AgentTask) error {
	h.preProvision = true
	return nil
}

func (h *trackingLifecycleHook) PostProvision(_ context.Context, _ *v1alpha1.AgentTask, _ *pkgsandbox.SandboxResult) error {
	h.postProvision = true
	return nil
}

func (h *trackingLifecycleHook) PreTeardown(_ context.Context, _ *v1alpha1.AgentTask) error {
	h.preTeardown = true
	return nil
}

func TestAgentTaskReconcilerLifecycle(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-test-1",
			Namespace: "default",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Build a healthcheck",
			Repository: v1alpha1.AgentTaskRepository{
				URL: "https://github.com/org/repo",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "noop",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()

	minter := &mockTokenMinter{}
	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: pkgsandbox.Providers,
		TokenMinter:     minter,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-test-1"}}

	// Step 1: Adds finalizer
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	updatedTask := &v1alpha1.AgentTask{}
	err = fakeClient.Get(ctx, req.NamespacedName, updatedTask)
	require.NoError(t, err)
	assert.Contains(t, updatedTask.Finalizers, agentTaskFinalizer)

	// Step 2: Provisions sandbox
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.True(t, minter.minted)

	err = fakeClient.Get(ctx, req.NamespacedName, updatedTask)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.AgentTaskPhaseActive, updatedTask.Status.Phase)
	assert.Equal(t, "noop-claim-task-test-1", updatedTask.Status.SandboxClaimRef)
	assert.Equal(t, "noop-pod-task-test-1", updatedTask.Status.SandboxPodName)

	secret := &corev1.Secret{}
	err = fakeClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "task-test-1-token"}, secret)
	require.NoError(t, err)
	assert.Equal(t, []byte("dummy-token"), secret.Data["token"])

	// Step 3: Suspended spec pauses execution
	updatedTask.Spec.Suspended = true
	err = fakeClient.Update(ctx, updatedTask)
	require.NoError(t, err)

	res, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.True(t, res.IsZero())

	err = fakeClient.Get(ctx, req.NamespacedName, updatedTask)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.AgentTaskPhasePaused, updatedTask.Status.Phase)

	// Step 3b: Un-suspending transitions Paused -> Active
	updatedTask.Spec.Suspended = false
	err = fakeClient.Update(ctx, updatedTask)
	require.NoError(t, err)

	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)

	err = fakeClient.Get(ctx, req.NamespacedName, updatedTask)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.AgentTaskPhaseActive, updatedTask.Status.Phase)

	// Step 4: Deletion triggers teardown and clears finalizer
	err = fakeClient.Delete(ctx, updatedTask)
	require.NoError(t, err)

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	err = fakeClient.Get(ctx, req.NamespacedName, updatedTask)
	assert.True(t, apierrors.IsNotFound(err))
}

func TestAgentTaskReconcilerWithDecoupledInterfaces(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-decoupled",
			Namespace: "default",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Test decoupled interfaces",
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "noop",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()

	minter := &mockTokenMinter{}
	memStore := auth.NewInMemoryTokenStore()
	notifier := &trackingTaskNotifier{}
	hooks := &trackingLifecycleHook{}

	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: pkgsandbox.Providers,
		TokenMinter:     minter,
		TokenStore:      memStore,
		Notifier:        notifier,
		LifecycleHook:   hooks,
		FeatureGate:     &StaticFeatureGate{Enabled: true},
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-decoupled"}}

	// 1. Add finalizer
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	// 2. Provision with hooks & in-memory token store
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	assert.True(t, hooks.preProvision)
	assert.True(t, hooks.postProvision)

	// Check token stored in in-memory store rather than k8s secret
	tok, err := memStore.GetToken(ctx, "task-decoupled", "default")
	require.NoError(t, err)
	assert.Equal(t, []byte("dummy-token"), tok)

	assert.Contains(t, notifier.transitions, "->Active")

	// 3. Dynamic Feature Gate Check: disable feature gate
	reconciler.FeatureGate = &StaticFeatureGate{Enabled: false}
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	updatedTask := &v1alpha1.AgentTask{}
	err = fakeClient.Get(ctx, req.NamespacedName, updatedTask)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.AgentTaskPhasePaused, updatedTask.Status.Phase)
	assert.Contains(t, updatedTask.Status.Message, "feature gate 'agent_sandbox' is disabled")

	// 4. Teardown triggers PreTeardown hook and deletes token from store
	err = fakeClient.Delete(ctx, updatedTask)
	require.NoError(t, err)

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	assert.True(t, hooks.preTeardown)
	_, err = memStore.GetToken(ctx, "task-decoupled", "default")
	assert.ErrorIs(t, err, auth.ErrTokenNotFound)
}

func TestAgentTaskReconcilerUnknownProviderFailsClosed(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-unknown-provider",
			Namespace:  "default",
			Finalizers: []string{agentTaskFinalizer},
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Build a healthcheck",
			Repository: v1alpha1.AgentTaskRepository{
				URL: "https://github.com/org/repo",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "unregistered-provider",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()

	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: pkgsandbox.Providers,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-unknown-provider"}}
	_, err := reconciler.Reconcile(ctx, req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unregistered-provider")

	updatedTask := &v1alpha1.AgentTask{}
	err = fakeClient.Get(ctx, req.NamespacedName, updatedTask)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.AgentTaskPhaseFailed, updatedTask.Status.Phase)
	assert.Contains(t, updatedTask.Status.Message, "unregistered-provider")
}

type flakySandboxProvider struct {
	failFirst bool
	attempts  int
	tornDown  bool
}

func (f *flakySandboxProvider) Provision(_ context.Context, task *v1alpha1.AgentTask) (*pkgsandbox.SandboxResult, error) {
	f.attempts++
	if f.failFirst && f.attempts == 1 {
		return nil, assert.AnError
	}
	return &pkgsandbox.SandboxResult{
		ClaimName: "claim-" + task.Name,
		PodName:   "pod-" + task.Name,
		PodIP:     "10.0.0.42",
		Ready:     true,
		Message:   "Ready",
	}, nil
}

func (f *flakySandboxProvider) Teardown(_ context.Context, _ *v1alpha1.AgentTask) error {
	f.tornDown = true
	return nil
}

func (f *flakySandboxProvider) Status(_ context.Context, task *v1alpha1.AgentTask) (*pkgsandbox.SandboxStatus, error) {
	return &pkgsandbox.SandboxStatus{
		ClaimName: "claim-" + task.Name,
		PodName:   "pod-" + task.Name,
		PodIP:     "10.0.0.42",
		Phase:     "Running",
		Ready:     true,
	}, nil
}

func (f *flakySandboxProvider) StreamLogs(_ context.Context, _ *v1alpha1.AgentTask, _ pkgsandbox.LogOptions) (io.ReadCloser, error) {
	return nil, nil
}

func TestAgentTaskReconcilerBudgetTimeoutAndTransientRetry(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	reg := registry.New[pkgsandbox.SandboxProvider]("sandbox")
	flaky := &flakySandboxProvider{failFirst: true}
	reg.Register("flaky", registry.Provider[pkgsandbox.SandboxProvider]{
		Create: func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) {
			return flaky, nil
		},
	})

	rootKey := []byte("0123456789abcdef0123456789abcdef")
	macProvider := auth.NewMacaroonProvider(rootKey)
	memStore := auth.NewInMemoryTokenStore()

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "task-limits",
			Namespace:         "default",
			Finalizers:        []string{agentTaskFinalizer},
			CreationTimestamp: metav1.NewTime(time.Now()),
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:     "Fix memory leak",
			BudgetUSD:     "5.00",
			BudgetTokens:  100000,
			MaxIterations: 10,
			Repository: v1alpha1.AgentTaskRepository{
				URL:        "https://github.com/org/repo",
				BaseBranch: "main",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider:       "flaky",
				TimeoutSeconds: 3600,
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()

	notifier := &trackingTaskNotifier{}
	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: reg,
		TokenMinter:     macProvider,
		TokenStore:      memStore,
		Notifier:        notifier,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-limits"}}

	// 1. First Provision attempt fails transiently -> remains Pending (not terminal Failed) and requeues
	res, err := reconciler.Reconcile(ctx, req)
	require.Error(t, err)
	assert.Equal(t, 10*time.Second, res.RequeueAfter)

	updated := &v1alpha1.AgentTask{}
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhasePending, updated.Status.Phase)
	assert.Contains(t, updated.Status.Message, "retrying")

	// 2. Second Provision attempt succeeds -> transitions to Active
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhaseActive, updated.Status.Phase)
	assert.False(t, memStore.IsRevoked(ctx, "task-limits", "default"))

	// 3. Simulate CostUSD reaching BudgetUSD ($5.00 / $5.00) -> auto-pauses and revokes token
	updated.Status.CostUSD = "5.00"
	require.NoError(t, fakeClient.Status().Update(ctx, updated))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhasePaused, updated.Status.Phase)
	assert.Contains(t, updated.Status.Message, "Reached USD budget limit")
	assert.True(t, memStore.IsRevoked(ctx, "task-limits", "default"))

	// Reconciling while still over budget stays Paused (no infinite loop)
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhasePaused, updated.Status.Phase)

	// 4. Bump BudgetUSD to $10.00 -> resumes, re-mints unrevoked token with new $10.00 MaxCostUSD
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	updated.Spec.BudgetUSD = "10.00"
	require.NoError(t, fakeClient.Update(ctx, updated))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhaseActive, updated.Status.Phase)
	assert.False(t, memStore.IsRevoked(ctx, "task-limits", "default"))

	rawTok, err := memStore.GetToken(ctx, "task-limits", "default")
	require.NoError(t, err)
	_, claims, err := macProvider.VerifyAndExtract(ctx, rawTok)
	require.NoError(t, err)
	assert.InDelta(t, 10.00, claims.MaxCostUSD, 0.001)
	assert.Equal(t, "default", claims.Namespace)
	assert.Contains(t, claims.AllowedTools, "diverge_verify")

	// 5. Simulate TimeoutSeconds elapsed -> tears down sandbox, revokes token, and transitions to Failed
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	updated.Spec.Sandbox.TimeoutSeconds = 1
	updated.CreationTimestamp = metav1.NewTime(time.Now().Add(-10 * time.Second))
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[annotationActiveSince] = time.Now().UTC().Add(-10 * time.Second).Format(time.RFC3339)
	require.NoError(t, fakeClient.Update(ctx, updated))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhaseFailed, updated.Status.Phase)
	assert.Contains(t, updated.Status.Message, "timed out")
	assert.True(t, flaky.tornDown)
	assert.True(t, memStore.IsRevoked(ctx, "task-limits", "default"))
}

type failingTokenMinter struct {
	err error
}

func (f *failingTokenMinter) Mint(_ context.Context, _ auth.Claims) (auth.Token, error) {
	return nil, f.err
}

type failingSaveTokenStore struct {
	*auth.InMemoryTokenStore
	saveErr error
}

func (f *failingSaveTokenStore) SaveToken(ctx context.Context, taskID, namespace string, token []byte) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	return f.InMemoryTokenStore.SaveToken(ctx, taskID, namespace, token)
}

func TestAgentTaskReconcilerResumeStaysPausedWhenTokenMintFails(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-resume-fail",
			Namespace:  "default",
			Finalizers: []string{agentTaskFinalizer},
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Resume test",
			Suspended: false,
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "noop",
			},
		},
		Status: v1alpha1.AgentTaskStatus{
			Phase:          v1alpha1.AgentTaskPhasePaused,
			SandboxPodName: "noop-pod-task-resume-fail",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()

	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: pkgsandbox.Providers,
		TokenMinter:     &failingTokenMinter{err: assert.AnError},
		TokenStore:      auth.NewInMemoryTokenStore(),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-resume-fail"}}
	_, err := reconciler.Reconcile(ctx, req)
	require.Error(t, err)

	updated := &v1alpha1.AgentTask{}
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhasePaused, updated.Status.Phase)

	// Also verify SaveToken persistence failure keeps the task Paused
	reconciler.TokenMinter = auth.NewMacaroonProvider([]byte("0123456789abcdef0123456789abcdef"))
	reconciler.TokenStore = &failingSaveTokenStore{
		InMemoryTokenStore: auth.NewInMemoryTokenStore(),
		saveErr:            assert.AnError,
	}
	_, err = reconciler.Reconcile(ctx, req)
	require.Error(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhasePaused, updated.Status.Phase)
}

type failingRevokeTokenStore struct {
	*auth.InMemoryTokenStore
	revokeErr error
}

func (f *failingRevokeTokenStore) RevokeToken(ctx context.Context, taskID, namespace string) error {
	if f.revokeErr != nil {
		return f.revokeErr
	}
	return f.InMemoryTokenStore.RevokeToken(ctx, taskID, namespace)
}

func TestAgentTaskReconcilerPausePersistsBeforeRevokeAndRetries(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-pause-retry",
			Namespace:  "default",
			Finalizers: []string{agentTaskFinalizer},
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Pause retry test",
			Suspended: true,
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "noop",
			},
		},
		Status: v1alpha1.AgentTaskStatus{
			Phase: v1alpha1.AgentTaskPhaseActive,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()

	baseStore := auth.NewInMemoryTokenStore()
	require.NoError(t, baseStore.SaveToken(ctx, task.Name, task.Namespace, []byte("tok")))
	store := &failingRevokeTokenStore{
		InMemoryTokenStore: baseStore,
		revokeErr:          assert.AnError,
	}

	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: pkgsandbox.Providers,
		TokenStore:      store,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-pause-retry"}}

	// First reconcile: RevokeToken fails, but status is persisted as Paused before revocation
	_, err := reconciler.Reconcile(ctx, req)
	require.Error(t, err)

	updated := &v1alpha1.AgentTask{}
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	assert.Equal(t, v1alpha1.AgentTaskPhasePaused, updated.Status.Phase)
	assert.False(t, store.IsRevoked(ctx, task.Name, task.Namespace))

	// Second reconcile: already Paused, retries revocation and succeeds
	store.revokeErr = nil
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.True(t, store.IsRevoked(ctx, task.Name, task.Namespace))
}

type failingDeleteTokenStore struct {
	*auth.InMemoryTokenStore
	deleteErr error
}

func (f *failingDeleteTokenStore) DeleteToken(ctx context.Context, taskID, namespace string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.InMemoryTokenStore.DeleteToken(ctx, taskID, namespace)
}

func TestAgentTaskReconcilerDeletionBlocksFinalizerOnDeleteTokenError(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-delete-token-err",
			Namespace:  "default",
			Finalizers: []string{agentTaskFinalizer},
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Delete token retry test",
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "noop",
			},
		},
		Status: v1alpha1.AgentTaskStatus{
			Phase: v1alpha1.AgentTaskPhaseActive,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()

	baseStore := auth.NewInMemoryTokenStore()
	require.NoError(t, baseStore.SaveToken(ctx, task.Name, task.Namespace, []byte("secret-tok")))
	store := &failingDeleteTokenStore{
		InMemoryTokenStore: baseStore,
		deleteErr:          assert.AnError,
	}

	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: pkgsandbox.Providers,
		TokenStore:      store,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-delete-token-err"}}

	require.NoError(t, fakeClient.Delete(ctx, task))

	// First reconcile: DeleteToken fails transiently -> finalizer must remain, requeue after 5s
	res, err := reconciler.Reconcile(ctx, req)
	require.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, 5*time.Second, res.RequeueAfter)

	stillThere := &v1alpha1.AgentTask{}
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, stillThere))
	assert.Contains(t, stillThere.Finalizers, agentTaskFinalizer)

	// Second reconcile: DeleteToken succeeds -> finalizer removed and object deleted
	store.deleteErr = nil
	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.True(t, res.IsZero())

	err = fakeClient.Get(ctx, req.NamespacedName, stillThere)
	assert.True(t, apierrors.IsNotFound(err))
}

type trackingSuspenderProvider struct {
	provisionCalls    int
	suspendCalls      int
	resumeCalls       int
	teardownCalls     int
	teardownErr       error
	provisionPending  bool
	phase             string
	ready             bool
	terminationReason string
	message           string
}

func (p *trackingSuspenderProvider) Provision(_ context.Context, task *v1alpha1.AgentTask) (*pkgsandbox.SandboxResult, error) {
	p.provisionCalls++
	if p.provisionPending {
		p.phase = "Pending"
		p.ready = false
	} else {
		p.phase = "Running"
		p.ready = true
	}
	return &pkgsandbox.SandboxResult{
		ClaimName: "claim-" + task.Name,
		PodName:   "pod-" + task.Name,
		Ready:     p.ready,
	}, nil
}

func (p *trackingSuspenderProvider) Teardown(_ context.Context, _ *v1alpha1.AgentTask) error {
	p.teardownCalls++
	if p.teardownErr != nil {
		return p.teardownErr
	}
	return nil
}

func (p *trackingSuspenderProvider) Status(_ context.Context, task *v1alpha1.AgentTask) (*pkgsandbox.SandboxStatus, error) {
	return &pkgsandbox.SandboxStatus{
		ClaimName:         "claim-" + task.Name,
		PodName:           "pod-" + task.Name,
		Phase:             p.phase,
		Ready:             p.ready,
		TerminationReason: p.terminationReason,
		Message:           p.message,
	}, nil
}

func (p *trackingSuspenderProvider) StreamLogs(_ context.Context, _ *v1alpha1.AgentTask, _ pkgsandbox.LogOptions) (io.ReadCloser, error) {
	return nil, nil
}

func (p *trackingSuspenderProvider) Suspend(_ context.Context, _ *v1alpha1.AgentTask) error {
	p.suspendCalls++
	p.phase = "Suspended"
	p.ready = false
	return nil
}

func (p *trackingSuspenderProvider) Resume(_ context.Context, _ *v1alpha1.AgentTask) error {
	p.resumeCalls++
	p.phase = "Running"
	p.ready = true
	return nil
}

func TestAgentTaskReconciler_SuspendResumeLinkedPreviewAndListTasksTool(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	reg := registry.New[pkgsandbox.SandboxProvider]("test-suspender")
	suspender := &trackingSuspenderProvider{}
	reg.Register("suspender", registry.Provider[pkgsandbox.SandboxProvider]{
		Create: func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) {
			return suspender, nil
		},
		Description: "test suspender provider",
	})

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-suspend-preview",
			Namespace: "default",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Test suspend, resume, preview hibernation, and diverge_list_tasks",
			BudgetUSD: "5.00",
			Repository: v1alpha1.AgentTaskRepository{
				URL: "https://github.com/org/repo",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "suspender",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}, &v1alpha1.Environment{}).
		Build()

	macProvider := auth.NewMacaroonProvider([]byte("0123456789abcdef0123456789abcdef"))
	memStore := auth.NewInMemoryTokenStore()

	notifier := &trackingTaskNotifier{}
	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: reg,
		TokenMinter:     macProvider,
		TokenStore:      memStore,
		Notifier:        notifier,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-suspend-preview"}}

	// 1. Add finalizer + provision + active reconcile to create linked preview Environment
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 1, suspender.provisionCalls)
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	// Verify minted token includes "diverge_list_tasks" in AllowedTools
	tokBytes, err := memStore.GetToken(ctx, task.Name, task.Namespace)
	require.NoError(t, err)
	_, claims, err := macProvider.VerifyAndExtract(ctx, tokBytes)
	require.NoError(t, err)
	assert.Contains(t, claims.AllowedTools, "diverge_list_tasks")

	// Verify linked preview Environment exists and is not hibernated
	envKey := types.NamespacedName{Namespace: "default", Name: linkedPreviewEnvironmentName(task.Name)}
	env := &v1alpha1.Environment{}
	require.NoError(t, fakeClient.Get(ctx, envKey, env))
	assert.Empty(t, env.Annotations["divergedev.com/hibernated"])

	// 2. Pause via Spec.Suspended = true -> calls Suspend() and hibernates linked preview Environment
	updated := &v1alpha1.AgentTask{}
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	updated.Spec.Suspended = true
	require.NoError(t, fakeClient.Update(ctx, updated))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 1, suspender.suspendCalls)
	require.NoError(t, fakeClient.Get(ctx, envKey, env))
	assert.Equal(t, "true", env.Annotations["divergedev.com/hibernated"])

	// 3. Resume via Spec.Suspended = false -> calls Resume() and un-hibernates linked preview Environment
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	updated.Spec.Suspended = false
	require.NoError(t, fakeClient.Update(ctx, updated))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 1, suspender.resumeCalls)
	require.NoError(t, fakeClient.Get(ctx, envKey, env))
	assert.Empty(t, env.Annotations["divergedev.com/hibernated"])

	// 4. Pause again, simulate terminated pod ("Failed"), and verify Resume transitions to Pending and re-provisions
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	updated.Spec.Suspended = true
	require.NoError(t, fakeClient.Update(ctx, updated))
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	suspender.phase = "Failed"
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, updated))
	updated.Spec.Suspended = false
	require.NoError(t, fakeClient.Update(ctx, updated))
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 2, suspender.provisionCalls, "Resume must re-provision when sandbox pod is in Failed phase")
}

func TestAgentTaskReconciler_TerminalSandboxPhaseAndLiveBudgetReMint(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	reg := registry.New[pkgsandbox.SandboxProvider]("test-terminal")
	suspender := &trackingSuspenderProvider{}
	reg.Register("suspender", registry.Provider[pkgsandbox.SandboxProvider]{
		Create: func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) {
			return suspender, nil
		},
		Description: "test suspender provider",
	})

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-terminal-phase",
			Namespace: "default",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:     "Test terminal sandbox phase and live budget bump",
			BudgetUSD:     "2.00",
			MaxIterations: 2,
			Repository: v1alpha1.AgentTaskRepository{
				URL: "https://github.com/org/repo",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "suspender",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(task).
		WithStatusSubresource(&v1alpha1.AgentTask{}, &v1alpha1.Environment{}).
		Build()

	macProvider := auth.NewMacaroonProvider([]byte("0123456789abcdef0123456789abcdef"))
	memStore := auth.NewInMemoryTokenStore()

	notifier := &trackingTaskNotifier{}
	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: reg,
		TokenMinter:     macProvider,
		TokenStore:      memStore,
		Notifier:        notifier,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "task-terminal-phase"}}

	// Provision to Active
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	// 1. Iteration == MaxIterations (2 == 2) must remain Active (not off-by-one paused)
	current := &v1alpha1.AgentTask{}
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, current))
	current.Status.Iteration = 2
	require.NoError(t, fakeClient.Status().Update(ctx, current))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, current))
	assert.Equal(t, v1alpha1.AgentTaskPhaseActive, current.Status.Phase, "Iteration == MaxIterations must allow final iteration to finish")

	// 2. Live budget bump while Active -> re-mints token with updated MaxCostUSD
	current.Spec.BudgetUSD = "7.50"
	require.NoError(t, fakeClient.Update(ctx, current))
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	tokBytes, err := memStore.GetToken(ctx, task.Name, task.Namespace)
	require.NoError(t, err)
	_, claims, err := macProvider.VerifyAndExtract(ctx, tokBytes)
	require.NoError(t, err)
	assert.InDelta(t, 7.50, claims.MaxCostUSD, 0.0001)

	// 3. Sandbox transitions to "Succeeded" -> AgentTask transitions to Completed and revokes token
	suspender.phase = "Succeeded"
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, current))
	assert.Equal(t, v1alpha1.AgentTaskPhaseCompleted, current.Status.Phase)
	assert.Equal(t, "Agent task completed successfully", current.Status.Message)
	assert.True(t, memStore.IsRevoked(ctx, task.Name, task.Namespace))
}

func TestAgentTaskReconciler_ExternalModeAndTTLCleanup(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	suspender := &trackingSuspenderProvider{phase: "Running"}
	reg := registry.New[pkgsandbox.SandboxProvider]("test-external-ttl")
	reg.Register("mock-ext", registry.Provider[pkgsandbox.SandboxProvider]{
		Create: func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) {
			return suspender, nil
		},
		Description: "test external ttl provider",
	})

	ttlZero := int32(0)
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-external-ttl",
			Namespace: "factory-sandboxes",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:               "Run external credential-less build",
			OrchestrationMode:       v1alpha1.AgentTaskOrchestrationModeExternal,
			TTLSecondsAfterFinished: &ttlZero,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.googleapis.com/b/t.tar.gz",
				UploadPatchURL: "https://storage.googleapis.com/b/p.diff",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider: "mock-ext",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		WithObjects(task).
		Build()

	macProvider := auth.NewMacaroonProvider([]byte("0123456789abcdef0123456789abcdef"))
	memStore := auth.NewInMemoryTokenStore()

	notifier := &trackingTaskNotifier{}
	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: reg,
		TokenMinter:     macProvider,
		TokenStore:      memStore,
		Notifier:        notifier,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-external-ttl"}}

	// Pending -> Provisioning (must NOT mint a Macaroon token in external mode)
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = memStore.GetToken(ctx, task.Name, task.Namespace)
	require.Error(t, err, "external orchestrationMode must not mint Macaroon tokens")

	// Provisioning -> Active
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	// Sandbox Succeeded -> Completed + immediate TTL=0 deletion triggers DeletionTimestamp
	suspender.phase = "Succeeded"
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	fetched := &v1alpha1.AgentTask{}
	err = fakeClient.Get(ctx, req.NamespacedName, fetched)
	if err == nil {
		assert.False(t, fetched.DeletionTimestamp.IsZero(), "expired AgentTask CR with TTL=0 must be marked for deletion")
		// Finalizer reconcile completes teardown and removes CR
		_, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		err = fakeClient.Get(ctx, req.NamespacedName, fetched)
	}
	assert.True(t, apierrors.IsNotFound(err), "expired AgentTask CR with TTL=0 should be garbage collected")

	// Verify positive TTL schedules RequeueAfter without premature deletion
	ttlLater := int32(600)
	taskWait := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-external-wait",
			Namespace:  "factory-sandboxes",
			Finalizers: []string{agentTaskFinalizer},
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:               "Run external credential-less build",
			OrchestrationMode:       v1alpha1.AgentTaskOrchestrationModeExternal,
			TTLSecondsAfterFinished: &ttlLater,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.googleapis.com/b/t.tar.gz",
				UploadPatchURL: "https://storage.googleapis.com/b/p.diff",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{Provider: "mock-ext"},
		},
		Status: v1alpha1.AgentTaskStatus{
			Phase:          v1alpha1.AgentTaskPhaseCompleted,
			CompletionTime: &metav1.Time{Time: time.Now()},
		},
	}
	require.NoError(t, fakeClient.Create(ctx, taskWait))
	resWait, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-external-wait"}})
	require.NoError(t, err)
	assert.Greater(t, resWait.RequeueAfter, 500*time.Second)
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-external-wait"}, fetched))
	assert.True(t, fetched.DeletionTimestamp.IsZero())
	assert.Empty(t, notifier.transitions, "external mode must suppress start/terminal phase notifications")

	// Even when suspended is set on a terminal task, TTL still triggers deletion instead of pausing.
	ttlExpired := int32(0)
	taskTermSuspended := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-term-suspended",
			Namespace:  "factory-sandboxes",
			Finalizers: []string{agentTaskFinalizer},
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:               "Already finished",
			OrchestrationMode:       v1alpha1.AgentTaskOrchestrationModeExternal,
			Suspended:               true,
			TTLSecondsAfterFinished: &ttlExpired,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.googleapis.com/b/t.tar.gz",
				UploadPatchURL: "https://storage.googleapis.com/b/p.diff",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{Provider: "mock-ext"},
		},
		Status: v1alpha1.AgentTaskStatus{
			Phase:          v1alpha1.AgentTaskPhaseCompleted,
			CompletionTime: &metav1.Time{Time: time.Now().Add(-10 * time.Second)},
		},
	}
	require.NoError(t, fakeClient.Create(ctx, taskTermSuspended))
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-term-suspended"}})
	require.NoError(t, err)
	err = fakeClient.Get(ctx, types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-term-suspended"}, fetched)
	if err == nil {
		assert.False(t, fetched.DeletionTimestamp.IsZero())
		assert.Equal(t, v1alpha1.AgentTaskPhaseCompleted, fetched.Status.Phase)
	} else {
		assert.True(t, apierrors.IsNotFound(err))
	}
}

type stubK8sEventRecorder struct {
	reasons []string
}

func (s *stubK8sEventRecorder) Eventf(_ runtime.Object, _ runtime.Object, _, reason, _, _ string, _ ...interface{}) {
	s.reasons = append(s.reasons, reason)
}

func TestAgentTaskReconciler_ProvisioningTimeoutFastFailAndEvents(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	t.Run("provisioningTimeoutSeconds fast-fails stuck Provisioning task and emits event", func(t *testing.T) {
		prov := &trackingSuspenderProvider{phase: "Pending", ready: false}
		reg := registry.New[pkgsandbox.SandboxProvider]("test-prov-timeout")
		reg.Register("mock-prov", registry.Provider[pkgsandbox.SandboxProvider]{
			Create:      func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) { return prov, nil },
			Description: "mock provisioning timeout",
		})

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "task-prov-timeout",
				Namespace:         "factory-sandboxes",
				CreationTimestamp: metav1.NewTime(time.Now().Add(-5 * time.Minute)),
				Finalizers:        []string{agentTaskFinalizer},
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Timeout provisioning",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Repository: v1alpha1.AgentTaskRepository{
					PushMode:       v1alpha1.AgentTaskPushModeNone,
					TarballURL:     "https://storage.example/t.tar.gz",
					UploadPatchURL: "https://storage.example/p.diff",
				},
				Sandbox: v1alpha1.AgentTaskSandbox{
					Provider:                   "mock-prov",
					ProvisioningTimeoutSeconds: 30,
				},
			},
			Status: v1alpha1.AgentTaskStatus{
				Phase: v1alpha1.AgentTaskPhaseProvisioning,
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.AgentTask{}).WithObjects(task).Build()
		stubRec := &stubK8sEventRecorder{}
		reconciler := &AgentTaskReconciler{
			Client:          fakeClient,
			Scheme:          scheme,
			Recorder:        events.NewRecorder(stubRec),
			SandboxRegistry: reg,
		}

		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-prov-timeout"}})
		require.NoError(t, err)

		var got v1alpha1.AgentTask
		require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-prov-timeout"}, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseFailed, got.Status.Phase)
		assert.Equal(t, "ProvisioningTimeout", got.Status.TerminationReason)
		assert.Equal(t, 1, prov.teardownCalls)
		assert.Contains(t, stubRec.reasons, "ProvisioningTimeout")
	})

	t.Run("startup failure ImagePullBackOff tears down pod and records TerminationReason", func(t *testing.T) {
		prov := &trackingSuspenderProvider{
			phase:             "Failed",
			ready:             false,
			terminationReason: "ImagePullBackOff",
			message:           "Sandbox container agent failed to start (ImagePullBackOff)",
		}
		reg := registry.New[pkgsandbox.SandboxProvider]("test-img-fail")
		reg.Register("mock-img", registry.Provider[pkgsandbox.SandboxProvider]{
			Create:      func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) { return prov, nil },
			Description: "mock startup failure",
		})

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "task-img-fail",
				Namespace:  "factory-sandboxes",
				Finalizers: []string{agentTaskFinalizer},
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Bad image pull",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Repository: v1alpha1.AgentTaskRepository{
					PushMode:       v1alpha1.AgentTaskPushModeNone,
					TarballURL:     "https://storage.example/t.tar.gz",
					UploadPatchURL: "https://storage.example/p.diff",
				},
				Sandbox: v1alpha1.AgentTaskSandbox{Provider: "mock-img"},
			},
			Status: v1alpha1.AgentTaskStatus{
				Phase: v1alpha1.AgentTaskPhaseProvisioning,
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.AgentTask{}).WithObjects(task).Build()
		stubRec := &stubK8sEventRecorder{}
		reconciler := &AgentTaskReconciler{
			Client:          fakeClient,
			Scheme:          scheme,
			Recorder:        events.NewRecorder(stubRec),
			SandboxRegistry: reg,
		}

		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-img-fail"}})
		require.NoError(t, err)

		var got v1alpha1.AgentTask
		require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-img-fail"}, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseFailed, got.Status.Phase)
		assert.Equal(t, "ImagePullBackOff", got.Status.TerminationReason)
		assert.Equal(t, 1, prov.teardownCalls)
		assert.Contains(t, stubRec.reasons, "ImagePullBackOff")
	})

	t.Run("old CreationTimestamp with fresh provisioning-since does not prematurely timeout", func(t *testing.T) {
		prov := &trackingSuspenderProvider{provisionPending: true}
		reg := registry.New[pkgsandbox.SandboxProvider]("test-prov-since")
		reg.Register("mock-prov-since", registry.Provider[pkgsandbox.SandboxProvider]{
			Create:      func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) { return prov, nil },
			Description: "mock provisioning clock",
		})

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "task-prov-clock",
				Namespace:         "factory-sandboxes",
				CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
				Finalizers:        []string{agentTaskFinalizer},
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Separate provisioning clock from Pending wait",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Repository: v1alpha1.AgentTaskRepository{
					PushMode:       v1alpha1.AgentTaskPushModeNone,
					TarballURL:     "https://storage.example/t.tar.gz",
					UploadPatchURL: "https://storage.example/p.diff",
				},
				Sandbox: v1alpha1.AgentTaskSandbox{
					Provider:                   "mock-prov-since",
					ProvisioningTimeoutSeconds: 30,
				},
			},
		}

		var metaPatchCalls int
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&v1alpha1.AgentTask{}).
			WithObjects(task).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, isTask := obj.(*v1alpha1.AgentTask); isTask {
						metaPatchCalls++
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		reconciler := &AgentTaskReconciler{Client: fakeClient, Scheme: scheme, SandboxRegistry: reg}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-prov-clock"}}

		// Pending -> Provisioning records fresh SandboxProvisioning condition without a metadata Patch.
		_, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)

		var got v1alpha1.AgentTask
		require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseProvisioning, got.Status.Phase)
		assert.Empty(t, got.Annotations[annotationProvisioningSince])
		provCond := meta.FindStatusCondition(got.Status.Conditions, conditionSandboxProvisioning)
		require.NotNil(t, provCond)
		assert.Equal(t, metav1.ConditionTrue, provCond.Status)
		assert.Equal(t, 0, metaPatchCalls, "Pending -> Provisioning must not issue a metadata Patch")

		// Next reconcile in Provisioning must remain Provisioning (not timed out by 10m CreationTimestamp)
		// and should transition to Active without any metadata Patch when sandbox becomes Ready.
		_, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseProvisioning, got.Status.Phase)

		prov.phase = "Running"
		prov.ready = true
		_, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseActive, got.Status.Phase)
		activeCond := meta.FindStatusCondition(got.Status.Conditions, conditionSandboxActive)
		require.NotNil(t, activeCond)
		assert.Equal(t, metav1.ConditionTrue, activeCond.Status)
		assert.Equal(t, 0, metaPatchCalls, "Provisioning -> Active must not issue a metadata Patch")
	})

	t.Run("startup teardown error retries before committing Failed", func(t *testing.T) {
		prov := &trackingSuspenderProvider{
			phase:             "Failed",
			ready:             false,
			terminationReason: "ImagePullBackOff",
			teardownErr:       errors.New("transient api timeout"),
		}
		reg := registry.New[pkgsandbox.SandboxProvider]("test-teardown-retry")
		reg.Register("mock-td-retry", registry.Provider[pkgsandbox.SandboxProvider]{
			Create:      func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) { return prov, nil },
			Description: "mock teardown retry",
		})

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "task-td-retry",
				Namespace:  "factory-sandboxes",
				Finalizers: []string{agentTaskFinalizer},
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Retry failed teardown",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Repository: v1alpha1.AgentTaskRepository{
					PushMode:       v1alpha1.AgentTaskPushModeNone,
					TarballURL:     "https://storage.example/t.tar.gz",
					UploadPatchURL: "https://storage.example/p.diff",
				},
				Sandbox: v1alpha1.AgentTaskSandbox{Provider: "mock-td-retry"},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhaseProvisioning},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.AgentTask{}).WithObjects(task).Build()
		reconciler := &AgentTaskReconciler{Client: fakeClient, Scheme: scheme, SandboxRegistry: reg}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-td-retry"}}

		res, err := reconciler.Reconcile(ctx, req)
		require.Error(t, err)
		assert.Equal(t, 5*time.Second, res.RequeueAfter)

		var got v1alpha1.AgentTask
		require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseProvisioning, got.Status.Phase, "must not commit Failed until teardown succeeds")

		// Clear error and verify subsequent reconcile completes teardown & commits Failed.
		prov.teardownErr = nil
		_, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseFailed, got.Status.Phase)
	})

	t.Run("preview hibernation error retries before committing Failed on provisioning timeout", func(t *testing.T) {
		prov := &trackingSuspenderProvider{phase: "Pending", ready: false}
		reg := registry.New[pkgsandbox.SandboxProvider]("test-hib-retry")
		reg.Register("mock-hib-retry", registry.Provider[pkgsandbox.SandboxProvider]{
			Create:      func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) { return prov, nil },
			Description: "mock hibernation retry",
		})

		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "task-hib-retry",
				Namespace:  "factory-sandboxes",
				Finalizers: []string{agentTaskFinalizer},
				Annotations: map[string]string{
					annotationProvisioningSince: time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339),
				},
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective:         "Hibernate preview reliably",
				OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
				Repository: v1alpha1.AgentTaskRepository{
					PushMode:       v1alpha1.AgentTaskPushModeNone,
					TarballURL:     "https://storage.example/t.tar.gz",
					UploadPatchURL: "https://storage.example/p.diff",
				},
				Preview: &v1alpha1.AgentTaskPreviewSpec{Enabled: true},
				Sandbox: v1alpha1.AgentTaskSandbox{
					Provider:                   "mock-hib-retry",
					ProvisioningTimeoutSeconds: 30,
				},
			},
			Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.AgentTaskPhaseProvisioning},
		}
		envObj := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      linkedPreviewEnvironmentName(task.Name),
				Namespace: "factory-sandboxes",
				Labels: map[string]string{
					labelAgentTask: task.Name,
					labelManagedBy: managedByAgentTask,
				},
			},
		}

		failEnvPatch := true
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&v1alpha1.AgentTask{}).
			WithObjects(task, envObj).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, isEnv := obj.(*v1alpha1.Environment); isEnv && failEnvPatch {
						return errors.New("transient env patch error")
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		reconciler := &AgentTaskReconciler{Client: fakeClient, Scheme: scheme, SandboxRegistry: reg}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-hib-retry"}}

		res, err := reconciler.Reconcile(ctx, req)
		require.Error(t, err)
		assert.Equal(t, 5*time.Second, res.RequeueAfter)

		var got v1alpha1.AgentTask
		require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseProvisioning, got.Status.Phase, "must not commit Failed before preview hibernation succeeds")

		failEnvPatch = false
		_, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
		assert.Equal(t, v1alpha1.AgentTaskPhaseFailed, got.Status.Phase)

		var gotEnv v1alpha1.Environment
		require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Namespace: "factory-sandboxes", Name: envObj.Name}, &gotEnv))
		assert.Equal(t, "true", gotEnv.Annotations[annotationHibernated])
	})
}

func TestAgentTaskReconciler_WatchesAndPodMapper(t *testing.T) {
	ctx := context.Background()
	r := &AgentTaskReconciler{}

	t.Run("mapSandboxPodToAgentTask skips AgentTask-owned pods", func(t *testing.T) {
		isCtrl := true
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sb-claim-my-task",
				Namespace: "factory-sandboxes",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "divergedev.com/v1alpha1",
					Kind:       "AgentTask",
					Name:       "my-task",
					Controller: &isCtrl,
				}},
			},
		}
		assert.Empty(t, r.mapSandboxPodToAgentTask(ctx, pod))
	})

	t.Run("mapSandboxPodToAgentTask skips unrelated pods", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "other-pod",
				Namespace: "factory-sandboxes",
			},
		}
		assert.Empty(t, r.mapSandboxPodToAgentTask(ctx, pod))
		emptySuffix := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sb-claim-",
				Namespace: "factory-sandboxes",
			},
		}
		assert.Empty(t, r.mapSandboxPodToAgentTask(ctx, emptySuffix))
	})

	t.Run("mapSandboxPodToAgentTask maps sb-claim pods to AgentTask", func(t *testing.T) {
		isCtrl := true
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sb-claim-converge-run-123",
				Namespace: "factory-sandboxes",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "agents.x-k8s.io/v1alpha1",
					Kind:       "Sandbox",
					Name:       "sb-claim-converge-run-123",
					Controller: &isCtrl,
				}},
			},
		}
		reqs := r.mapSandboxPodToAgentTask(ctx, pod)
		require.Len(t, reqs, 1)
		assert.Equal(t, types.NamespacedName{Namespace: "factory-sandboxes", Name: "converge-run-123"}, reqs[0].NamespacedName)
	})

	t.Run("mapSandboxPodToAgentTask maps warmpool pods via divergedev.com/agent-task label including hashed long names", func(t *testing.T) {
		longName := "converge-" + strings.Repeat("long-task-segment-", 5)
		longTask := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:      longName,
				Namespace: "factory-sandboxes",
			},
		}
		scheme := runtime.NewScheme()
		require.NoError(t, v1alpha1.AddToScheme(scheme))
		rc := &AgentTaskReconciler{
			Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(longTask).Build(),
		}
		warmPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "factory-sandbox-go-warm-7f9c",
				Namespace: "factory-sandboxes",
				Labels: map[string]string{
					"divergedev.com/agent-task": auth.TaskLabelValue(longName),
				},
			},
		}
		reqs := rc.mapSandboxPodToAgentTask(ctx, warmPod)
		require.Len(t, reqs, 1)
		assert.Equal(t, types.NamespacedName{Namespace: "factory-sandboxes", Name: longName}, reqs[0].NamespacedName)
	})

	t.Run("sandboxClaimCRDAvailable detects registered vs missing CRD", func(t *testing.T) {
		assert.False(t, sandboxClaimCRDAvailable(nil))

		emptyMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "divergedev.com", Version: "v1alpha1"}})
		assert.False(t, sandboxClaimCRDAvailable(emptyMapper))

		regMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{sandboxClaimGVK.GroupVersion()})
		regMapper.Add(sandboxClaimGVK, meta.RESTScopeNamespace)
		assert.True(t, sandboxClaimCRDAvailable(regMapper))
	})
}

func TestAgentTaskReconciler_SuspendDuringProvisioningRefreshesClockOnResume(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	prov := &trackingSuspenderProvider{provisionPending: true, phase: "Pending", ready: false}
	reg := registry.New[pkgsandbox.SandboxProvider]("test-prov-suspend-resume")
	reg.Register("pod", registry.Provider[pkgsandbox.SandboxProvider]{
		Create:      func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) { return prov, nil },
		Description: "mock pod provider",
	})

	staleTime := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-prov-suspend-resume",
			Namespace:  "factory-sandboxes",
			Finalizers: []string{agentTaskFinalizer},
			Annotations: map[string]string{
				annotationProvisioningSince: staleTime.UTC().Format(time.RFC3339),
			},
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:         "Verify provisioning clock refreshes across suspend/resume",
			OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
			Suspended:         true,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.example/t.tar.gz",
				UploadPatchURL: "https://storage.example/p.diff",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Provider:                   "pod",
				ProvisioningTimeoutSeconds: 30,
			},
		},
		Status: v1alpha1.AgentTaskStatus{
			Phase:          v1alpha1.AgentTaskPhaseProvisioning,
			SandboxPodName: "pod-1",
			Conditions: []metav1.Condition{{
				Type:               conditionSandboxProvisioning,
				Status:             metav1.ConditionTrue,
				Reason:             "ProvisioningStarted",
				LastTransitionTime: staleTime,
			}},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.AgentTask{}).WithObjects(task).Build()
	reconciler := &AgentTaskReconciler{Client: fakeClient, Scheme: scheme, SandboxRegistry: reg}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "factory-sandboxes", Name: "task-prov-suspend-resume"}}

	// 1. Suspend while Provisioning -> transitions to Paused and flips SandboxProvisioning to False.
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var got v1alpha1.AgentTask
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
	assert.Equal(t, v1alpha1.AgentTaskPhasePaused, got.Status.Phase)
	assert.Empty(t, got.Status.SandboxPodName)
	provCond := meta.FindStatusCondition(got.Status.Conditions, conditionSandboxProvisioning)
	require.NotNil(t, provCond)
	assert.Equal(t, metav1.ConditionFalse, provCond.Status)

	// 2. Unsuspend -> clears stale provisioning-since annotation and moves back to Pending.
	got.Spec.Suspended = false
	require.NoError(t, fakeClient.Update(ctx, &got))
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
	assert.Equal(t, v1alpha1.AgentTaskPhasePending, got.Status.Phase)
	assert.Empty(t, got.Annotations[annotationProvisioningSince])

	// 3. Re-provision -> refreshes SandboxProvisioning=True clock so next Provisioning reconcile does NOT timeout.
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
	assert.Equal(t, v1alpha1.AgentTaskPhaseProvisioning, got.Status.Phase)
	refreshedCond := meta.FindStatusCondition(got.Status.Conditions, conditionSandboxProvisioning)
	require.NotNil(t, refreshedCond)
	assert.Equal(t, metav1.ConditionTrue, refreshedCond.Status)
	assert.True(t, refreshedCond.LastTransitionTime.After(staleTime.Time))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &got))
	assert.Equal(t, v1alpha1.AgentTaskPhaseProvisioning, got.Status.Phase)
}

func newConflictTestReconciler(task *v1alpha1.AgentTask, funcs interceptor.Funcs) (*AgentTaskReconciler, *trackingTaskNotifier, ctrl.Request) {
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	prov := &trackingSuspenderProvider{provisionPending: true, phase: "Running", ready: true}
	reg := registry.New[pkgsandbox.SandboxProvider]("test-conflict-" + task.Name)
	reg.Register("pod", registry.Provider[pkgsandbox.SandboxProvider]{
		Create:      func(_ registry.Deps) (pkgsandbox.SandboxProvider, error) { return prov, nil },
		Description: "mock pod provider",
	})

	notifier := &trackingTaskNotifier{}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		WithObjects(task).
		WithInterceptorFuncs(funcs).
		Build()

	reconciler := &AgentTaskReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		SandboxRegistry: reg,
		Notifier:        notifier,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: task.Namespace, Name: task.Name}}
	return reconciler, notifier, req
}

func newConflictTestTask(name string, phase v1alpha1.AgentTaskPhase, withFinalizer bool) *v1alpha1.AgentTask {
	var finalizers []string
	if withFinalizer {
		finalizers = []string{agentTaskFinalizer}
	}
	return &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "factory-sandboxes",
			Finalizers: finalizers,
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Verify conflict handling",
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.example/t.tar.gz",
				UploadPatchURL: "https://storage.example/p.diff",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{Provider: "pod"},
		},
		Status: v1alpha1.AgentTaskStatus{
			Phase: phase,
		},
	}
}

func newTaskConflictErr(name string) error {
	return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("agenttasks").GroupResource(), name, errors.New("the object has been modified"))
}

func TestAgentTaskReconciler_StatusPatchConflictRequeuesCleanly(t *testing.T) {
	ctx := context.Background()
	task := newConflictTestTask("task-status-conflict", v1alpha1.AgentTaskPhasePending, true)
	reconciler, notifier, req := newConflictTestReconciler(task, interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			return newTaskConflictErr(obj.GetName())
		},
	})

	res, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, conflictRequeueDelay, res.RequeueAfter)
	assert.Empty(t, notifier.transitions)
}

func TestAgentTaskReconciler_FinalizerUpdateConflictRequeuesCleanly(t *testing.T) {
	ctx := context.Background()
	task := newConflictTestTask("task-finalizer-conflict", "", false)
	reconciler, _, req := newConflictTestReconciler(task, interceptor.Funcs{
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			return newTaskConflictErr(obj.GetName())
		},
	})

	res, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, conflictRequeueDelay, res.RequeueAfter)
}

func TestAgentTaskReconciler_ActiveStatusPatchConflictRequeuesCleanly(t *testing.T) {
	ctx := context.Background()
	task := newConflictTestTask("task-active-conflict", v1alpha1.AgentTaskPhaseActive, true)
	reconciler, _, req := newConflictTestReconciler(task, interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			return newTaskConflictErr(obj.GetName())
		},
	})

	res, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, conflictRequeueDelay, res.RequeueAfter)
}

func TestAgentTaskReconciler_NonConflictStatusPatchErrorPropagates(t *testing.T) {
	ctx := context.Background()
	task := newConflictTestTask("task-non-conflict-error", v1alpha1.AgentTaskPhasePending, true)
	reconciler, _, req := newConflictTestReconciler(task, interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			return apierrors.NewInternalError(errors.New("apiserver unavailable"))
		},
	})

	res, err := reconciler.Reconcile(ctx, req)
	require.Error(t, err)
	assert.True(t, apierrors.IsInternalError(err))
	assert.True(t, res.IsZero())
}
