package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sevents "k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"errors"
	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/async"
	"github.com/divergedev/diverge/internal/deployer"
	"github.com/divergedev/diverge/internal/events"
	"github.com/divergedev/diverge/pkg/database"
)

type mockDeployer struct {
	deployErr      error
	teardownErr    error
	statusErr      error
	status         []deployer.ServiceStatus
	deployCalled   bool
	teardownCalled bool
	lastEnv        *divergeiov1alpha1.Environment
}

func (m *mockDeployer) Deploy(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	m.deployCalled = true
	m.lastEnv = env.DeepCopy()
	return m.deployErr
}
func (m *mockDeployer) Teardown(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	m.teardownCalled = true
	return m.teardownErr
}
func (m *mockDeployer) Status(ctx context.Context, env *divergeiov1alpha1.Environment) ([]deployer.ServiceStatus, error) {
	return m.status, m.statusErr
}

type mockRouter struct {
	reconcileErr    error
	teardownErr     error
	url             string
	reconcileCalled bool
	teardownCalled  bool
}

func (m *mockRouter) Reconcile(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	m.reconcileCalled = true
	return m.reconcileErr
}
func (m *mockRouter) Teardown(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	m.teardownCalled = true
	return m.teardownErr
}
func (m *mockRouter) GetExternalURL(env *divergeiov1alpha1.Environment) string {
	return m.url
}

type mockDB struct {
	provisionResult *database.DatabaseResult
	provisionErr    error
	teardownErr     error
	provisionCalled bool
	teardownCalled  bool
}

func (m *mockDB) Provision(ctx context.Context, env *divergeiov1alpha1.Environment) (*database.DatabaseResult, error) {
	m.provisionCalled = true
	return m.provisionResult, m.provisionErr
}
func (m *mockDB) Teardown(ctx context.Context, env *divergeiov1alpha1.Environment) error {
	m.teardownCalled = true
	return m.teardownErr
}
func (m *mockDB) Status(ctx context.Context, env *divergeiov1alpha1.Environment) (*database.DatabaseStatus, error) {
	if m.provisionResult != nil {
		return &database.DatabaseStatus{Provisioned: m.provisionResult.Ready, Message: m.provisionResult.Message}, nil
	}
	return &database.DatabaseStatus{}, nil
}

func getTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = divergeiov1alpha1.AddToScheme(s)
	_ = corev1.AddToScheme(s)
	_ = batchv1.AddToScheme(s)
	_ = appsv1.AddToScheme(s)
	_ = networkingv1.AddToScheme(s)
	return s
}

func newTestReconciler(t *testing.T, env *divergeiov1alpha1.Environment, dbResult *database.DatabaseResult, url string) (*EnvironmentReconciler, client.Client, *mockDeployer, *mockRouter, *mockDB) {
	t.Helper()
	client := fake.NewClientBuilder().WithScheme(getTestScheme()).WithStatusSubresource(&divergeiov1alpha1.Environment{}).WithObjects(env).Build()

	dep := &mockDeployer{}
	rot := &mockRouter{url: url}
	db := &mockDB{provisionResult: dbResult}

	r := &EnvironmentReconciler{
		Client:           client,
		Scheme:           getTestScheme(),
		Recorder:         events.NewRecorder(k8sevents.NewFakeRecorder(10)),
		Deployer:         dep,
		Router:           rot,
		DatabaseProvider: db,
	}

	return r, client, dep, rot, db
}

func TestReconcile_SuccessfulProvision(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-env",
			Namespace:  "default",
			Finalizers: []string{environmentFinalizer},
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Deploy: divergeiov1alpha1.EnvironmentDeploy{
				Namespace: "create",
			},
		},
	}
	r, client, dep, rot, db := newTestReconciler(t, env, &database.DatabaseResult{Ready: true}, "https://test.com")

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-env", Namespace: "default"}}
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, res)

	assert.True(t, db.provisionCalled)
	assert.True(t, rot.reconcileCalled)
	assert.True(t, dep.deployCalled)

	updatedEnv := &divergeiov1alpha1.Environment{}
	require.NoError(t, client.Get(context.Background(), req.NamespacedName, updatedEnv))

	assert.Equal(t, divergeiov1alpha1.PhaseRunning, updatedEnv.Status.Phase)
	assert.Equal(t, "https://test.com", updatedEnv.Status.URL)
}

func TestReconcile_Teardown(t *testing.T) {
	now := metav1.Now()
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-env",
			Namespace:         "default",
			Finalizers:        []string{environmentFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Deploy: divergeiov1alpha1.EnvironmentDeploy{
				Namespace: "create",
			},
		},
	}
	r, client, dep, rot, db := newTestReconciler(t, env, nil, "")

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-env", Namespace: "default"}}
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, res)

	assert.True(t, dep.teardownCalled)
	assert.True(t, rot.teardownCalled)
	assert.True(t, db.teardownCalled)

	updatedEnv := &divergeiov1alpha1.Environment{}
	require.Error(t, client.Get(context.Background(), req.NamespacedName, updatedEnv)) // should be deleted
}

func TestReconcile_TTL(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-env",
			Namespace:  "default",
			Finalizers: []string{environmentFinalizer},
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Lifecycle: divergeiov1alpha1.EnvironmentLifecycle{
				TTL: &metav1.Duration{Duration: 1 * time.Hour},
			},
			Deploy: divergeiov1alpha1.EnvironmentDeploy{
				Namespace: "create",
			},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			CreatedAt: &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}, // expired
		},
	}
	r, client, _, _, _ := newTestReconciler(t, env, &database.DatabaseResult{Ready: true}, "")

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-env", Namespace: "default"}}
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, res)

	updatedEnv := &divergeiov1alpha1.Environment{}
	require.NoError(t, client.Get(context.Background(), req.NamespacedName, updatedEnv))
	assert.NotNil(t, updatedEnv.DeletionTimestamp)
}

type fakeProvisioner struct {
	provisionResult *async.ProvisionResult
	provisionErr    error
	teardownErr     error
	provisionCalls  int
	teardownCalls   int
}

func (f *fakeProvisioner) Name() string { return "fake" }
func (f *fakeProvisioner) Provision(ctx context.Context, env *divergeiov1alpha1.Environment, route divergeiov1alpha1.AsyncRouteSpec) (*async.ProvisionResult, error) {
	f.provisionCalls++
	return f.provisionResult, f.provisionErr
}
func (f *fakeProvisioner) Teardown(ctx context.Context, env *divergeiov1alpha1.Environment, route divergeiov1alpha1.AsyncRouteSpec) error {
	f.teardownCalls++
	return f.teardownErr
}

func TestReconcile_AsyncRouting(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-env",
			Namespace:  "default",
			Finalizers: []string{environmentFinalizer},
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Deploy: divergeiov1alpha1.EnvironmentDeploy{
				Namespace: "create",
			},
			Routing: divergeiov1alpha1.EnvironmentRouting{
				AsyncRoutes: []divergeiov1alpha1.AsyncRouteSpec{
					{Protocol: "sqs", Target: "test-queue"},
				},
			},
		},
	}
	r, client, dep, _, _ := newTestReconciler(t, env.DeepCopy(), &database.DatabaseResult{Ready: true}, "https://test.com")

	fp := &fakeProvisioner{
		provisionResult: &async.ProvisionResult{
			EnvVars: map[string]string{"TEST_SQS_URL": "http://sqs"},
		},
	}
	r.AsyncProvisioner = fp

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-env", Namespace: "default"}}
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, res)

	assert.Equal(t, 1, fp.provisionCalls)

	updatedEnv := &divergeiov1alpha1.Environment{}
	require.NoError(t, client.Get(context.Background(), req.NamespacedName, updatedEnv))

	require.NotNil(t, dep.lastEnv)
	require.NotNil(t, updatedEnv.Status.AsyncEnvVars)
	assert.Equal(t, "http://sqs", updatedEnv.Status.AsyncEnvVars["TEST_SQS_URL"])
	assert.Equal(t, divergeiov1alpha1.PhaseRunning, updatedEnv.Status.Phase)

	condition := meta.FindStatusCondition(updatedEnv.Status.Conditions, "AsyncRoutingReady")
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	assert.Equal(t, "AsyncProvisioned", condition.Reason)
}

func TestReconcile_AsyncProvisionFailure(t *testing.T) {
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-env",
			Namespace:  "default",
			Finalizers: []string{environmentFinalizer},
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Deploy: divergeiov1alpha1.EnvironmentDeploy{
				Namespace: "create",
			},
			Routing: divergeiov1alpha1.EnvironmentRouting{
				AsyncRoutes: []divergeiov1alpha1.AsyncRouteSpec{
					{Protocol: "sqs", Target: "test-queue"},
				},
			},
		},
	}
	r, client, _, _, _ := newTestReconciler(t, env.DeepCopy(), &database.DatabaseResult{Ready: true}, "https://test.com")

	fp := &fakeProvisioner{
		provisionErr: errors.New("provision fail"),
	}
	r.AsyncProvisioner = fp

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-env", Namespace: "default"}}
	_, err := r.Reconcile(context.Background(), req)
	require.Error(t, err)

	assert.Equal(t, 1, fp.provisionCalls)

	updatedEnv := &divergeiov1alpha1.Environment{}
	require.NoError(t, client.Get(context.Background(), req.NamespacedName, updatedEnv))

	assert.Equal(t, divergeiov1alpha1.EnvironmentPhase(""), updatedEnv.Status.Phase)

	condition := meta.FindStatusCondition(updatedEnv.Status.Conditions, "AsyncRoutingReady")
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, "AsyncProvisionFailed", condition.Reason)
}

func TestReconcile_AsyncTeardown(t *testing.T) {
	now := metav1.Now()
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-env",
			Namespace:         "default",
			Finalizers:        []string{environmentFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Deploy: divergeiov1alpha1.EnvironmentDeploy{
				Namespace: "create",
			},
			Routing: divergeiov1alpha1.EnvironmentRouting{
				AsyncRoutes: []divergeiov1alpha1.AsyncRouteSpec{
					{Protocol: "sqs", Target: "test-queue"},
				},
			},
		},
	}
	r, _, _, _, _ := newTestReconciler(t, env.DeepCopy(), nil, "")
	fp := &fakeProvisioner{}
	r.AsyncProvisioner = fp

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-env", Namespace: "default"}}
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, res)

	assert.Equal(t, 1, fp.teardownCalls)
}

func TestValidateEnvVarMapping_BlocksLDPreload(t *testing.T) {
	err := validateEnvVarMapping(map[string]string{"LD_PRELOAD": "something"})
	assert.Error(t, err)

	err = validateEnvVarMapping(map[string]string{"SAFE_VAR": "LD_PRELOAD"})
	assert.Error(t, err)

	err = validateEnvVarMapping(map[string]string{"NODE_OPTIONS": "something"})
	assert.Error(t, err)

	err = validateEnvVarMapping(map[string]string{"SAFE_VAR": "SAFE_VAL"})
	assert.NoError(t, err)
}

func TestReconcile_Teardown_PartialFailure(t *testing.T) {
	now := metav1.Now()
	env := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-env",
			Namespace:         "default",
			Finalizers:        []string{environmentFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Deploy: divergeiov1alpha1.EnvironmentDeploy{
				Namespace: "create",
			},
		},
	}
	r, _, dep, rot, db := newTestReconciler(t, env, nil, "")

	dep.teardownErr = errors.New("deploy teardown failed")
	rot.teardownErr = nil
	db.teardownErr = errors.New("db teardown failed")

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-env", Namespace: "default"}}
	_, err := r.Reconcile(context.Background(), req)
	require.Error(t, err)

	assert.True(t, dep.teardownCalled)
	assert.True(t, rot.teardownCalled)
	assert.True(t, db.teardownCalled)

	assert.Contains(t, err.Error(), "deploy teardown")
	assert.Contains(t, err.Error(), "db teardown")
}

func TestMapTunnelServerEndpointSliceToEnvironments(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))
	require.NoError(t, discoveryv1.AddToScheme(scheme))

	now := metav1.Now()
	envTunnel := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "tun-active", Namespace: "apps"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			ServiceConfig: &divergeiov1alpha1.ServicePreviewConfig{ServiceName: "api", Port: 8080, Tunnel: true},
		},
	}
	envDeleting := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "tun-deleting",
			Namespace:         "apps",
			DeletionTimestamp: &now,
			Finalizers:        []string{environmentFinalizer},
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			ServiceConfig: &divergeiov1alpha1.ServicePreviewConfig{ServiceName: "api", Port: 8080, Tunnel: true},
		},
	}
	envImage := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "img-env", Namespace: "apps"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			ServiceConfig: &divergeiov1alpha1.ServicePreviewConfig{ServiceName: "api", Port: 8080, Image: "img:1"},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envTunnel, envDeleting, envImage).Build()
	r := &EnvironmentReconciler{
		Client:              c,
		TunnelServerService: types.NamespacedName{Namespace: "diverge-system", Name: "diverge-server"},
	}

	matchingSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "diverge-server-xyz",
			Namespace: "diverge-system",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "diverge-server"},
		},
	}
	reqs := r.mapTunnelServerEndpointSliceToEnvironments(context.Background(), matchingSlice)
	assert.Equal(t, []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "tun-active"}}}, reqs)

	otherServiceSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-xyz",
			Namespace: "diverge-system",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "other-svc"},
		},
	}
	assert.Empty(t, r.mapTunnelServerEndpointSliceToEnvironments(context.Background(), otherServiceSlice))

	otherNamespaceSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "diverge-server-xyz",
			Namespace: "default",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "diverge-server"},
		},
	}
	assert.Empty(t, r.mapTunnelServerEndpointSliceToEnvironments(context.Background(), otherNamespaceSlice))
}

func TestMapTunnelLeaseToEnvironments(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))
	require.NoError(t, coordinationv1.AddToScheme(scheme))

	now := metav1.Now()
	envMatching := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-42-api", Namespace: "apps"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Routing:       divergeiov1alpha1.EnvironmentRouting{HeaderValue: "pr-42"},
			ServiceConfig: &divergeiov1alpha1.ServicePreviewConfig{ServiceName: "api", Port: 8080, Tunnel: true},
		},
	}
	envOtherService := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-42-web", Namespace: "apps"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Routing:       divergeiov1alpha1.EnvironmentRouting{HeaderValue: "pr-42"},
			ServiceConfig: &divergeiov1alpha1.ServicePreviewConfig{ServiceName: "web", Port: 8080, Tunnel: true},
		},
	}
	envDeleting := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-42-del",
			Namespace:         "apps",
			DeletionTimestamp: &now,
			Finalizers:        []string{environmentFinalizer},
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Routing:       divergeiov1alpha1.EnvironmentRouting{HeaderValue: "pr-42"},
			ServiceConfig: &divergeiov1alpha1.ServicePreviewConfig{ServiceName: "api", Port: 8080, Tunnel: true},
		},
	}
	envCreateNS := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-99", Namespace: "apps"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Deploy:        divergeiov1alpha1.EnvironmentDeploy{Namespace: "create"},
			ServiceConfig: &divergeiov1alpha1.ServicePreviewConfig{Port: 8080, Tunnel: true},
		},
	}
	envNonTunnel := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-42-img", Namespace: "apps"},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Routing:       divergeiov1alpha1.EnvironmentRouting{HeaderValue: "pr-42"},
			ServiceConfig: &divergeiov1alpha1.ServicePreviewConfig{ServiceName: "api", Port: 8080, Image: "img:1"},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envMatching, envOtherService, envDeleting, envCreateNS, envNonTunnel).Build()
	r := &EnvironmentReconciler{
		Client:              c,
		TunnelServerService: types.NamespacedName{Namespace: "diverge-system", Name: "diverge-server"},
	}

	namedLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployer.TunnelLeaseName("pr-42", "api"),
			Namespace: "apps",
			Labels: map[string]string{
				"divergedev.com/tunnel":     "true",
				"divergedev.com/preview-id": "pr-42",
				"divergedev.com/service":    "api",
			},
		},
	}
	reqs := r.mapTunnelLeaseToEnvironments(context.Background(), namedLease)
	assert.Equal(t, []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "pr-42-api"}}}, reqs)

	unnamedCreateNSLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployer.TunnelLeaseName("pr-99", ""),
			Namespace: envCreateNS.PreviewNamespace(),
			Labels: map[string]string{
				"divergedev.com/tunnel":     "true",
				"divergedev.com/preview-id": "pr-99",
			},
		},
	}
	reqs = r.mapTunnelLeaseToEnvironments(context.Background(), unnamedCreateNSLease)
	assert.Equal(t, []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "pr-99"}}}, reqs)

	// Non-tunnel lease (e.g. controller leader-election lease) is ignored.
	leaderLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "diverge-controller-leader-election",
			Namespace: "apps",
		},
	}
	assert.Empty(t, r.mapTunnelLeaseToEnvironments(context.Background(), leaderLease))

	// Unconfigured TunnelServerService returns nil.
	rNoSvc := &EnvironmentReconciler{Client: c}
	assert.Empty(t, rNoSvc.mapTunnelLeaseToEnvironments(context.Background(), namedLease))
}

func TestTunnelLeasePredicate(t *testing.T) {
	pred := tunnelLeasePredicate()
	baseTime := metav1.NewMicroTime(time.Now())
	laterTime := metav1.NewMicroTime(time.Now().Add(15 * time.Second))

	tunnelLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployer.TunnelLeaseName("pr-42", "api"),
			Namespace: "apps",
			Labels: map[string]string{
				"divergedev.com/tunnel":     "true",
				"divergedev.com/preview-id": "pr-42",
				"divergedev.com/service":    "api",
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity: ptr.To("diverge-server-0:tun-1"),
			RenewTime:      &baseTime,
		},
	}
	otherLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "leader-lock",
			Namespace: "diverge-system",
		},
	}

	assert.True(t, pred.Create(event.CreateEvent{Object: tunnelLease}))
	assert.False(t, pred.Create(event.CreateEvent{Object: otherLease}))
	assert.True(t, pred.Delete(event.DeleteEvent{Object: tunnelLease}))
	assert.False(t, pred.Delete(event.DeleteEvent{Object: otherLease}))

	// Routine RenewTime-only heartbeat update does not trigger re-reconcile.
	renewOnly := tunnelLease.DeepCopy()
	renewOnly.Spec.RenewTime = &laterTime
	assert.False(t, pred.Update(event.UpdateEvent{ObjectOld: tunnelLease, ObjectNew: renewOnly}))

	// HolderIdentity move to another pod triggers re-reconcile.
	movedPod := tunnelLease.DeepCopy()
	movedPod.Spec.HolderIdentity = ptr.To("diverge-server-1:tun-2")
	assert.True(t, pred.Update(event.UpdateEvent{ObjectOld: tunnelLease, ObjectNew: movedPod}))
}
