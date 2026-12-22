package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	internaldb "github.com/divergedev/diverge/internal/database"
)

func (r *EnvironmentReconciler) reconcileDeploy(ctx context.Context, env *divergeiov1alpha1.Environment, statusBase *divergeiov1alpha1.Environment) (ctrl.Result, bool, error) {
	ctx, span := otel.Tracer("diverge").Start(ctx, "reconcileDeploy")
	defer span.End()
	defer func() {
		if (statusBase == nil || statusBase.Annotations[internaldb.AnnotationDBCredentialRevision] == "") && env != nil && env.Annotations != nil {
			delete(env.Annotations, internaldb.AnnotationDBCredentialRevision)
		}
	}()

	prevFP := strings.TrimSpace(env.Annotations[AnnotationBaselineFingerprint])
	alreadyDeployedByDriftSync := false
	if prevFP != "" {
		_, synced, driftErr := r.reconcileBaselineDrift(ctx, env)
		if driftErr != nil {
			log.FromContext(ctx).Error(driftErr, "failed to evaluate baseline drift")
			meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
				Type:               "ServicesReady",
				Status:             metav1.ConditionFalse,
				ObservedGeneration: env.Generation,
				Reason:             "DeployFailed",
				Message:            driftErr.Error(),
			})
			env.Status.Phase = derivePhase(env.Status.Conditions)
			r.notifyFailed(ctx, env, driftErr.Error())
			res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, driftErr, 0)
			return res, true, retErr
		}
		alreadyDeployedByDriftSync = synced
	}

	if r.Deployer != nil && !alreadyDeployedByDriftSync {
		injectedInitialFP := false
		if prevFP == "" && !strings.EqualFold(strings.TrimSpace(env.Annotations[AnnotationDriftPolicy]), DriftPolicyIgnore) {
			if initialFP, fpErr := computeBaselineFingerprint(ctx, r.Client, env, r.APIReader); fpErr == nil && initialFP != "" {
				if env.Annotations == nil {
					env.Annotations = make(map[string]string)
				}
				env.Annotations[AnnotationBaselineFingerprint] = initialFP
				injectedInitialFP = true
			}
		}

		tCtxD, cancelD := context.WithTimeout(ctx, 15*time.Second)
		defer cancelD()
		if err := r.Deployer.Deploy(tCtxD, env); err != nil {
			if injectedInitialFP {
				delete(env.Annotations, AnnotationBaselineFingerprint)
			}
			meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
				Type:               "ServicesReady",
				Status:             metav1.ConditionFalse,
				ObservedGeneration: env.Generation,
				Reason:             "DeployFailed",
				Message:            err.Error(),
			})
			env.Status.Phase = derivePhase(env.Status.Conditions)
			r.notifyFailed(ctx, env, err.Error())
			res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, err, 0)
			return res, true, retErr
		}
		if injectedInitialFP {
			delete(env.Annotations, AnnotationBaselineFingerprint)
		}
	}

	if r.WaitForServicesReady && r.Deployer != nil {
		tCtxS, cancelS := context.WithTimeout(ctx, 15*time.Second)
		statuses, statusErr := r.Deployer.Status(tCtxS, env)
		cancelS()
		if statusErr != nil {
			if res, expired, reapErr := r.reapIfTTLExpired(ctx, env, time.Now()); expired || reapErr != nil {
				return res, true, reapErr
			}
			meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
				Type:               "ServicesReady",
				Status:             metav1.ConditionUnknown,
				ObservedGeneration: env.Generation,
				Reason:             "StatusCheckFailed",
				Message:            statusErr.Error(),
			})
			env.Status.Phase = derivePhase(env.Status.Conditions)
			res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, nil, 5*time.Second)
			return res, true, retErr
		}

		var degradedMsgs, progressingMsgs []string
		for _, s := range statuses {
			detail := s.Message
			if detail == "" {
				label := s.Name
				if label == "" {
					label = s.Service
				}
				if s.Health == "Healthy" && s.SyncStatus == "OutOfSync" {
					detail = fmt.Sprintf("%s: %s", label, s.SyncStatus)
				} else {
					detail = fmt.Sprintf("%s: %s", label, s.Health)
				}
			}
			switch s.Health {
			case "Degraded", "Failed":
				degradedMsgs = append(degradedMsgs, detail)
			case "Healthy":
				if s.SyncStatus == "OutOfSync" {
					progressingMsgs = append(progressingMsgs, detail)
				}
			default:
				progressingMsgs = append(progressingMsgs, detail)
			}
		}
		if len(degradedMsgs) > 0 {
			msg := strings.Join(degradedMsgs, "; ")
			meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
				Type:               "ServicesReady",
				Status:             metav1.ConditionFalse,
				ObservedGeneration: env.Generation,
				Reason:             "ServicesDegraded",
				Message:            msg,
			})
			env.Status.Phase = derivePhase(env.Status.Conditions)
			if r.StatusReporter != nil && !isPreviewGroupChildEnvironment(env) {
				notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				if err := r.StatusReporter.PostCommitStatus(notifyCtx, env, "failed", msg); err != nil {
					log.FromContext(ctx).Error(err, "failed to post commit status")
				}
				cancel()
			}
			r.notifyFailed(ctx, env, msg)
			res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, nil, 0)
			return res, true, retErr
		}
		if len(progressingMsgs) > 0 {
			if res, expired, reapErr := r.reapIfTTLExpired(ctx, env, time.Now()); expired || reapErr != nil {
				return res, true, reapErr
			}
			msg := strings.Join(progressingMsgs, "; ")
			meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
				Type:               "ServicesReady",
				Status:             metav1.ConditionUnknown,
				ObservedGeneration: env.Generation,
				Reason:             "ServicesProgressing",
				Message:            msg,
			})
			env.Status.Phase = derivePhase(env.Status.Conditions)
			res, retErr := r.updateStatusWithRequeue(ctx, env, statusBase, nil, 5*time.Second)
			return res, true, retErr
		}
	}

	meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
		Type:               "ServicesReady",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: env.Generation,
		Reason:             "ServicesDeployed",
		Message:            "Services deployed successfully",
	})
	if prevFP == "" {
		if _, _, driftErr := r.reconcileBaselineDrift(ctx, env); driftErr != nil {
			log.FromContext(ctx).Error(driftErr, "failed to evaluate baseline drift")
		}
	}
	return ctrl.Result{}, false, nil
}
