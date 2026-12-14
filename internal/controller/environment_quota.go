package controller

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/finops"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/previewgroup"
)

const (
	AnnotationMaxActiveEnvironments = "divergedev.com/max-active-environments"
	AnnotationMaxTotalEnvironments  = "divergedev.com/max-total-environments"
	AnnotationMaxCNPGClusters       = "divergedev.com/max-cnpg-clusters"
	AnnotationMaxHourlyCostUSD      = "divergedev.com/max-hourly-cost-usd"
	AnnotationQuotaExceedPolicy     = "divergedev.com/quota-exceed-policy"
	AnnotationQuotaLastAdmitted     = "divergedev.com/quota-last-admitted"
	QuotaPolicyHibernateOldest      = "hibernate-oldest"
	QuotaPolicyReject               = "reject"
	ConditionQuotaReady             = "QuotaReady"
)

var namespaceQuotaLocks sync.Map

func lockNamespaceQuota(namespace string) func() {
	val, _ := namespaceQuotaLocks.LoadOrStore(namespace, &sync.Mutex{})
	mu := val.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func usesCNPGCluster(env *divergeiov1alpha1.Environment) bool {
	if env == nil {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(env.Spec.Database.Mode))
	if mode == "cnpg" || mode == "fresh" || mode == "snapshot" {
		return true
	}
	prov := strings.ToLower(strings.TrimSpace(env.Annotations["divergedev.com/database-provider"]))
	if prov == "cnpg" || prov == "fresh" || prov == "snapshot" {
		return true
	}
	statusProv := strings.ToLower(strings.TrimSpace(env.Status.DatabaseProvider))
	return statusProv == "cnpg" || statusProv == "fresh" || statusProv == "snapshot"
}

func environmentLRUTimestamp(env *divergeiov1alpha1.Environment) time.Time {
	if env == nil {
		return time.Time{}
	}
	if raw := strings.TrimSpace(env.Annotations[metrics.AnnotationLastTrafficAt]); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			return parsed
		}
	}
	if !env.CreationTimestamp.IsZero() {
		return env.CreationTimestamp.Time
	}
	if env.Status.CreatedAt != nil && !env.Status.CreatedAt.IsZero() {
		return env.Status.CreatedAt.Time
	}
	return time.Time{}
}

func (r *EnvironmentReconciler) reconcileNamespaceQuota(ctx context.Context, env *divergeiov1alpha1.Environment, statusBase *divergeiov1alpha1.Environment) (ctrl.Result, bool, error) {
	if env == nil || r.Client == nil {
		return ctrl.Result{}, false, nil
	}

	unlock := lockNamespaceQuota(env.Namespace)
	defer unlock()

	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}

	ns := &corev1.Namespace{}
	if err := reader.Get(ctx, types.NamespacedName{Name: env.Namespace}, ns); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return ctrl.Result{}, false, nil
		}
		return ctrl.Result{}, false, fmt.Errorf("failed to get namespace %s for quota check: %w", env.Namespace, err)
	}
	if len(ns.Annotations) == 0 && r.Lifecycle.DefaultMaxActiveEnvironments <= 0 && r.Lifecycle.DefaultMaxTotalEnvironments <= 0 {
		return ctrl.Result{}, false, nil
	}

	var maxActive int
	if raw := strings.TrimSpace(ns.Annotations[AnnotationMaxActiveEnvironments]); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			maxActive = v
		}
	}
	if maxActive <= 0 && r.Lifecycle.DefaultMaxActiveEnvironments > 0 {
		maxActive = r.Lifecycle.DefaultMaxActiveEnvironments
	}

	var maxTotal int
	if raw := strings.TrimSpace(ns.Annotations[AnnotationMaxTotalEnvironments]); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			maxTotal = v
		}
	}
	if maxTotal <= 0 && r.Lifecycle.DefaultMaxTotalEnvironments > 0 {
		maxTotal = r.Lifecycle.DefaultMaxTotalEnvironments
	}

	var maxCNPG int
	if raw := strings.TrimSpace(ns.Annotations[AnnotationMaxCNPGClusters]); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			maxCNPG = v
		}
	}

	var maxHourlyCost float64
	if raw := strings.TrimPrefix(strings.TrimSpace(ns.Annotations[AnnotationMaxHourlyCostUSD]), "$"); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
			maxHourlyCost = v
		}
	}

	if maxActive <= 0 && maxTotal <= 0 && maxCNPG <= 0 && maxHourlyCost <= 0 {
		return ctrl.Result{}, false, nil
	}

	if env.Annotations[metrics.AnnotationHibernated] == "true" {
		meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
			Type:    ConditionQuotaReady,
			Status:  metav1.ConditionTrue,
			Reason:  "Hibernated",
			Message: "Environment is hibernated",
		})
		return ctrl.Result{}, false, nil
	}

	policy := strings.ToLower(strings.TrimSpace(ns.Annotations[AnnotationQuotaExceedPolicy]))
	if policy == "" {
		policy = strings.ToLower(strings.TrimSpace(r.Lifecycle.DefaultQuotaExceedPolicy))
	}
	if policy != QuotaPolicyReject {
		policy = QuotaPolicyHibernateOldest
	}

	var envList divergeiov1alpha1.EnvironmentList
	if err := reader.List(ctx, &envList, client.InNamespace(env.Namespace)); err != nil {
		return ctrl.Result{}, false, fmt.Errorf("failed to list environments in namespace %s: %w", env.Namespace, err)
	}

	now := time.Now()
	existingQuotaCond := meta.FindStatusCondition(env.Status.Conditions, ConditionQuotaReady)
	alreadyAdmitted := existingQuotaCond != nil && existingQuotaCond.Status == metav1.ConditionTrue && existingQuotaCond.Reason == "WithinQuota"

	if maxTotal > 0 && !alreadyAdmitted && env.Status.Phase != divergeiov1alpha1.PhaseRunning {
		otherTotal := 0
		for i := range envList.Items {
			item := &envList.Items[i]
			if item.Name == env.Name || !item.DeletionTimestamp.IsZero() {
				continue
			}
			if item.Status.Phase == divergeiov1alpha1.PhaseTerminating {
				continue
			}
			otherTotal++
		}
		if otherTotal+1 > maxTotal {
			msg := fmt.Sprintf("namespace %s quota exceeded: total environments %d exceeds max-total-environments=%d", env.Namespace, otherTotal+1, maxTotal)
			r.dispatchQuotaBudgetAlert(ctx, reader, finops.BudgetAlertInput{
				Namespace:             env.Namespace,
				Environment:           env.Name,
				MaxHourlyCostUSD:      maxHourlyCost,
				MaxActiveEnvironments: maxActive,
				MaxCNPGClusters:       maxCNPG,
				Policy:                policy,
				Exceeded:              true,
				Reason:                msg,
				NamespaceAnnotations:  ns.Annotations,
			}, env)
			meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
				Type:    ConditionQuotaReady,
				Status:  metav1.ConditionFalse,
				Reason:  "MaxTotalEnvironmentsExceeded",
				Message: msg,
			})
			env.Status.Phase = derivePhase(env.Status.Conditions)
			recordEnvironmentPhaseChange(env, statusBase.Status.Phase, now)
			if r.Recorder != nil && r.Recorder.EventRecorder != nil {
				r.Recorder.Event(env, "Warning", "QuotaExceeded", msg)
			}
			res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, nil, r.failedTTLRequeue(env, now))
			return res, true, retErr
		}
	}

	otherCNPGCount := 0
	for i := range envList.Items {
		item := &envList.Items[i]
		if item.Name == env.Name || !item.DeletionTimestamp.IsZero() {
			continue
		}
		if item.Status.Phase == divergeiov1alpha1.PhaseFailed ||
			item.Status.Phase == divergeiov1alpha1.EnvironmentPhase("Expired") ||
			item.Status.Phase == divergeiov1alpha1.PhaseTerminating {
			continue
		}
		if usesCNPGCluster(item) {
			otherCNPGCount++
		}
	}
	totalCNPG := otherCNPGCount
	if usesCNPGCluster(env) {
		totalCNPG++
	}

	if maxCNPG > 0 && usesCNPGCluster(env) {
		if totalCNPG > maxCNPG {
			msg := fmt.Sprintf("namespace %s quota exceeded: max-cnpg-clusters=%d", env.Namespace, maxCNPG)
			r.dispatchQuotaBudgetAlert(ctx, reader, finops.BudgetAlertInput{
				Namespace:             env.Namespace,
				Environment:           env.Name,
				MaxHourlyCostUSD:      maxHourlyCost,
				MaxActiveEnvironments: maxActive,
				CNPGClusters:          totalCNPG,
				MaxCNPGClusters:       maxCNPG,
				Policy:                policy,
				Exceeded:              true,
				Reason:                msg,
				NamespaceAnnotations:  ns.Annotations,
			}, env)
			meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
				Type:    ConditionQuotaReady,
				Status:  metav1.ConditionFalse,
				Reason:  "MaxCNPGClustersExceeded",
				Message: msg,
			})
			env.Status.Phase = derivePhase(env.Status.Conditions)
			recordEnvironmentPhaseChange(env, statusBase.Status.Phase, now)
			if r.Recorder != nil && r.Recorder.EventRecorder != nil {
				r.Recorder.Event(env, "Warning", "QuotaExceeded", msg)
			}
			res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, nil, r.failedTTLRequeue(env, now))
			return res, true, retErr
		}
	}

	var otherActive []*divergeiov1alpha1.Environment
	for i := range envList.Items {
		item := &envList.Items[i]
		if item.Name == env.Name || !item.DeletionTimestamp.IsZero() {
			continue
		}
		if item.Status.Phase == divergeiov1alpha1.PhaseFailed ||
			item.Status.Phase == divergeiov1alpha1.EnvironmentPhase("Expired") ||
			item.Status.Phase == divergeiov1alpha1.PhaseTerminating {
			continue
		}
		if item.Annotations[metrics.AnnotationHibernated] == "true" {
			continue
		}
		otherActive = append(otherActive, item)
	}

	sort.Slice(otherActive, func(i, j int) bool {
		ti := environmentLRUTimestamp(otherActive[i])
		tj := environmentLRUTimestamp(otherActive[j])
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return otherActive[i].Name < otherActive[j].Name
	})

	rateCard := metrics.CostRateCardFromEnv()
	selfCost := metrics.EstimateEnvironmentCost(env, now, rateCard).HourlyUSD

	sumHourlyCost := func(others []*divergeiov1alpha1.Environment) float64 {
		var sum float64
		for _, item := range others {
			sum += metrics.EstimateEnvironmentCost(item, now, rateCard).HourlyUSD
		}
		return sum
	}

	exceedsQuota := func(others []*divergeiov1alpha1.Environment) (bool, string) {
		if maxActive > 0 && len(others)+1 > maxActive {
			return true, fmt.Sprintf("namespace %s quota exceeded: active environments %d exceeds max-active-environments=%d", env.Namespace, len(others)+1, maxActive)
		}
		if maxHourlyCost > 0 {
			totalCost := sumHourlyCost(others) + selfCost
			if totalCost > maxHourlyCost+1e-9 {
				return true, fmt.Sprintf("namespace %s quota exceeded: hourly cost $%.3f/hr exceeds max-hourly-cost-usd=$%.3f/hr", env.Namespace, totalCost, maxHourlyCost)
			}
		}
		return false, ""
	}

	remainingActive := otherActive
	var victims []*divergeiov1alpha1.Environment
	for {
		exceeded, reasonMsg := exceedsQuota(remainingActive)
		if !exceeded {
			break
		}
		if policy == QuotaPolicyReject || len(remainingActive) == 0 {
			r.dispatchQuotaBudgetAlert(ctx, reader, finops.BudgetAlertInput{
				Namespace:             env.Namespace,
				Environment:           env.Name,
				HourlyCostUSD:         sumHourlyCost(remainingActive) + selfCost,
				MaxHourlyCostUSD:      maxHourlyCost,
				ActiveEnvironments:    len(remainingActive) + 1,
				MaxActiveEnvironments: maxActive,
				CNPGClusters:          totalCNPG,
				MaxCNPGClusters:       maxCNPG,
				Policy:                policy,
				Exceeded:              true,
				Reason:                reasonMsg,
				NamespaceAnnotations:  ns.Annotations,
			}, env)
			meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
				Type:    ConditionQuotaReady,
				Status:  metav1.ConditionFalse,
				Reason:  "NamespaceQuotaExceeded",
				Message: reasonMsg,
			})
			env.Status.Phase = derivePhase(env.Status.Conditions)
			recordEnvironmentPhaseChange(env, statusBase.Status.Phase, now)
			if r.Recorder != nil && r.Recorder.EventRecorder != nil {
				r.Recorder.Event(env, "Warning", "QuotaExceeded", reasonMsg)
			}
			res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, nil, r.failedTTLRequeue(env, now))
			return res, true, retErr
		}

		victims = append(victims, remainingActive[0])
		remainingActive = remainingActive[1:]
	}

	if !alreadyAdmitted || len(victims) > 0 {
		// Optimistic-concurrency claim on the Namespace object so concurrent controller replicas
		// cannot both admit environments against the same Namespace ResourceVersion.
		if ns.Annotations == nil {
			ns.Annotations = make(map[string]string)
		}
		ns.Annotations[AnnotationQuotaLastAdmitted] = fmt.Sprintf("%s@%d", env.Name, now.UnixNano())
		if err := r.Update(ctx, ns); err != nil && !apierrors.IsForbidden(err) {
			return ctrl.Result{}, false, fmt.Errorf("failed to record namespace quota admission claim for %s: %w", env.Name, err)
		}
	}

	for _, victim := range victims {
		if err := r.hibernateEnvironment(ctx, victim, now, rateCard); err != nil {
			return ctrl.Result{}, false, fmt.Errorf("failed to hibernate oldest environment %s for quota: %w", victim.Name, err)
		}
		if r.Recorder != nil && r.Recorder.EventRecorder != nil {
			r.Recorder.Event(victim, "Normal", "QuotaPreempted",
				fmt.Sprintf("Hibernated to free namespace quota for environment %s", env.Name))
			r.Recorder.Event(env, "Normal", "QuotaPreempted",
				fmt.Sprintf("Hibernated oldest environment %s to satisfy namespace quota", victim.Name))
		}
	}

	r.dispatchQuotaBudgetAlert(ctx, reader, finops.BudgetAlertInput{
		Namespace:             env.Namespace,
		Environment:           env.Name,
		HourlyCostUSD:         sumHourlyCost(remainingActive) + selfCost,
		MaxHourlyCostUSD:      maxHourlyCost,
		ActiveEnvironments:    len(remainingActive) + 1,
		MaxActiveEnvironments: maxActive,
		CNPGClusters:          totalCNPG,
		MaxCNPGClusters:       maxCNPG,
		Policy:                policy,
		NamespaceAnnotations:  ns.Annotations,
	}, env)

	meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
		Type:    ConditionQuotaReady,
		Status:  metav1.ConditionTrue,
		Reason:  "WithinQuota",
		Message: "Namespace FinOps and concurrency quotas satisfied",
	})
	return ctrl.Result{}, false, nil
}

func (r *EnvironmentReconciler) dispatchQuotaBudgetAlert(ctx context.Context, reader client.Reader, in finops.BudgetAlertInput, env *divergeiov1alpha1.Environment) {
	if r == nil || r.BudgetAlerter == nil {
		return
	}
	sent, sev, alertReason, err := r.BudgetAlerter.EvaluateAndNotify(ctx, reader, in)
	if err != nil {
		log.FromContext(ctx).Info("FinOps budget alert webhook delivery failed", "namespace", in.Namespace, "severity", sev, "error", err.Error())
		if r.Recorder != nil && r.Recorder.EventRecorder != nil && env != nil {
			r.Recorder.Event(env, "Warning", "NotificationFailed", err.Error())
		}
		return
	}
	if sent && sev == finops.SeverityWarning && !in.Exceeded && r.Recorder != nil && r.Recorder.EventRecorder != nil && env != nil {
		r.Recorder.Event(env, "Warning", "BudgetThresholdReached", alertReason)
	}
}

// recordPushActivity counts a new commit as traffic: it restarts the idle clock and wakes a
// preview that idled into hibernation. One attached to a PreviewGroup stays asleep, since the
// group serves its traffic.
func (r *EnvironmentReconciler) recordPushActivity(ctx context.Context, env *divergeiov1alpha1.Environment, now time.Time) error {
	patchTarget := env.DeepCopy()
	base := patchTarget.DeepCopy()
	if patchTarget.Annotations == nil {
		patchTarget.Annotations = make(map[string]string)
	}
	patchTarget.Annotations[metrics.AnnotationLastTrafficAt] = now.UTC().Format(time.RFC3339)
	if patchTarget.Annotations[metrics.AnnotationHibernated] == "true" && patchTarget.Annotations[previewgroup.AnnotationAttachedPreviewGroup] == "" {
		delete(patchTarget.Annotations, metrics.AnnotationHibernated)
		patchTarget.Annotations = metrics.RecordEnvironmentWake(patchTarget.Annotations, now)
	}
	if err := r.Patch(ctx, patchTarget, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("failed to record push activity on %s/%s: %w", env.Namespace, env.Name, err)
	}
	env.Annotations = patchTarget.Annotations
	env.ResourceVersion = patchTarget.ResourceVersion
	return nil
}

func (r *EnvironmentReconciler) hibernateEnvironment(ctx context.Context, targetEnv *divergeiov1alpha1.Environment, now time.Time, rateCard metrics.CostRateCard) error {
	if targetEnv == nil {
		return nil
	}
	if r.Client != nil {
		namespaces := []string{targetEnv.Namespace}
		if targetEnv.Spec.Deploy.Namespace == "create" {
			if pns := targetEnv.PreviewNamespace(); pns != "" && pns != targetEnv.Namespace {
				namespaces = append(namespaces, pns)
			}
		}

		zero := int32(0)
		for _, targetNS := range namespaces {
			var depList appsv1.DeploymentList
			if err := r.List(ctx, &depList,
				client.InNamespace(targetNS),
				client.MatchingLabels{"divergedev.com/environment": targetEnv.Name},
			); err != nil {
				if !runtime.IsNotRegisteredError(err) {
					return fmt.Errorf("failed to list deployments for hibernation of %s in %s: %w", targetEnv.Name, targetNS, err)
				}
			} else {
				for i := range depList.Items {
					dep := &depList.Items[i]
					if dep.Spec.Replicas != nil && *dep.Spec.Replicas == 0 {
						continue
					}
					depBase := dep.DeepCopy()
					dep.Spec.Replicas = &zero
					if err := r.Patch(ctx, dep, client.MergeFrom(depBase)); err != nil && !apierrors.IsNotFound(err) {
						return fmt.Errorf("failed to scale deployment %s/%s to zero: %w", dep.Namespace, dep.Name, err)
					}
				}
			}

			var stsList appsv1.StatefulSetList
			if err := r.List(ctx, &stsList,
				client.InNamespace(targetNS),
				client.MatchingLabels{"divergedev.com/environment": targetEnv.Name},
			); err != nil {
				if !runtime.IsNotRegisteredError(err) {
					return fmt.Errorf("failed to list statefulsets for hibernation of %s in %s: %w", targetEnv.Name, targetNS, err)
				}
			} else {
				for i := range stsList.Items {
					sts := &stsList.Items[i]
					if sts.Spec.Replicas != nil && *sts.Spec.Replicas == 0 {
						continue
					}
					stsBase := sts.DeepCopy()
					sts.Spec.Replicas = &zero
					if err := r.Patch(ctx, sts, client.MergeFrom(stsBase)); err != nil && !apierrors.IsNotFound(err) {
						return fmt.Errorf("failed to scale statefulset %s/%s to zero: %w", sts.Namespace, sts.Name, err)
					}
				}
			}
		}

		patchTarget := targetEnv.DeepCopy()
		base := patchTarget.DeepCopy()
		patchTarget.Annotations = metrics.RecordEnvironmentHibernated(patchTarget.Annotations, now)
		if err := r.Patch(ctx, patchTarget, client.MergeFrom(base)); err != nil {
			return err
		}
		targetEnv.ResourceVersion = patchTarget.ResourceVersion
	}
	targetEnv.Annotations = metrics.RecordEnvironmentHibernated(targetEnv.Annotations, now)

	// EstimateEnvironmentCost publishes the updated Prometheus cost gauge ($0 active compute while hibernated) as a side effect.
	metrics.EstimateEnvironmentCost(targetEnv, now, rateCard)
	return nil
}
