package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/database"
	"github.com/divergedev/diverge/internal/finops"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/multicluster"
)

func (r *EnvironmentReconciler) handleTeardown(ctx context.Context, env *divergeiov1alpha1.Environment) (ctrl.Result, error) {
	ctx, span := otel.Tracer("diverge").Start(ctx, "handleTeardown")
	defer span.End()

	// Clean up per-environment TTL and cost gauges to prevent cardinality leak
	metrics.EnvironmentTTLRemaining.DeleteLabelValues(env.Name, env.Namespace)
	metrics.DeleteEnvironmentCostMetric(env.Name, env.Namespace)

	if controllerutil.ContainsFinalizer(env, environmentFinalizer) {
		r.Recorder.Event(env, "Normal", "Terminating", "Teardown started")

		if r.StatusReporter != nil && !isPreviewGroupChildEnvironment(env) {
			notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := r.StatusReporter.PostCommitStatus(notifyCtx, env, "canceled", "Preview environment torn down"); err != nil {
				log.FromContext(ctx).Error(err, "failed to post commit status")
			}
		}

		if r.Notifier != nil && !isPreviewGroupChildEnvironment(env) {
			tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := r.Notifier.PostEnvironmentTeardown(tCtx, env); err != nil {
				log.FromContext(ctx).Error(err, "failed to post environment teardown notification")
				r.Recorder.Event(env, "Warning", "NotificationFailed", err.Error())
			}
		}

		var errs []error

		if r.Deployer != nil {
			tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			if err := r.Deployer.Teardown(tCtx, env); err != nil {
				errs = append(errs, fmt.Errorf("failed to teardown deployments: %w", err))
			}
			cancel()
		}

		// Teardown async routes
		if len(env.Spec.Routing.AsyncRoutes) > 0 && r.AsyncProvisioner != nil {
			for _, route := range env.Spec.Routing.AsyncRoutes {
				tCtxA, cancelA := context.WithTimeout(ctx, 15*time.Second)
				prov := r.resolveAsyncProvisioner(route)
				if err := prov.Teardown(tCtxA, env, route); err != nil {
					errs = append(errs, fmt.Errorf("failed to teardown async route %s/%s: %w", route.Protocol, route.Target, err))
					asyncTeardownsTotal.WithLabelValues(string(route.Protocol), "error").Inc()
				} else {
					asyncTeardownsTotal.WithLabelValues(string(route.Protocol), "success").Inc()
				}
				cancelA()
			}
		}

		tCtxR, cancelR := context.WithTimeout(ctx, 15*time.Second)
		if err := r.Router.Teardown(tCtxR, env); err != nil {
			errs = append(errs, fmt.Errorf("failed to teardown routing: %w", err))
		}
		cancelR()

		// Resolve target cluster once for database/secret/banner/feature/namespace teardown.
		// Only skip ValidationError when Status.TargetCluster was never committed to a remote spoke;
		// if a spoke target was already provisioned, retain the finalizer and retry until repaired or force-torn-down.
		resolvedTarget, targetErr := r.resolveTarget(ctx, env)
		var targetClient client.Client
		isRemote := false
		skipRemoteTargetCleanup := false
		if targetErr != nil {
			if _, isVal := multicluster.IsValidationError(targetErr); isVal && !multicluster.HasConfirmedRemoteTarget(env) {
				skipRemoteTargetCleanup = true
			} else {
				errs = append(errs, fmt.Errorf("failed to resolve target cluster for teardown: %w", targetErr))
				skipRemoteTargetCleanup = true
			}
		} else if resolvedTarget != nil {
			targetClient = resolvedTarget.Client
			isRemote = resolvedTarget.IsRemote
			ctx = multicluster.WithTarget(ctx, resolvedTarget)
		}

		recordedDedicatedProvider := strings.TrimSpace(env.Status.DatabaseProvider)
		hasPriorDedicatedDB := recordedDedicatedProvider != "" &&
			recordedDedicatedProvider != "shared" &&
			recordedDedicatedProvider != "none" &&
			recordedDedicatedProvider != "noop"
		isPureSharedGroupChild := env.Annotations != nil &&
			env.Annotations[annotationSharedGroupDB] == "true" &&
			!hasPriorDedicatedDB

		if !skipRemoteTargetCleanup && !isPureSharedGroupChild {
			tCtxDBResolve, cancelDBResolve := context.WithTimeout(ctx, 15*time.Second)
			dbProv, _, dbResolveErr := r.resolveDatabaseProviderWithContext(tCtxDBResolve, env, true)
			cancelDBResolve()
			if dbResolveErr != nil {
				errs = append(errs, fmt.Errorf("failed to resolve database provider for teardown: %w", dbResolveErr))
			} else if dbProv != nil {
				if dbProv != r.DatabaseProvider {
					defer closeDatabaseProvider(dbProv)
				}
				tCtxDB, cancelDB := context.WithTimeout(ctx, 15*time.Second)
				if err := dbProv.Teardown(tCtxDB, env); err != nil {
					errs = append(errs, fmt.Errorf("failed to teardown database: %w", err))
				}
				cancelDB()
			}
		}

		// Wait for preview workloads to be fully terminated before deleting
		// feature flag ConfigMaps or namespaces, preventing live preview pods
		// from encountering volume or ConfigMap missing errors during shutdown.
		var deployerStatusErr error
		if r.Deployer != nil {
			tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			status, err := r.Deployer.Status(tCtx, env)
			cancel()
			if err != nil {
				deployerStatusErr = err
				errs = append(errs, fmt.Errorf("failed to check deployer status during teardown: %w", err))
			} else if len(status) > 0 {
				log.FromContext(ctx).Info("Waiting for deployer resources to be fully deleted", "remaining", len(status))
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		}

		// Delete auto-provisioned database env Secret (after workloads have terminated)
		targetNS := env.WorkloadNamespace()
		if !skipRemoteTargetCleanup && targetClient != nil && deployerStatusErr == nil {
			if env.Spec.ServiceConfig == nil || !env.Spec.ServiceConfig.CloneBaseline || hasProvisionedDatabase(env) {
				for _, dbSecretName := range []string{
					database.EnvSecretName(env.Name),
					database.GroupEnvSecretName(env.Name),
				} {
					dbSecret := &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      dbSecretName,
							Namespace: targetNS,
						},
					}
					delSecCtx, cancelDelSec := context.WithTimeout(ctx, 15*time.Second)
					if err := targetClient.Delete(delSecCtx, dbSecret); err != nil && !apierrors.IsNotFound(err) {
						errs = append(errs, fmt.Errorf("failed to delete database env secret: %w", err))
					}
					cancelDelSec()
				}
			}

			// On remote spoke clusters in "same" namespace mode, OwnerReferences are omitted, so also clean up any banner ConfigMap.
			if isRemote && env.Spec.Deploy.Namespace != "create" {
				bannerNS := env.Namespace
				cmName := fmt.Sprintf("diverge-banner-%s", env.Name)
				if len(cmName) > 253 {
					cmName = cmName[:253]
				}
				bannerCM := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      cmName,
						Namespace: bannerNS,
					},
				}
				delCMCtx, cancelDelCM := context.WithTimeout(ctx, 15*time.Second)
				if err := targetClient.Delete(delCMCtx, bannerCM); err != nil && !apierrors.IsNotFound(err) {
					errs = append(errs, fmt.Errorf("failed to delete spoke banner configmap: %w", err))
				}
				cancelDelCM()
			}
		}

		// Teardown features (executed only after deployer workloads have terminated)
		if !skipRemoteTargetCleanup && deployerStatusErr == nil {
			if fp, fpErr := r.getFeatureProvider(ctx, env); fpErr != nil {
				errs = append(errs, fmt.Errorf("failed to resolve feature provider for teardown: %w", fpErr))
			} else if fp != nil {
				tCtxF, cancelF := context.WithTimeout(ctx, 15*time.Second)
				if err := fp.Teardown(tCtxF, env); err != nil {
					errs = append(errs, fmt.Errorf("failed to teardown features: %w", err))
				}
				cancelF()
			}
		}

		// C4: Wait for workloads to be fully deleted before deleting the namespace,
		// preventing finalizer deadlocks where the namespace enters Terminating
		// but resources still retain finalizers.
		if env.Spec.Deploy.Namespace == "create" && !skipRemoteTargetCleanup && targetClient != nil && deployerStatusErr == nil {
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: env.PreviewNamespace(),
				},
			}
			deleteCtx, cancelDelete := context.WithTimeout(ctx, 15*time.Second)
			err := targetClient.Delete(deleteCtx, ns)
			cancelDelete()
			if err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("failed to delete namespace: %w", err))
			}
		}

		if len(errs) > 0 && (env.Annotations["divergedev.com/force-teardown"] == "true" || (!env.DeletionTimestamp.IsZero() && time.Since(env.DeletionTimestamp.Time) > 15*time.Minute)) {
			log.FromContext(ctx).Info("Force-teardown threshold or annotation reached; bypassing teardown errors to release finalizer", "errors", errors.Join(errs...))
			if r.Recorder != nil {
				r.Recorder.Event(env, "Warning", "ForceTeardown", "Bypassed external teardown errors after timeout or force-teardown annotation")
			}
			errs = nil
		}

		if len(errs) > 0 {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, errors.Join(errs...)
		}

		// Persist historical FinOps cost/savings ledger entry before removing finalizer (best-effort; never blocks deletion)
		ledgerCtx, cancelLedger := context.WithTimeout(ctx, 5*time.Second)
		if ledgerErr := finops.RecordEnvironmentTeardown(ledgerCtx, r.Client, env, time.Now().UTC(), metrics.CostRateCardFromEnv()); ledgerErr != nil {
			log.FromContext(ctx).Error(ledgerErr, "failed to persist historical FinOps teardown record")
		}
		cancelLedger()

		controllerutil.RemoveFinalizer(env, environmentFinalizer)
		updateCtx, cancelUpdate := context.WithTimeout(ctx, 15*time.Second)
		err := r.Update(updateCtx, env)
		cancelUpdate()
		if err != nil {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, fmt.Errorf("failed to remove finalizer: %w", err)
		}

		metrics.ObserveEnvironmentLifetime(env, time.Now())
		metrics.EnvironmentTerminatingSeconds.DeleteLabelValues(env.Name, env.Namespace)
		metrics.EnvironmentHibernatedSeconds.DeleteLabelValues(env.Name, env.Namespace)
		syncActiveEnvironmentsMetric(ctx, r.Client)
		for _, route := range env.Spec.Routing.AsyncRoutes {
			asyncActiveRoutes.WithLabelValues(string(route.Protocol)).Dec()
		}

		r.Recorder.Event(env, "Normal", "Terminated", "Teardown complete")
	}
	return ctrl.Result{}, nil
}

func hasProvisionedDatabase(env *divergeiov1alpha1.Environment) bool {
	if env == nil {
		return false
	}
	isActiveProvider := func(raw string) bool {
		v := strings.ToLower(strings.TrimSpace(raw))
		return v != "" && v != "none" && v != "noop"
	}
	return isActiveProvider(env.Spec.Database.Mode) ||
		isActiveProvider(env.Status.DatabaseProvider) ||
		isActiveProvider(env.Annotations["divergedev.com/database-provider"]) ||
		strings.EqualFold(strings.TrimSpace(env.Annotations["divergedev.com/shared-group-db"]), "true")
}
