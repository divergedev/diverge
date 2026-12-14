package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sevents "k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/events"
	"github.com/divergedev/diverge/internal/finops"
	"github.com/divergedev/diverge/internal/metrics"
)

func buildQuotaTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, divergeiov1alpha1.AddToScheme(scheme))
	return scheme
}

func TestNamespaceQuota_MaxActiveHibernateOldestLRU(t *testing.T) {
	ctx := context.Background()
	scheme := buildQuotaTestScheme(t)
	now := time.Now().UTC()

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "team-a",
			Annotations: map[string]string{
				AnnotationMaxActiveEnvironments: "2",
			},
		},
	}

	// env1 created earlier, but received traffic 5 minutes ago
	env1 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-1",
			Namespace:         "team-a",
			CreationTimestamp: metav1.NewTime(now.Add(-3 * time.Hour)),
			Annotations: map[string]string{
				metrics.AnnotationLastTrafficAt: now.Add(-5 * time.Minute).Format(time.RFC3339),
			},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseRunning,
		},
	}

	// env2 created later, but last traffic was 90 minutes ago (oldest by LRU!)
	env2 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-2",
			Namespace:         "team-a",
			CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
			Annotations: map[string]string{
				metrics.AnnotationLastTrafficAt: now.Add(-90 * time.Minute).Format(time.RFC3339),
			},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseRunning,
		},
	}

	// env3 is the new 3rd environment being provisioned
	env3 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-3",
			Namespace:         "team-a",
			CreationTimestamp: metav1.NewTime(now),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(ns, env1, env2, env3).
		Build()

	fakeEvents := k8sevents.NewFakeRecorder(20)
	r := &EnvironmentReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: events.NewRecorder(fakeEvents),
	}

	statusBase := env3.DeepCopy()
	_, done, err := r.reconcileNamespaceQuota(ctx, env3, statusBase)
	require.NoError(t, err)
	assert.False(t, done)

	cond := meta.FindStatusCondition(env3.Status.Conditions, ConditionQuotaReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, "WithinQuota", cond.Reason)

	// Verify env2 (oldest LRU) was hibernated, while env1 remained active
	var updatedEnv1, updatedEnv2 divergeiov1alpha1.Environment
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "pr-1", Namespace: "team-a"}, &updatedEnv1))
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "pr-2", Namespace: "team-a"}, &updatedEnv2))
	assert.NotEqual(t, "true", updatedEnv1.Annotations[metrics.AnnotationHibernated])
	assert.Equal(t, "true", updatedEnv2.Annotations[metrics.AnnotationHibernated])

	metrics.DeleteEnvironmentCostMetric("pr-1", "team-a")
	metrics.DeleteEnvironmentCostMetric("pr-2", "team-a")
	metrics.DeleteEnvironmentCostMetric("pr-3", "team-a")
}

func TestNamespaceQuota_MaxActiveRejectPolicy(t *testing.T) {
	ctx := context.Background()
	scheme := buildQuotaTestScheme(t)
	now := time.Now().UTC()

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "team-reject",
			Annotations: map[string]string{
				AnnotationMaxActiveEnvironments: "1",
				AnnotationQuotaExceedPolicy:     QuotaPolicyReject,
			},
		},
	}

	env1 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-1",
			Namespace:         "team-reject",
			CreationTimestamp: metav1.NewTime(now.Add(-1 * time.Hour)),
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseRunning,
		},
	}

	env2 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-2",
			Namespace:         "team-reject",
			CreationTimestamp: metav1.NewTime(now),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(ns, env1, env2).
		Build()

	fakeEvents := k8sevents.NewFakeRecorder(20)
	r := &EnvironmentReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: events.NewRecorder(fakeEvents),
	}

	statusBase := env2.DeepCopy()
	_, done, err := r.reconcileNamespaceQuota(ctx, env2, statusBase)
	require.NoError(t, err)
	assert.True(t, done)

	cond := meta.FindStatusCondition(env2.Status.Conditions, ConditionQuotaReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "NamespaceQuotaExceeded", cond.Reason)
	assert.Equal(t, divergeiov1alpha1.PhaseFailed, env2.Status.Phase)

	// Existing environment must NOT be hibernated under reject policy
	var updatedEnv1 divergeiov1alpha1.Environment
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "pr-1", Namespace: "team-reject"}, &updatedEnv1))
	assert.NotEqual(t, "true", updatedEnv1.Annotations[metrics.AnnotationHibernated])

	metrics.DeleteEnvironmentCostMetric("pr-1", "team-reject")
	metrics.DeleteEnvironmentCostMetric("pr-2", "team-reject")
}

func TestNamespaceQuota_MaxHourlyCostUSD(t *testing.T) {
	ctx := context.Background()
	scheme := buildQuotaTestScheme(t)
	now := time.Now().UTC()

	// Default service cost in metrics.DefaultCostRateCard():
	// 0.25 vCPU * $0.04 + 0.5 GiB * $0.004 = $0.012/hr per environment.
	// Setting max-hourly-cost-usd to "0.020" allows 1 active environment ($0.012) but not 2 ($0.024).
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "team-budget",
			Annotations: map[string]string{
				AnnotationMaxHourlyCostUSD:  "0.020",
				AnnotationQuotaExceedPolicy: QuotaPolicyHibernateOldest,
			},
		},
	}

	env1 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-budget-1",
			Namespace:         "team-budget",
			CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseRunning,
		},
	}

	env2 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-budget-2",
			Namespace:         "team-budget",
			CreationTimestamp: metav1.NewTime(now),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(ns, env1, env2).
		Build()

	r := &EnvironmentReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	statusBase := env2.DeepCopy()
	_, done, err := r.reconcileNamespaceQuota(ctx, env2, statusBase)
	require.NoError(t, err)
	assert.False(t, done)

	// env1 should be hibernated to bring total hourly burn within $0.020/hr
	var updatedEnv1 divergeiov1alpha1.Environment
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "pr-budget-1", Namespace: "team-budget"}, &updatedEnv1))
	assert.Equal(t, "true", updatedEnv1.Annotations[metrics.AnnotationHibernated])

	cond := meta.FindStatusCondition(env2.Status.Conditions, ConditionQuotaReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)

	metrics.DeleteEnvironmentCostMetric("pr-budget-1", "team-budget")
	metrics.DeleteEnvironmentCostMetric("pr-budget-2", "team-budget")
}

func TestNamespaceQuota_MaxCNPGClustersExceeded(t *testing.T) {
	ctx := context.Background()
	scheme := buildQuotaTestScheme(t)

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "team-cnpg",
			Annotations: map[string]string{
				AnnotationMaxCNPGClusters: "1",
			},
		},
	}

	existingCNPG := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-cnpg-1",
			Namespace: "team-cnpg",
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Database: divergeiov1alpha1.EnvironmentDatabase{
				Mode: "snapshot",
			},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseRunning,
		},
	}

	newCNPG := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-cnpg-2",
			Namespace: "team-cnpg",
		},
		Spec: divergeiov1alpha1.EnvironmentSpec{
			Database: divergeiov1alpha1.EnvironmentDatabase{
				Mode: "fresh",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(ns, existingCNPG, newCNPG).
		Build()

	r := &EnvironmentReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	statusBase := newCNPG.DeepCopy()
	_, done, err := r.reconcileNamespaceQuota(ctx, newCNPG, statusBase)
	require.NoError(t, err)
	assert.True(t, done)

	cond := meta.FindStatusCondition(newCNPG.Status.Conditions, ConditionQuotaReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "MaxCNPGClustersExceeded", cond.Reason)
	assert.Equal(t, divergeiov1alpha1.PhaseFailed, newCNPG.Status.Phase)
}

func TestNamespaceQuota_HibernateScalesDownWorkloadsAndClaimOrdering(t *testing.T) {
	ctx := context.Background()
	scheme := buildQuotaTestScheme(t)
	now := time.Now().UTC()

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "team-scale",
			Annotations: map[string]string{
				AnnotationMaxActiveEnvironments: "1",
			},
		},
	}

	env1 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-victim",
			Namespace:         "team-scale",
			CreationTimestamp: metav1.NewTime(now.Add(-1 * time.Hour)),
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseRunning,
		},
	}

	replicas := int32(2)
	victimDep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-victim-api",
			Namespace: "team-scale",
			Labels: map[string]string{
				"divergedev.com/environment": "pr-victim",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
		},
	}

	env2 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-new",
			Namespace:         "team-scale",
			CreationTimestamp: metav1.NewTime(now),
		},
	}

	// 1. When Namespace Update fails, victim must NOT be hibernated or scaled down
	failUpdateClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(ns.DeepCopy(), env1.DeepCopy(), victimDep.DeepCopy(), env2.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					return fmt.Errorf("simulated optimistic concurrency conflict")
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()

	rFail := &EnvironmentReconciler{
		Client: failUpdateClient,
		Scheme: scheme,
	}

	env2Fail := env2.DeepCopy()
	_, _, err := rFail.reconcileNamespaceQuota(ctx, env2Fail, env2Fail.DeepCopy())
	require.Error(t, err)

	var unharmedVictim divergeiov1alpha1.Environment
	require.NoError(t, failUpdateClient.Get(ctx, types.NamespacedName{Name: "pr-victim", Namespace: "team-scale"}, &unharmedVictim))
	assert.NotEqual(t, "true", unharmedVictim.Annotations[metrics.AnnotationHibernated])

	var unharmedDep appsv1.Deployment
	require.NoError(t, failUpdateClient.Get(ctx, types.NamespacedName{Name: "pr-victim-api", Namespace: "team-scale"}, &unharmedDep))
	require.NotNil(t, unharmedDep.Spec.Replicas)
	assert.Equal(t, int32(2), *unharmedDep.Spec.Replicas)

	// 2. When Namespace Update succeeds, victim is hibernated AND its Deployment is scaled to 0 replicas
	okClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(ns, env1, victimDep, env2).
		Build()

	rOK := &EnvironmentReconciler{
		Client: okClient,
		Scheme: scheme,
	}

	_, done, err := rOK.reconcileNamespaceQuota(ctx, env2, env2.DeepCopy())
	require.NoError(t, err)
	assert.False(t, done)

	var hibernatedVictim divergeiov1alpha1.Environment
	require.NoError(t, okClient.Get(ctx, types.NamespacedName{Name: "pr-victim", Namespace: "team-scale"}, &hibernatedVictim))
	assert.Equal(t, "true", hibernatedVictim.Annotations[metrics.AnnotationHibernated])

	var scaledDep appsv1.Deployment
	require.NoError(t, okClient.Get(ctx, types.NamespacedName{Name: "pr-victim-api", Namespace: "team-scale"}, &scaledDep))
	require.NotNil(t, scaledDep.Spec.Replicas)
	assert.Equal(t, int32(0), *scaledDep.Spec.Replicas)

	metrics.DeleteEnvironmentCostMetric("pr-victim", "team-scale")
	metrics.DeleteEnvironmentCostMetric("pr-new", "team-scale")
}

func TestNamespaceQuota_DispatchesBudgetWebhookAlerts(t *testing.T) {
	ctx := context.Background()
	scheme := buildQuotaTestScheme(t)
	now := time.Now().UTC()

	var payloads []finops.BudgetAlertPayload
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p finops.BudgetAlertPayload
		require.NoError(t, json.NewDecoder(r.Body).Decode(&p))
		payloads = append(payloads, p)
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "team-finops",
			Annotations: map[string]string{
				AnnotationMaxActiveEnvironments: "5",
				AnnotationQuotaExceedPolicy:     QuotaPolicyReject,
			},
		},
	}

	var objs []client.Object
	objs = append(objs, ns)
	// 3 already running + 1 incoming = 4/5 (80% -> warning!)
	for i := 1; i <= 3; i++ {
		objs = append(objs, &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:              fmt.Sprintf("pr-%d", i),
				Namespace:         "team-finops",
				CreationTimestamp: metav1.NewTime(now.Add(-time.Duration(i) * time.Hour)),
			},
			Status: divergeiov1alpha1.EnvironmentStatus{Phase: divergeiov1alpha1.PhaseRunning},
		})
	}
	env4 := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-4",
			Namespace:         "team-finops",
			CreationTimestamp: metav1.NewTime(now),
		},
	}
	objs = append(objs, env4)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(objs...).
		Build()

	fakeEvents := k8sevents.NewFakeRecorder(20)
	r := &EnvironmentReconciler{
		Client:        fakeClient,
		Scheme:        scheme,
		Recorder:      events.NewRecorder(fakeEvents),
		BudgetAlerter: finops.NewBudgetAlertDispatcher(hookSrv.URL, hookSrv.Client()),
	}

	_, done, err := r.reconcileNamespaceQuota(ctx, env4, env4.DeepCopy())
	require.NoError(t, err)
	assert.False(t, done)
	require.Len(t, payloads, 1)
	assert.Equal(t, finops.SeverityWarning, payloads[0].Severity)
	assert.Equal(t, 80.0, payloads[0].UtilizationPercent)

	for i := 1; i <= 4; i++ {
		metrics.DeleteEnvironmentCostMetric(fmt.Sprintf("pr-%d", i), "team-finops")
	}
}

func TestNamespaceQuota_CountsHibernatedCNPGAndEmitsFailureEvent(t *testing.T) {
	ctx := context.Background()
	scheme := buildQuotaTestScheme(t)
	now := time.Now().UTC()

	var payloads []finops.BudgetAlertPayload
	var failWebhook bool
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failWebhook {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var p finops.BudgetAlertPayload
		require.NoError(t, json.NewDecoder(r.Body).Decode(&p))
		payloads = append(payloads, p)
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "team-cnpg-hib",
			Annotations: map[string]string{
				AnnotationMaxCNPGClusters: "5",
			},
		},
	}

	var objs []client.Object
	objs = append(objs, ns)
	// 4 hibernated CNPG environments still hold CNPG clusters -> 4/5 = 80% utilization!
	for i := 1; i <= 4; i++ {
		objs = append(objs, &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:              fmt.Sprintf("pr-hib-cnpg-%d", i),
				Namespace:         "team-cnpg-hib",
				CreationTimestamp: metav1.NewTime(now.Add(-time.Duration(i) * time.Hour)),
				Annotations: map[string]string{
					metrics.AnnotationHibernated: "true",
				},
			},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Database: divergeiov1alpha1.EnvironmentDatabase{Mode: "snapshot"},
			},
			Status: divergeiov1alpha1.EnvironmentStatus{Phase: divergeiov1alpha1.PhaseRunning},
		})
	}

	nonCNPGEnv := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-stateless",
			Namespace:         "team-cnpg-hib",
			CreationTimestamp: metav1.NewTime(now),
		},
	}
	objs = append(objs, nonCNPGEnv)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(objs...).
		Build()

	fakeEvents := k8sevents.NewFakeRecorder(20)
	alerter := finops.NewBudgetAlertDispatcher(hookSrv.URL, hookSrv.Client())
	alerter.Cooldown = 0
	r := &EnvironmentReconciler{
		Client:        fakeClient,
		Scheme:        scheme,
		Recorder:      events.NewRecorder(fakeEvents),
		BudgetAlerter: alerter,
	}

	_, done, err := r.reconcileNamespaceQuota(ctx, nonCNPGEnv, nonCNPGEnv.DeepCopy())
	require.NoError(t, err)
	assert.False(t, done)
	require.Len(t, payloads, 1)
	assert.Equal(t, 4, payloads[0].CNPGClusters)
	assert.Equal(t, 80.0, payloads[0].UtilizationPercent)

	// Drain initial events, then simulate webhook delivery failure -> expects Warning NotificationFailed event
	for len(fakeEvents.Events) > 0 {
		<-fakeEvents.Events
	}
	failWebhook = true
	_, _, err = r.reconcileNamespaceQuota(ctx, nonCNPGEnv, nonCNPGEnv.DeepCopy())
	require.NoError(t, err)

	var sawFailureEvent bool
	for len(fakeEvents.Events) > 0 {
		ev := <-fakeEvents.Events
		if strings.Contains(ev, "Warning NotificationFailed") {
			sawFailureEvent = true
		}
	}
	assert.True(t, sawFailureEvent, "expected Warning NotificationFailed event when budget webhook fails")

	metrics.DeleteEnvironmentCostMetric("pr-stateless", "team-cnpg-hib")
}

func TestNamespaceQuota_MaxTotalAndControllerDefaults(t *testing.T) {
	ctx := context.Background()
	scheme := buildQuotaTestScheme(t)
	now := time.Now().UTC()

	nsNoAnn := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "team-default-quota",
		},
	}

	// 1 hibernated + 1 failed = 2 existing non-terminating environments
	envHib := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-hib",
			Namespace:         "team-default-quota",
			CreationTimestamp: metav1.NewTime(now.Add(-4 * time.Hour)),
			Annotations: map[string]string{
				metrics.AnnotationHibernated: "true",
			},
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseRunning,
		},
	}
	envFailed := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-fail",
			Namespace:         "team-default-quota",
			CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
		},
		Status: divergeiov1alpha1.EnvironmentStatus{
			Phase: divergeiov1alpha1.PhaseFailed,
		},
	}
	envNew := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-new",
			Namespace:         "team-default-quota",
			CreationTimestamp: metav1.NewTime(now),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&divergeiov1alpha1.Environment{}).
		WithObjects(nsNoAnn, envHib, envFailed, envNew).
		Build()

	fakeEvents := k8sevents.NewFakeRecorder(20)
	r := &EnvironmentReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: events.NewRecorder(fakeEvents),
		Lifecycle: EnvironmentLifecycleConfig{
			DefaultMaxTotalEnvironments: 2,
			DefaultQuotaExceedPolicy:    QuotaPolicyReject,
			FailedTTL:                   2 * time.Hour,
		},
	}

	res, done, err := r.reconcileNamespaceQuota(ctx, envNew, envNew.DeepCopy())
	require.NoError(t, err)
	assert.True(t, done)
	assert.Greater(t, res.RequeueAfter, time.Duration(0), "QuotaReady=False should schedule FailedTTL requeue")

	cond := meta.FindStatusCondition(envNew.Status.Conditions, ConditionQuotaReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "MaxTotalEnvironmentsExceeded", cond.Reason)
	assert.Equal(t, divergeiov1alpha1.PhaseFailed, envNew.Status.Phase)
	assert.NotNil(t, envNew.Status.PhaseChangedAt)

	metrics.DeleteEnvironmentCostMetric("pr-hib", "team-default-quota")
	metrics.DeleteEnvironmentCostMetric("pr-fail", "team-default-quota")
	metrics.DeleteEnvironmentCostMetric("pr-new", "team-default-quota")
}
