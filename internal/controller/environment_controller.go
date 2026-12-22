package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/async"
	"github.com/divergedev/diverge/internal/changeset"
	"github.com/divergedev/diverge/internal/deployer"
	"github.com/divergedev/diverge/internal/events"
	"github.com/divergedev/diverge/internal/finops"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/multicluster"
	"github.com/divergedev/diverge/internal/notifier"
	"github.com/divergedev/diverge/internal/routing"
	divtesting "github.com/divergedev/diverge/internal/testing"
	"github.com/divergedev/diverge/pkg/database"
	"github.com/divergedev/diverge/pkg/features"
)

const environmentFinalizer = "divergedev.com/environment-protection"

// EnvironmentReconciler reconciles a Environment object
type EnvironmentReconciler struct {
	client.Client
	APIReader            client.Reader
	Scheme               *runtime.Scheme
	Recorder             *events.Recorder
	Router               routing.Router
	DatabaseProvider     database.DatabaseProvider
	ChangeDetector       changeset.ChangeDetector
	Notifier             notifier.Notifier
	StatusReporter       notifier.StatusReporter
	Deployer             deployer.Deployer
	TestRunner           divtesting.TestRunner
	AsyncProvisioner     async.Provisioner
	FeatureProvider      features.FeatureProvider
	BudgetAlerter        *finops.BudgetAlertDispatcher
	ClusterClients       multicluster.Resolver
	SetupJobImage        string
	SetupRunner          SetupRunner
	TunnelServerService  types.NamespacedName
	Lifecycle            EnvironmentLifecycleConfig
	WaitForServicesReady bool
}

func (r *EnvironmentReconciler) resolveTarget(ctx context.Context, env *divergeiov1alpha1.Environment) (*multicluster.Target, error) {
	if pinned, ok := multicluster.TargetFromContext(ctx); ok && pinned != nil {
		return pinned, nil
	}
	if !multicluster.IsRemoteEnv(env) {
		return &multicluster.Target{
			Name:     multicluster.LocalClusterName,
			IsRemote: false,
			Client:   r.Client,
		}, nil
	}
	resolver := r.ClusterClients
	if resolver == nil && r.Client != nil {
		resolver = multicluster.NewManager(r.Client, nil, nil, r.Scheme)
	}
	if resolver == nil {
		return nil, fmt.Errorf("multi-cluster resolver is not configured")
	}
	return resolver.Resolve(ctx, env)
}

func (r *EnvironmentReconciler) resolveTargetCluster(ctx context.Context, env *divergeiov1alpha1.Environment) (client.Client, string, bool, error) {
	target, err := r.resolveTarget(ctx, env)
	if err != nil {
		return nil, "", false, err
	}
	return target.Client, target.Name, target.IsRemote, nil
}

// +kubebuilder:rbac:groups=divergedev.com,resources=environments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=divergedev.com,resources=environments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=divergedev.com,resources=environments/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces;secrets;services;configmaps;events,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=security.istio.io,resources=authorizationpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways;httproutes;grpcroutes;referencegrants,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=argoproj.io,resources=applications;rollouts;analysistemplates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=http.keda.sh,resources=httpscaledobjects,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=serving.knative.dev,resources=services,verbs=get;list;watch;create;update;patch;delete

// Reconcile performs its designated operation.
func (r *EnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	var env divergeiov1alpha1.Environment
	if err := r.Get(ctx, req.NamespacedName, &env); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if tp := env.Annotations["divergedev.com/traceparent"]; tp != "" {
		ctx = otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier{"traceparent": tp})
	}
	ctx, span := otel.Tracer("diverge").Start(ctx, "Reconcile")
	defer span.End()
	span.SetAttributes(
		attribute.String("environment.name", env.Name),
		attribute.String("environment.namespace", env.Namespace),
	)

	logger := log.FromContext(ctx)

	startTime := time.Now()

	// Track reconcile outcome — single defer covers all return paths
	defer func() {
		metrics.ReconcileDuration.WithLabelValues("environment").Observe(time.Since(startTime).Seconds())

		if retErr != nil {
			metrics.ReconcileTotal.WithLabelValues("environment", "error").Inc()
			metrics.ReconcileOutcomes.WithLabelValues("error").Inc()
		} else {
			metrics.ReconcileTotal.WithLabelValues("environment", "success").Inc()
			metrics.ReconcileOutcomes.WithLabelValues("success").Inc()
		}

		// Update TTL, hibernation, terminating, and cost gauges if applicable.
		// Skip active-gauge updates on deletion path — handleTeardown deletes them on completion.
		if env.DeletionTimestamp.IsZero() {
			metrics.EstimateEnvironmentCost(&env, time.Now(), metrics.CostRateCardFromEnv())
			if env.Status.ExpiresAt != nil {
				remaining := time.Until(env.Status.ExpiresAt.Time).Seconds()
				if remaining < 0 && (env.Status.Phase == divergeiov1alpha1.PhaseTerminating || env.Status.Phase == divergeiov1alpha1.EnvironmentPhase("Expired")) {
					remaining = 0
				}
				metrics.EnvironmentTTLRemaining.WithLabelValues(
					env.Name, env.Namespace,
				).Set(remaining)
			}
			if env.Annotations[metrics.AnnotationHibernated] == "true" && env.Status.HibernatedAt != nil {
				hibSec := time.Since(env.Status.HibernatedAt.Time).Seconds()
				if hibSec < 0 {
					hibSec = 0
				}
				metrics.EnvironmentHibernatedSeconds.WithLabelValues(env.Name, env.Namespace).Set(hibSec)
			} else {
				metrics.EnvironmentHibernatedSeconds.DeleteLabelValues(env.Name, env.Namespace)
			}
		} else if controllerutil.ContainsFinalizer(&env, environmentFinalizer) {
			termSec := time.Since(env.DeletionTimestamp.Time).Seconds()
			if termSec < 0 {
				termSec = 0
			}
			metrics.EnvironmentTerminatingSeconds.WithLabelValues(env.Name, env.Namespace).Set(termSec)
		}
	}()

	// Capture a pre-mutation baseline for status patch diffs
	statusBase := env.DeepCopy()

	// 2. Handle deletion
	if !env.DeletionTimestamp.IsZero() {
		return r.handleTeardown(ctx, &env)
	}

	// Status follows the newest commit; reconcileLifecycle compares it with statusBase to tell a push.
	commitAdvanced := env.Status.CommitSHA != "" && env.Spec.Source.CommitSHA != "" && env.Status.CommitSHA != env.Spec.Source.CommitSHA
	if env.Spec.Source.CommitSHA != "" {
		env.Status.CommitSHA = env.Spec.Source.CommitSHA
	}

	// Initialize metrics from existing state
	for _, route := range env.Spec.Routing.AsyncRoutes {
		asyncActiveRoutes.WithLabelValues(string(route.Protocol)).Add(0)
	}

	// 3. Add finalizer
	if !controllerutil.ContainsFinalizer(&env, environmentFinalizer) {
		controllerutil.AddFinalizer(&env, environmentFinalizer)
		if err := r.Update(ctx, &env); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer: %w", err)
		}
		syncActiveEnvironmentsMetric(ctx, r.Client)
		for _, route := range env.Spec.Routing.AsyncRoutes {
			asyncActiveRoutes.WithLabelValues(string(route.Protocol)).Inc()
		}
		if r.Notifier != nil && !isPreviewGroupChildEnvironment(&env) {
			tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			priorCommentID := env.Status.CommentID
			if err := r.Notifier.PostEnvironmentCreated(tCtx, &env); err != nil {
				logger.Error(err, "failed to post environment created notification")
				r.Recorder.Event(&env, "Warning", "NotificationFailed", err.Error())
			}
			if env.Status.CommentID != priorCommentID {
				base := env.DeepCopy()
				base.Status.CommentID = priorCommentID
				if err := r.Status().Patch(ctx, &env, client.MergeFrom(base)); err != nil {
					logger.Error(err, "failed to record the notification comment ID")
				}
			}
		}
		if r.StatusReporter != nil && !isPreviewGroupChildEnvironment(&env) {
			notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := r.StatusReporter.PostCommitStatus(notifyCtx, &env, "pending", "Preview environment provisioning"); err != nil {
				logger.Error(err, "failed to post commit status")
			}
		}
		r.Recorder.Event(&env, "Normal", "Created", "Environment created")
		return ctrl.Result{}, nil
	}

	now := time.Now()
	if env.Status.CreatedAt == nil {
		if !env.CreationTimestamp.IsZero() {
			t := env.CreationTimestamp
			env.Status.CreatedAt = &t
		} else {
			mt := metav1.NewTime(now)
			env.Status.CreatedAt = &mt
		}
	}
	if res, done, err := r.reapIfHardLifetimeExpired(ctx, &env, now); done || err != nil {
		return res, err
	}

	if commitAdvanced {
		if err := r.recordPushActivity(ctx, &env, now); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		if res, done, err := r.reapIfFailedTTLExpired(ctx, &env, now); done || err != nil {
			return res, err
		}
	}

	// 5-7.7 Provisioning (Namespace, DB, Routing, Async, Banner, Features) with single-resolve pinned target
	provCtx, res, done, err := r.reconcileProvisioningWithTarget(ctx, &env, statusBase)
	if done {
		return res, err
	}

	// 8. Deploy (reusing the pinned target resolved during provisioning)
	res, done, err = r.reconcileDeploy(provCtx, &env, statusBase)
	if done {
		return res, err
	}

	// 9. Record ObservedGeneration only after provisioning and deploy succeed for this spec generation
	env.Status.ObservedGeneration = env.Generation

	// 10. Derive phase
	newPhase := derivePhase(env.Status.Conditions)
	oldPhase := env.Status.Phase
	env.Status.Phase = newPhase
	recordEnvironmentPhaseChange(&env, oldPhase, time.Now())

	if env.Status.Phase == divergeiov1alpha1.PhaseRunning {
		r.Recorder.Event(&env, "Normal", "Running", "Environment is up and running")
	}

	// 11. Lifecycle (TTL, Phase transitions, Testing)
	requeueAfter, res, done, err := r.reconcileLifecycle(ctx, &env, statusBase, oldPhase)
	if done {
		return res, err
	}

	// 12. Update status
	res, err = r.updateStatusWithRequeue(ctx, &env, statusBase, nil, requeueAfter)
	if err == nil && oldPhase != newPhase {
		metrics.EnvironmentTransitions.WithLabelValues(
			string(oldPhase), string(newPhase), env.Spec.Source.Provider,
		).Inc()
	}
	return res, err
}

func (r *EnvironmentReconciler) mapTunnelServerEndpointSliceToEnvironments(ctx context.Context, obj client.Object) []ctrl.Request {
	if obj == nil || r.TunnelServerService.Namespace == "" || r.TunnelServerService.Name == "" {
		return nil
	}
	if obj.GetNamespace() != r.TunnelServerService.Namespace {
		return nil
	}
	if obj.GetLabels()[discoveryv1.LabelServiceName] != r.TunnelServerService.Name {
		return nil
	}

	var envList divergeiov1alpha1.EnvironmentList
	if err := r.List(ctx, &envList); err != nil {
		return nil
	}

	var reqs []ctrl.Request
	for i := range envList.Items {
		env := &envList.Items[i]
		if !env.DeletionTimestamp.IsZero() {
			continue
		}
		if env.Spec.ServiceConfig == nil || !env.Spec.ServiceConfig.Tunnel {
			continue
		}
		reqs = append(reqs, ctrl.Request{
			NamespacedName: types.NamespacedName{
				Namespace: env.Namespace,
				Name:      env.Name,
			},
		})
	}
	return reqs
}

func isTunnelLeaseObject(obj client.Object) bool {
	if obj == nil {
		return false
	}
	labels := obj.GetLabels()
	if labels["divergedev.com/tunnel"] != "true" {
		return false
	}
	name := obj.GetName()
	return strings.HasPrefix(name, "diverge-tunnel-lease-") || strings.HasPrefix(name, "diverge-tlease-")
}

func leaseHolderIdentity(lease *coordinationv1.Lease) string {
	if lease == nil || lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *lease.Spec.HolderIdentity
}

func tunnelLeasePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return isTunnelLeaseObject(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return isTunnelLeaseObject(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return isTunnelLeaseObject(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldMatch := isTunnelLeaseObject(e.ObjectOld)
			newMatch := isTunnelLeaseObject(e.ObjectNew)
			if !oldMatch && !newMatch {
				return false
			}
			if oldMatch != newMatch {
				return true
			}
			oldLease, ok1 := e.ObjectOld.(*coordinationv1.Lease)
			newLease, ok2 := e.ObjectNew.(*coordinationv1.Lease)
			if !ok1 || !ok2 {
				return true
			}
			if leaseHolderIdentity(oldLease) != leaseHolderIdentity(newLease) {
				return true
			}
			if oldLease.DeletionTimestamp.IsZero() != newLease.DeletionTimestamp.IsZero() {
				return true
			}
			return oldLease.Labels["divergedev.com/preview-id"] != newLease.Labels["divergedev.com/preview-id"] ||
				oldLease.Labels["divergedev.com/service"] != newLease.Labels["divergedev.com/service"]
		},
	}
}

func (r *EnvironmentReconciler) mapTunnelLeaseToEnvironments(ctx context.Context, obj client.Object) []ctrl.Request {
	if !isTunnelLeaseObject(obj) || r.TunnelServerService.Namespace == "" || r.TunnelServerService.Name == "" {
		return nil
	}

	var envList divergeiov1alpha1.EnvironmentList
	if err := r.List(ctx, &envList); err != nil {
		return nil
	}

	leaseNS := obj.GetNamespace()
	leaseName := obj.GetName()
	leaseLabels := obj.GetLabels()
	leasePreview := leaseLabels["divergedev.com/preview-id"]
	leaseService := leaseLabels["divergedev.com/service"]

	var reqs []ctrl.Request
	for i := range envList.Items {
		env := &envList.Items[i]
		if !env.DeletionTimestamp.IsZero() {
			continue
		}
		if env.Spec.ServiceConfig == nil || !env.Spec.ServiceConfig.Tunnel {
			continue
		}
		targetNS, headerValue, serviceLabel := deployer.EnvironmentTunnelKey(env)
		if targetNS != leaseNS {
			continue
		}
		if leasePreview != "" {
			if leasePreview != headerValue || leaseService != serviceLabel {
				continue
			}
		} else if deployer.TunnelLeaseName(headerValue, serviceLabel) != leaseName {
			continue
		}
		reqs = append(reqs, ctrl.Request{
			NamespacedName: types.NamespacedName{
				Namespace: env.Namespace,
				Name:      env.Name,
			},
		})
	}
	return reqs
}

// SetupWithManager sets up the controller with the Manager.
func (r *EnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil && mgr != nil {
		r.APIReader = mgr.GetAPIReader()
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&divergeiov1alpha1.Environment{}).
		Owns(&batchv1.Job{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.mapBaselineDeploymentToEnvironments),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.mapConfigMapToEnvironments),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					o, ok1 := e.ObjectOld.(*corev1.ConfigMap)
					n, ok2 := e.ObjectNew.(*corev1.ConfigMap)
					return !ok1 || !ok2 || !reflect.DeepEqual(o.Data, n.Data) || !reflect.DeepEqual(o.BinaryData, n.BinaryData)
				},
			}))

	if r.TunnelServerService.Namespace != "" && r.TunnelServerService.Name != "" {
		matchesTunnelServer := func(obj client.Object) bool {
			return obj != nil &&
				obj.GetNamespace() == r.TunnelServerService.Namespace &&
				obj.GetLabels()[discoveryv1.LabelServiceName] == r.TunnelServerService.Name
		}
		b = b.Watches(&discoveryv1.EndpointSlice{}, handler.EnqueueRequestsFromMapFunc(r.mapTunnelServerEndpointSliceToEnvironments),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(e event.CreateEvent) bool { return matchesTunnelServer(e.Object) },
				UpdateFunc:  func(e event.UpdateEvent) bool { return matchesTunnelServer(e.ObjectNew) },
				DeleteFunc:  func(e event.DeleteEvent) bool { return matchesTunnelServer(e.Object) },
				GenericFunc: func(e event.GenericEvent) bool { return matchesTunnelServer(e.Object) },
			}))
		b = b.Watches(&coordinationv1.Lease{}, handler.EnqueueRequestsFromMapFunc(r.mapTunnelLeaseToEnvironments),
			builder.WithPredicates(tunnelLeasePredicate()))
	}

	if mgr != nil {
		if err := mgr.Add(startupMetricSyncRunnable{mgr: mgr, syncFn: syncActiveEnvironmentsMetric}); err != nil {
			return err
		}
	}

	return b.Complete(r)
}
