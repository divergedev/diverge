package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/events"
	"github.com/divergedev/diverge/pkg/auth"
	"github.com/divergedev/diverge/pkg/registry"
	pkgsandbox "github.com/divergedev/diverge/pkg/sandbox"
)

const (
	agentTaskFinalizer            = "divergedev.com/agenttask-finalizer"
	annotationActiveSince         = "divergedev.com/active-since"
	annotationProvisioningSince   = "divergedev.com/provisioning-since"
	AnnotationMaxActiveAgentTasks = "divergedev.com/max-active-agenttasks"
	conditionSandboxProvisioning  = "SandboxProvisioning"
	conditionSandboxActive        = "SandboxActive"
	conflictRequeueDelay          = 100 * time.Millisecond
)

var sandboxClaimGVK = schema.GroupVersionKind{
	Group:   "extensions.agents.x-k8s.io",
	Version: "v1beta1",
	Kind:    "SandboxClaim",
}

func parseTaskTimestampAnnotation(task *v1alpha1.AgentTask, key string) (time.Time, bool) {
	if task == nil || task.Annotations == nil {
		return time.Time{}, false
	}
	if raw := strings.TrimSpace(task.Annotations[key]); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func activeStartTime(task *v1alpha1.AgentTask) time.Time {
	if t, ok := parseTaskTimestampAnnotation(task, annotationActiveSince); ok {
		return t
	}
	if task == nil {
		return time.Time{}
	}
	if cond := meta.FindStatusCondition(task.Status.Conditions, conditionSandboxActive); cond != nil && cond.Status == metav1.ConditionTrue && !cond.LastTransitionTime.IsZero() {
		return cond.LastTransitionTime.Time
	}
	return task.CreationTimestamp.Time
}

func provisioningStartTime(task *v1alpha1.AgentTask) time.Time {
	if t, ok := parseTaskTimestampAnnotation(task, annotationProvisioningSince); ok {
		return t
	}
	if task == nil {
		return time.Time{}
	}
	if cond := meta.FindStatusCondition(task.Status.Conditions, conditionSandboxProvisioning); cond != nil && !cond.LastTransitionTime.IsZero() {
		return cond.LastTransitionTime.Time
	}
	return task.CreationTimestamp.Time
}

func setLifecycleCondition(conditions *[]metav1.Condition, cond metav1.Condition, forceRefresh bool) {
	if conditions == nil {
		return
	}
	meta.SetStatusCondition(conditions, cond)
	if forceRefresh {
		for i := range *conditions {
			if (*conditions)[i].Type == cond.Type {
				(*conditions)[i].LastTransitionTime = cond.LastTransitionTime
				break
			}
		}
	}
}

// TaskNotifier notifies external observers when an AgentTask changes phases.
type TaskNotifier interface {
	NotifyPhaseChange(ctx context.Context, task *v1alpha1.AgentTask, oldPhase, newPhase v1alpha1.AgentTaskPhase) error
}

// NoopTaskNotifier is a default no-op implementation of TaskNotifier.
type NoopTaskNotifier struct{}

// NotifyPhaseChange does nothing.
func (n *NoopTaskNotifier) NotifyPhaseChange(_ context.Context, _ *v1alpha1.AgentTask, _, _ v1alpha1.AgentTaskPhase) error {
	return nil
}

// SandboxLifecycleHook allows executing custom logic before/after provisioning and before teardown.
type SandboxLifecycleHook interface {
	PreProvision(ctx context.Context, task *v1alpha1.AgentTask) error
	PostProvision(ctx context.Context, task *v1alpha1.AgentTask, res *pkgsandbox.SandboxResult) error
	PreTeardown(ctx context.Context, task *v1alpha1.AgentTask) error
}

// FeatureGate provides dynamic feature enablement queries.
type FeatureGate interface {
	IsEnabled(ctx context.Context, feature string) bool
}

// StaticFeatureGate is a static implementation of FeatureGate.
type StaticFeatureGate struct {
	Enabled bool
}

// IsEnabled returns the configured static enablement state.
func (g *StaticFeatureGate) IsEnabled(_ context.Context, _ string) bool {
	return g.Enabled
}

// AgentTaskReconciler reconciles an AgentTask object.
type AgentTaskReconciler struct {
	client.Client
	Clientset                          kubernetes.Interface
	Scheme                             *runtime.Scheme
	Recorder                           *events.Recorder
	SandboxRegistry                    *registry.Registry[pkgsandbox.SandboxProvider]
	TokenMinter                        auth.Minter
	TokenStore                         auth.TokenStore
	TokenAuditor                       auth.TokenAuditor
	Notifier                           TaskNotifier
	LifecycleHook                      SandboxLifecycleHook
	FeatureGate                        FeatureGate
	DefaultProvider                    string
	DefaultTTLSecondsAfterFinished     int32
	DefaultMaxActiveTasks              int
	MaxEnvironmentTTL                  time.Duration
	OptInPreviewOnly                   bool
	DisableDefaultMacaroonEnvMutations bool
}

// +kubebuilder:rbac:groups=divergedev.com,resources=agenttasks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=divergedev.com,resources=agenttasks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=divergedev.com,resources=agenttasks/finalizers,verbs=update
// +kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

// Reconcile manages the AgentTask lifecycle.
func (r *AgentTaskReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res, err := r.reconcile(ctx, req)
	if apierrors.IsConflict(err) {
		// Expected when concurrent Pod/SandboxClaim/AgentTask watches race against an informer update.
		log.FromContext(ctx).V(1).Info("Requeuing AgentTask after optimistic-lock conflict", "agenttask", req.NamespacedName)
		return ctrl.Result{RequeueAfter: conflictRequeueDelay}, nil
	}
	return res, err
}

func (r *AgentTaskReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("agenttask", req.NamespacedName)

	task := &v1alpha1.AgentTask{}
	if err := r.Get(ctx, req.NamespacedName, task); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// 1. Handle Deletion
	if !task.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(task, agentTaskFinalizer) {
			logger.Info("Tearing down AgentTask sandbox", "task", task.Name)
			if r.LifecycleHook != nil {
				if err := r.LifecycleHook.PreTeardown(ctx, task); err != nil {
					logger.Error(err, "PreTeardown lifecycle hook failed")
				}
			}

			provider, err := r.resolveSandboxProvider(task)
			if err == nil && provider != nil {
				if interrupter, ok := provider.(pkgsandbox.SandboxInterrupter); ok {
					if relErr := interrupter.ReleaseInterruptHold(ctx, task); relErr != nil {
						logger.Error(relErr, "Failed to release checkpoint interrupt hold")
						return ctrl.Result{RequeueAfter: 5 * time.Second}, relErr
					}
				}
				if err := provider.Teardown(ctx, task); err != nil {
					logger.Error(err, "Failed to teardown sandbox")
					return ctrl.Result{RequeueAfter: 5 * time.Second}, err
				}
			}

			if err := r.cleanupTaskSecrets(ctx, task); err != nil {
				logger.Error(err, "Failed to cleanup task secrets")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}

			store := r.resolveTokenStore()
			delErr := store.DeleteToken(ctx, task.Name, task.Namespace)
			if delErr != nil && !errors.Is(delErr, auth.ErrTokenNotFound) {
				logger.Error(delErr, "Failed to delete token")
				if r.TokenAuditor != nil {
					_ = r.TokenAuditor.RecordEvent(ctx, auth.AuthEvent{
						Type:      auth.EventRevoke,
						TaskID:    task.Name,
						Namespace: task.Namespace,
						Principal: "diverge-controller",
						Success:   false,
						Reason:    delErr.Error(),
						Timestamp: time.Now(),
					})
				}
				return ctrl.Result{RequeueAfter: 5 * time.Second}, delErr
			}

			if r.TokenAuditor != nil {
				_ = r.TokenAuditor.RecordEvent(ctx, auth.AuthEvent{
					Type:      auth.EventRevoke,
					TaskID:    task.Name,
					Namespace: task.Namespace,
					Principal: "diverge-controller",
					Success:   true,
					Timestamp: time.Now(),
				})
			}

			controllerutil.RemoveFinalizer(task, agentTaskFinalizer)
			if err := r.Update(ctx, task); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// 2. Ensure Finalizer
	if !controllerutil.ContainsFinalizer(task, agentTaskFinalizer) {
		controllerutil.AddFinalizer(task, agentTaskFinalizer)
		if err := r.Update(ctx, task); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// 3. Dynamic Feature Gate Check
	if r.FeatureGate != nil && !r.FeatureGate.IsEnabled(ctx, "agent_sandbox") {
		if task.Status.Phase != v1alpha1.AgentTaskPhasePaused {
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			task.Status.Phase = v1alpha1.AgentTaskPhasePaused
			task.Status.Message = "Agent sandbox execution paused: feature gate 'agent_sandbox' is disabled"
			if err := r.Status().Patch(ctx, task, patch); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// 3b. Handle Terminal Phases before suspension controls or provider resolution.
	if task.Status.Phase == v1alpha1.AgentTaskPhaseCompleted ||
		task.Status.Phase == v1alpha1.AgentTaskPhaseFailed ||
		task.Status.Phase == v1alpha1.AgentTaskPhaseCheckpointed {
		if task.Status.Phase == v1alpha1.AgentTaskPhaseCheckpointed {
			provider, provErr := r.resolveSandboxProvider(task)
			if provErr != nil {
				return ctrl.Result{RequeueAfter: 2 * time.Second}, provErr
			}
			if provider != nil {
				if interrupter, ok := provider.(pkgsandbox.SandboxInterrupter); ok {
					if relErr := interrupter.ReleaseInterruptHold(ctx, task); relErr != nil {
						return ctrl.Result{RequeueAfter: 2 * time.Second}, relErr
					}
				}
				if tdErr := provider.Teardown(ctx, task); tdErr != nil {
					return ctrl.Result{RequeueAfter: 2 * time.Second}, tdErr
				}
			}
			_ = r.cleanupTaskSecrets(ctx, task)
		}
		if err := r.revokeToken(ctx, task, "task in terminal phase"); err != nil {
			return ctrl.Result{}, err
		}
		return r.reconcileTerminalTTL(ctx, task)
	}

	// 3c. Handle Declarative Interrupt Requests (spec.interrupt: terminate | checkpoint)
	// Also continue an already-initiated Pausing checkpoint even if spec.interrupt is cleared back to none.
	if task.Spec.Interrupt == v1alpha1.AgentTaskInterruptTerminate ||
		task.Spec.Interrupt == v1alpha1.AgentTaskInterruptCheckpoint ||
		task.Status.Phase == v1alpha1.AgentTaskPhasePausing {
		provider, provErr := r.resolveSandboxProvider(task)
		if provErr != nil {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, provErr
		}
		if handled, res, intErr := r.reconcileInterrupt(ctx, task, provider); handled {
			return res, intErr
		}
	}

	// 4. Handle Suspended State
	if task.Spec.Suspended {
		if provider, err := r.resolveSandboxProvider(task); err == nil && provider != nil {
			if suspender, ok := provider.(pkgsandbox.SandboxSuspender); ok {
				if err := suspender.Suspend(ctx, task); err != nil {
					return ctrl.Result{}, err
				}
			} else if task.Spec.Sandbox.Provider == "pod" || task.Spec.Sandbox.Provider == "k8s-pod" {
				if err := provider.Teardown(ctx, task); err != nil {
					return ctrl.Result{}, err
				}
			}
		}
		if err := r.setLinkedPreviewEnvironmentHibernated(ctx, task, true); err != nil {
			return ctrl.Result{}, err
		}
		if task.Status.Phase != v1alpha1.AgentTaskPhasePaused {
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			oldPhase := task.Status.Phase
			task.Status.Phase = v1alpha1.AgentTaskPhasePaused
			if task.Status.Message == "" || task.Status.Message == "Sandbox active and ready" || task.Status.Message == "Task resumed and active" {
				task.Status.Message = "Task execution paused by spec.suspended"
			}
			if task.Spec.Sandbox.Provider == "pod" || task.Spec.Sandbox.Provider == "k8s-pod" {
				task.Status.SandboxPodName = ""
			}
			now := metav1.Now()
			if oldPhase == v1alpha1.AgentTaskPhaseProvisioning {
				setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
					Type:               conditionSandboxProvisioning,
					Status:             metav1.ConditionFalse,
					Reason:             "Suspended",
					Message:            task.Status.Message,
					ObservedGeneration: task.Generation,
					LastTransitionTime: now,
				}, false)
			}
			setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
				Type:               conditionSandboxActive,
				Status:             metav1.ConditionFalse,
				Reason:             "Suspended",
				Message:            task.Status.Message,
				ObservedGeneration: task.Generation,
				LastTransitionTime: now,
			}, false)
			if err := r.Status().Patch(ctx, task, patch); err != nil {
				return ctrl.Result{}, err
			}
			r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
		}
		if err := r.revokeToken(ctx, task, "paused by spec.suspended"); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// 5. Resolve Sandbox Provider
	provider, err := r.resolveSandboxProvider(task)
	if err != nil {
		patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
		oldPhase := task.Status.Phase
		now := metav1.Now()
		task.Status.Phase = v1alpha1.AgentTaskPhaseFailed
		task.Status.Message = fmt.Sprintf("Failed to resolve sandbox provider: %v", err)
		if task.Status.CompletionTime == nil {
			task.Status.CompletionTime = &now
		}
		_ = r.Status().Patch(ctx, task, patch)
		r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
		return ctrl.Result{}, err
	}

	// 6. Lifecycle State Machine
	switch task.Status.Phase {
	case "", v1alpha1.AgentTaskPhasePending:
		logger.Info("Provisioning sandbox for AgentTask", "task", task.Name)

		if res, done, qErr := r.checkNamespaceAgentTaskQuota(ctx, task); done || qErr != nil {
			return res, qErr
		}

		if err := r.mintAndSaveToken(ctx, task); err != nil {
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			task.Status.Phase = v1alpha1.AgentTaskPhasePending
			task.Status.Message = fmt.Sprintf("Token provisioning failed (retrying): %v", err)
			_ = r.Status().Patch(ctx, task, patch)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, err
		}

		if r.LifecycleHook != nil {
			if err := r.LifecycleHook.PreProvision(ctx, task); err != nil {
				logger.Error(err, "PreProvision lifecycle hook failed")
			}
		}

		if err := r.reconcileTaskSecrets(ctx, task); err != nil {
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			task.Status.Phase = v1alpha1.AgentTaskPhasePending
			task.Status.Message = fmt.Sprintf("Task secret provisioning failed (retrying): %v", err)
			_ = r.Status().Patch(ctx, task, patch)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, err
		}

		if err := r.reconcileTaskNetworkPolicy(ctx, task); err != nil {
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			task.Status.Phase = v1alpha1.AgentTaskPhasePending
			task.Status.Message = fmt.Sprintf("Task NetworkPolicy reconciliation failed (retrying): %v", err)
			_ = r.Status().Patch(ctx, task, patch)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, err
		}

		res, err := provider.Provision(ctx, task)
		if err != nil {
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			task.Status.Phase = v1alpha1.AgentTaskPhasePending
			task.Status.Message = fmt.Sprintf("Provisioning failed (retrying): %v", err)
			_ = r.Status().Patch(ctx, task, patch)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, err
		}

		if r.LifecycleHook != nil {
			if err := r.LifecycleHook.PostProvision(ctx, task, res); err != nil {
				logger.Error(err, "PostProvision lifecycle hook failed")
			}
		}

		baseTask := task.DeepCopy()
		oldPhase := task.Status.Phase
		task.Status.SandboxClaimRef = res.ClaimName
		task.Status.SandboxPodName = res.PodName
		task.Status.SandboxIP = res.PodIP
		task.Status.Message = res.Message
		if err := r.reconcileLinkedPreviewEnvironment(ctx, task); err != nil {
			logger.Error(err, "Failed to reconcile linked preview environment")
		}
		now := metav1.Now()
		if res.Ready {
			setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
				Type:               conditionSandboxActive,
				Status:             metav1.ConditionTrue,
				Reason:             "SandboxReady",
				Message:            "Sandbox provisioned and active",
				ObservedGeneration: task.Generation,
				LastTransitionTime: now,
			}, true)
		} else {
			setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
				Type:               conditionSandboxProvisioning,
				Status:             metav1.ConditionTrue,
				Reason:             "ProvisioningStarted",
				Message:            fmt.Sprintf("Provisioned sandbox %s", res.ClaimName),
				ObservedGeneration: task.Generation,
				LastTransitionTime: now,
			}, true)
		}
		baseTask.ObjectMeta = *task.ObjectMeta.DeepCopy()

		patch := client.MergeFromWithOptions(baseTask, client.MergeFromWithOptimisticLock{})
		if res.Ready {
			task.Status.Phase = v1alpha1.AgentTaskPhaseActive
		} else {
			task.Status.Phase = v1alpha1.AgentTaskPhaseProvisioning
		}

		if err := r.Status().Patch(ctx, task, patch); err != nil {
			return ctrl.Result{}, err
		}
		if task.Status.Phase == v1alpha1.AgentTaskPhaseActive {
			r.recordEvent(task, corev1.EventTypeNormal, "SandboxActive", "Sandbox provisioned and active")
		} else {
			r.recordEvent(task, corev1.EventTypeNormal, "SandboxProvisioning", fmt.Sprintf("Provisioned sandbox %s", res.ClaimName))
		}
		r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
		return ctrl.Result{RequeueAfter: 3 * time.Second}, nil

	case v1alpha1.AgentTaskPhaseProvisioning:
		startTime := provisioningStartTime(task)
		if task.Spec.Sandbox.ProvisioningTimeoutSeconds > 0 && !startTime.IsZero() &&
			time.Since(startTime) > time.Duration(task.Spec.Sandbox.ProvisioningTimeoutSeconds)*time.Second {
			if err := provider.Teardown(ctx, task); err != nil {
				logger.Error(err, "Failed to teardown sandbox after provisioning timeout")
				_ = r.revokeToken(ctx, task, "sandbox provisioning timeout exceeded")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
			_ = r.cleanupTaskSecrets(ctx, task)
			if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal || (task.Spec.Preview != nil && task.Spec.Preview.Enabled) {
				if err := r.setLinkedPreviewEnvironmentHibernated(ctx, task, true); err != nil {
					logger.Error(err, "Failed to hibernate linked preview environment after provisioning timeout")
					return ctrl.Result{RequeueAfter: 5 * time.Second}, err
				}
			}
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			oldPhase := task.Status.Phase
			now := metav1.Now()
			task.Status.Phase = v1alpha1.AgentTaskPhaseFailed
			task.Status.TerminationReason = "ProvisioningTimeout"
			task.Status.Message = fmt.Sprintf("Sandbox provisioning timed out after %ds", task.Spec.Sandbox.ProvisioningTimeoutSeconds)
			if task.Status.CompletionTime == nil {
				task.Status.CompletionTime = &now
			}
			if err := r.Status().Patch(ctx, task, patch); err != nil {
				return ctrl.Result{}, err
			}
			r.recordEvent(task, corev1.EventTypeWarning, "ProvisioningTimeout", task.Status.Message)
			r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
			if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal {
				if err := r.revokeToken(ctx, task, "sandbox provisioning timeout exceeded"); err != nil {
					return ctrl.Result{}, err
				}
			}
			return r.reconcileTerminalTTL(ctx, task)
		}

		sbStatus, err := provider.Status(ctx, task)
		if err != nil {
			logger.Error(err, "Error polling sandbox status")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		if handled, res, termErr := r.handleTerminalSandboxPhase(ctx, task, sbStatus); handled {
			return res, termErr
		}

		baseTask := task.DeepCopy()
		oldPhase := task.Status.Phase
		applySandboxStatus(task, sbStatus)
		task.Status.Message = sbStatus.Message
		if err := r.reconcileLinkedPreviewEnvironment(ctx, task); err != nil {
			logger.Error(err, "Failed to reconcile linked preview environment")
		}
		if sbStatus.Ready && oldPhase != v1alpha1.AgentTaskPhaseActive {
			setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
				Type:               conditionSandboxActive,
				Status:             metav1.ConditionTrue,
				Reason:             "SandboxReady",
				Message:            "Sandbox active and ready",
				ObservedGeneration: task.Generation,
				LastTransitionTime: metav1.Now(),
			}, false)
		}
		baseTask.ObjectMeta = *task.ObjectMeta.DeepCopy()
		if sbStatus.Ready {
			task.Status.Phase = v1alpha1.AgentTaskPhaseActive
			task.Status.Message = "Sandbox active and ready"
		}

		if !equality.Semantic.DeepEqual(baseTask.Status, task.Status) {
			patch := client.MergeFromWithOptions(baseTask, client.MergeFromWithOptimisticLock{})
			if err := r.Status().Patch(ctx, task, patch); err != nil {
				return ctrl.Result{}, err
			}
		}
		if task.Status.Phase == v1alpha1.AgentTaskPhaseActive && oldPhase != v1alpha1.AgentTaskPhaseActive {
			r.recordEvent(task, corev1.EventTypeNormal, "SandboxActive", "Sandbox active and ready")
		}
		r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
		if !sbStatus.Ready {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil

	case v1alpha1.AgentTaskPhaseActive:
		// Check sandbox execution timeout from active start time (or CreationTimestamp)
		startTime := activeStartTime(task)
		if task.Spec.Sandbox.TimeoutSeconds > 0 && !startTime.IsZero() {
			if time.Since(startTime) > time.Duration(task.Spec.Sandbox.TimeoutSeconds)*time.Second {
				if err := provider.Teardown(ctx, task); err != nil {
					logger.Error(err, "Failed to teardown timed-out sandbox")
					_ = r.revokeToken(ctx, task, "sandbox timeout exceeded")
					return ctrl.Result{RequeueAfter: 5 * time.Second}, err
				}
				patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
				oldPhase := task.Status.Phase
				now := metav1.Now()
				task.Status.Phase = v1alpha1.AgentTaskPhaseFailed
				task.Status.Message = fmt.Sprintf("Sandbox execution timed out after %ds", task.Spec.Sandbox.TimeoutSeconds)
				if task.Status.CompletionTime == nil {
					task.Status.CompletionTime = &now
				}
				if err := r.Status().Patch(ctx, task, patch); err != nil {
					return ctrl.Result{}, err
				}
				r.recordEvent(task, corev1.EventTypeWarning, "ExecutionTimeout", task.Status.Message)
				r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
				if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal {
					_ = r.setLinkedPreviewEnvironmentHibernated(ctx, task, true)
					if err := r.revokeToken(ctx, task, "sandbox timeout exceeded"); err != nil {
						return ctrl.Result{}, err
					}
				}
				return r.reconcileTerminalTTL(ctx, task)
			}
		}

		// Check iteration, USD budget, and token budget limits
		if exceeded, reason := r.checkBudgetOrIterationLimit(task); exceeded {
			if suspender, ok := provider.(pkgsandbox.SandboxSuspender); ok {
				if err := suspender.Suspend(ctx, task); err != nil {
					return ctrl.Result{}, err
				}
			} else if task.Spec.Sandbox.Provider == "pod" || task.Spec.Sandbox.Provider == "k8s-pod" {
				if err := provider.Teardown(ctx, task); err != nil {
					return ctrl.Result{}, err
				}
			}
			if err := r.setLinkedPreviewEnvironmentHibernated(ctx, task, true); err != nil {
				return ctrl.Result{}, err
			}
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			oldPhase := task.Status.Phase
			task.Status.Phase = v1alpha1.AgentTaskPhasePaused
			task.Status.Message = reason
			if task.Spec.Sandbox.Provider == "pod" || task.Spec.Sandbox.Provider == "k8s-pod" {
				task.Status.SandboxPodName = ""
			}
			setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
				Type:               conditionSandboxActive,
				Status:             metav1.ConditionFalse,
				Reason:             "LimitExceeded",
				Message:            reason,
				ObservedGeneration: task.Generation,
				LastTransitionTime: metav1.Now(),
			}, false)
			if err := r.Status().Patch(ctx, task, patch); err != nil {
				return ctrl.Result{}, err
			}
			r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
			if err := r.revokeToken(ctx, task, reason); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}

		// Re-mint token if budgetUSD or budgetTokens was bumped while Active (e.g. via /diverge budget)
		if err := r.ensureActiveTokenMatchesSpec(ctx, task); err != nil {
			logger.Error(err, "Failed to refresh token after spec budget update")
		}

		// Periodic health check, terminal sandbox detection, and linked preview environment sync
		sbStatus, err := provider.Status(ctx, task)
		if err == nil && sbStatus != nil {
			if handled, res, termErr := r.handleTerminalSandboxPhase(ctx, task, sbStatus); handled {
				return res, termErr
			}
		}
		baseTask := task.DeepCopy()
		if err == nil && sbStatus != nil {
			applySandboxStatus(task, sbStatus)
		}
		if err := r.reconcileLinkedPreviewEnvironment(ctx, task); err != nil {
			logger.Error(err, "Failed to reconcile linked preview environment")
		}
		baseTask.ObjectMeta = *task.ObjectMeta.DeepCopy()
		if !equality.Semantic.DeepEqual(baseTask.Status, task.Status) {
			patch := client.MergeFromWithOptions(baseTask, client.MergeFromWithOptimisticLock{})
			if err := r.Status().Patch(ctx, task, patch); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil

	case v1alpha1.AgentTaskPhasePaused:
		if !task.Spec.Suspended {
			if exceeded, reason := r.checkBudgetOrIterationLimit(task); exceeded {
				if err := r.revokeToken(ctx, task, reason); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{}, nil
			}
			if task.Annotations != nil && (task.Annotations[annotationActiveSince] != "" || task.Annotations[annotationProvisioningSince] != "") {
				metaPatch := client.MergeFrom(task.DeepCopy())
				delete(task.Annotations, annotationActiveSince)
				delete(task.Annotations, annotationProvisioningSince)
				savedStatus := task.Status.DeepCopy()
				if err := r.Patch(ctx, task, metaPatch); err != nil {
					return ctrl.Result{}, err
				}
				restoreReconcilerStatus(task, savedStatus)
			}
			if err := r.setLinkedPreviewEnvironmentHibernated(ctx, task, false); err != nil {
				return ctrl.Result{}, err
			}
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			oldPhase := task.Status.Phase
			if task.Status.SandboxPodName != "" {
				if sbStatus, sbErr := provider.Status(ctx, task); sbErr == nil && sbStatus != nil {
					if sbStatus.Phase == "Failed" || sbStatus.Phase == "Succeeded" || sbStatus.Message == "Sandbox pod not found" || sbStatus.Message == "SandboxClaim not found" {
						task.Status.SandboxPodName = ""
					}
				}
			}
			if task.Status.SandboxPodName != "" {
				// Re-mint capability token with updated budget/token limits and fresh expiry
				if err := r.mintAndSaveToken(ctx, task); err != nil {
					return ctrl.Result{}, err
				}
				if suspender, ok := provider.(pkgsandbox.SandboxSuspender); ok {
					if err := suspender.Resume(ctx, task); err != nil {
						return ctrl.Result{}, err
					}
				}
				task.Status.Phase = v1alpha1.AgentTaskPhaseActive
				task.Status.Message = "Task resumed and active"
				setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
					Type:               conditionSandboxActive,
					Status:             metav1.ConditionTrue,
					Reason:             "Resumed",
					Message:            "Task resumed and active",
					ObservedGeneration: task.Generation,
					LastTransitionTime: metav1.Now(),
				}, true)
			} else {
				task.Status.Phase = v1alpha1.AgentTaskPhasePending
				task.Status.Message = "Task resumed, awaiting provisioning"
			}
			task.Status.LastMeterRequestIDs = nil
			if err := r.Status().Patch(ctx, task, patch); err != nil {
				return ctrl.Result{}, err
			}
			r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
			return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
		}
		return ctrl.Result{}, nil
	}

	return ctrl.Result{}, nil
}

func (r *AgentTaskReconciler) notifyPhaseChange(ctx context.Context, task *v1alpha1.AgentTask, oldPhase, newPhase v1alpha1.AgentTaskPhase) {
	if r.Notifier == nil || oldPhase == newPhase || task.Spec.OrchestrationMode == v1alpha1.AgentTaskOrchestrationModeExternal {
		return
	}
	_ = r.Notifier.NotifyPhaseChange(ctx, task, oldPhase, newPhase)
}

func (r *AgentTaskReconciler) reconcileTerminalTTL(ctx context.Context, task *v1alpha1.AgentTask) (ctrl.Result, error) {
	var ttlSeconds int32
	if task.Spec.TTLSecondsAfterFinished != nil {
		ttlSeconds = *task.Spec.TTLSecondsAfterFinished
	} else if r.DefaultTTLSecondsAfterFinished > 0 {
		ttlSeconds = r.DefaultTTLSecondsAfterFinished
	} else {
		return ctrl.Result{}, nil
	}
	ttl := time.Duration(ttlSeconds) * time.Second
	if task.Status.CompletionTime == nil || task.Status.CompletionTime.IsZero() {
		patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
		now := metav1.Now()
		task.Status.CompletionTime = &now
		if err := r.Status().Patch(ctx, task, patch); err != nil {
			return ctrl.Result{}, err
		}
		if ttl > 0 {
			return ctrl.Result{RequeueAfter: ttl}, nil
		}
	}
	remaining := time.Until(task.Status.CompletionTime.Add(ttl))
	if remaining > 0 {
		return ctrl.Result{RequeueAfter: remaining}, nil
	}
	if err := r.Delete(ctx, task); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func applySandboxStatus(task *v1alpha1.AgentTask, sbStatus *pkgsandbox.SandboxStatus) {
	if task == nil || sbStatus == nil {
		return
	}
	if sbStatus.PodName != "" {
		task.Status.SandboxPodName = sbStatus.PodName
	}
	if sbStatus.PodIP != "" {
		task.Status.SandboxIP = sbStatus.PodIP
	}
	if sbStatus.StartedAt != nil && task.Status.StartedAt == nil {
		task.Status.StartedAt = sbStatus.StartedAt.DeepCopy()
	}
	if sbStatus.ExitCode != nil {
		ec := *sbStatus.ExitCode
		task.Status.ExitCode = &ec
	}
	if sbStatus.TerminationReason != "" {
		task.Status.TerminationReason = sbStatus.TerminationReason
	}
	if sbStatus.PatchSHA256 != "" || sbStatus.MetaSHA256 != "" || sbStatus.CheckpointSHA256 != "" {
		existing := task.Status.Artifacts
		if existing == nil {
			existing = &v1alpha1.AgentTaskArtifacts{}
		}
		if sbStatus.PatchSHA256 != "" {
			existing.PatchSHA256 = sbStatus.PatchSHA256
		}
		if sbStatus.MetaSHA256 != "" {
			existing.MetaSHA256 = sbStatus.MetaSHA256
		}
		if sbStatus.CheckpointSHA256 != "" {
			existing.CheckpointSHA256 = sbStatus.CheckpointSHA256
		}
		task.Status.Artifacts = existing
	}
}

func (r *AgentTaskReconciler) reconcileInterrupt(ctx context.Context, task *v1alpha1.AgentTask, provider pkgsandbox.SandboxProvider) (bool, ctrl.Result, error) {
	if task.Spec.Interrupt == v1alpha1.AgentTaskInterruptTerminate {
		if provider != nil {
			if interrupter, ok := provider.(pkgsandbox.SandboxInterrupter); ok {
				if err := interrupter.ReleaseInterruptHold(ctx, task); err != nil {
					return true, ctrl.Result{RequeueAfter: 5 * time.Second}, err
				}
			}
			if err := provider.Teardown(ctx, task); err != nil {
				return true, ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
		patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
		oldPhase := task.Status.Phase
		now := metav1.Now()
		task.Status.Phase = v1alpha1.AgentTaskPhaseFailed
		task.Status.TerminationReason = "Terminated"
		task.Status.Message = "Task terminated by spec.interrupt"
		if task.Status.CompletionTime == nil {
			task.Status.CompletionTime = &now
		}
		if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal || (task.Spec.Preview != nil && task.Spec.Preview.Enabled) {
			if err := r.setLinkedPreviewEnvironmentHibernated(ctx, task, true); err != nil {
				return true, ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
		if err := r.Status().Patch(ctx, task, patch); err != nil {
			return true, ctrl.Result{}, err
		}
		r.recordEvent(task, corev1.EventTypeWarning, "TaskTerminated", task.Status.Message)
		r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
		_ = r.cleanupTaskSecrets(ctx, task)
		if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal {
			if err := r.revokeToken(ctx, task, "task terminated"); err != nil {
				return true, ctrl.Result{}, err
			}
		}
		ttlRes, ttlErr := r.reconcileTerminalTTL(ctx, task)
		return true, ttlRes, ttlErr
	}

	// AgentTaskInterruptCheckpoint
	var sbStatus *pkgsandbox.SandboxStatus
	if provider != nil {
		var err error
		sbStatus, err = provider.Status(ctx, task)
		if err != nil {
			return true, ctrl.Result{RequeueAfter: 2 * time.Second}, err
		}
	}

	// Container has terminated (or exited with termination log): harvest status before releasing hold.
	if sbStatus != nil && (sbStatus.Phase == "Succeeded" || sbStatus.Phase == "Failed" || sbStatus.ExitCode != nil) {
		patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
		oldPhase := task.Status.Phase
		applySandboxStatus(task, sbStatus)
		now := metav1.Now()
		if task.Status.CompletionTime == nil {
			task.Status.CompletionTime = &now
		}
		if sbStatus.Phase == "Succeeded" && !sbStatus.Interrupted && sbStatus.PatchSHA256 != "" {
			task.Status.Phase = v1alpha1.AgentTaskPhaseCompleted
			task.Status.Message = "Agent task completed successfully"
		} else {
			task.Status.Phase = v1alpha1.AgentTaskPhaseCheckpointed
			if sbStatus.CheckpointSHA256 != "" {
				task.Status.Message = "Sandbox checkpointed on spec.interrupt"
			} else {
				task.Status.Message = "Sandbox interrupted without checkpoint artifact"
			}
		}
		if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal || (task.Spec.Preview != nil && task.Spec.Preview.Enabled) {
			if err := r.setLinkedPreviewEnvironmentHibernated(ctx, task, true); err != nil {
				return true, ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
		if err := r.Status().Patch(ctx, task, patch); err != nil {
			return true, ctrl.Result{}, err
		}
		if task.Status.Phase == v1alpha1.AgentTaskPhaseCompleted {
			r.recordEvent(task, corev1.EventTypeNormal, "TaskCompleted", task.Status.Message)
		} else {
			r.recordEvent(task, corev1.EventTypeNormal, "TaskCheckpointed", task.Status.Message)
		}
		r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
		if provider != nil {
			if interrupter, ok := provider.(pkgsandbox.SandboxInterrupter); ok {
				if err := interrupter.ReleaseInterruptHold(ctx, task); err != nil {
					return true, ctrl.Result{RequeueAfter: 2 * time.Second}, err
				}
			}
			if err := provider.Teardown(ctx, task); err != nil {
				return true, ctrl.Result{RequeueAfter: 2 * time.Second}, err
			}
		}
		_ = r.cleanupTaskSecrets(ctx, task)
		if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal {
			if err := r.revokeToken(ctx, task, "task checkpointed"); err != nil {
				return true, ctrl.Result{}, err
			}
		}
		ttlRes, ttlErr := r.reconcileTerminalTTL(ctx, task)
		return true, ttlRes, ttlErr
	}

	// Active backing Pod exists: attach checkpoint hold + SIGTERM with 30s grace, transition to Pausing, and poll quickly.
	// Unassigned claims (ClaimName != "" with empty PodName) fall through to immediate cancellation below.
	if sbStatus != nil && sbStatus.PodName != "" &&
		sbStatus.Phase != "" && sbStatus.Phase != "NotFound" &&
		!strings.Contains(strings.ToLower(sbStatus.Message), "not found") {
		if provider != nil {
			if interrupter, ok := provider.(pkgsandbox.SandboxInterrupter); ok {
				if err := interrupter.Interrupt(ctx, task, v1alpha1.AgentTaskInterruptCheckpoint); err != nil {
					return true, ctrl.Result{RequeueAfter: 2 * time.Second}, err
				}
			} else {
				if err := provider.Teardown(ctx, task); err != nil {
					return true, ctrl.Result{RequeueAfter: 2 * time.Second}, err
				}
			}
		}
		if task.Status.Phase != v1alpha1.AgentTaskPhasePausing {
			patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
			oldPhase := task.Status.Phase
			task.Status.Phase = v1alpha1.AgentTaskPhasePausing
			task.Status.Message = "Checkpointing sandbox on spec.interrupt"
			if err := r.Status().Patch(ctx, task, patch); err != nil {
				return true, ctrl.Result{}, err
			}
			r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
		}
		return true, ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	// Sandbox was never created, is an unassigned claim, or is already gone: cancel and finalize as Checkpointed immediately.
	if provider != nil {
		if err := provider.Teardown(ctx, task); err != nil {
			return true, ctrl.Result{RequeueAfter: 2 * time.Second}, err
		}
	}
	patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
	oldPhase := task.Status.Phase
	now := metav1.Now()
	task.Status.Phase = v1alpha1.AgentTaskPhaseCheckpointed
	task.Status.Message = "Sandbox interrupted before execution or already absent"
	if task.Status.CompletionTime == nil {
		task.Status.CompletionTime = &now
	}
	if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal || (task.Spec.Preview != nil && task.Spec.Preview.Enabled) {
		if err := r.setLinkedPreviewEnvironmentHibernated(ctx, task, true); err != nil {
			return true, ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
	}
	if err := r.Status().Patch(ctx, task, patch); err != nil {
		return true, ctrl.Result{}, err
	}
	r.recordEvent(task, corev1.EventTypeNormal, "TaskCheckpointed", task.Status.Message)
	r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
	_ = r.cleanupTaskSecrets(ctx, task)
	if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal {
		if err := r.revokeToken(ctx, task, "task checkpointed"); err != nil {
			return true, ctrl.Result{}, err
		}
	}
	ttlRes, ttlErr := r.reconcileTerminalTTL(ctx, task)
	return true, ttlRes, ttlErr
}

func (r *AgentTaskReconciler) handleTerminalSandboxPhase(ctx context.Context, task *v1alpha1.AgentTask, sbStatus *pkgsandbox.SandboxStatus) (bool, ctrl.Result, error) {
	if sbStatus == nil || (sbStatus.Phase != "Succeeded" && sbStatus.Phase != "Failed") {
		return false, ctrl.Result{}, nil
	}
	patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
	oldPhase := task.Status.Phase
	applySandboxStatus(task, sbStatus)
	var revokeReason string
	now := metav1.Now()
	if task.Status.CompletionTime == nil {
		task.Status.CompletionTime = &now
	}
	if sbStatus.Phase == "Succeeded" {
		task.Status.Phase = v1alpha1.AgentTaskPhaseCompleted
		task.Status.Message = "Agent task completed successfully"
		revokeReason = "task completed"
	} else {
		task.Status.Phase = v1alpha1.AgentTaskPhaseFailed
		if sbStatus.Message != "" {
			task.Status.Message = sbStatus.Message
		} else {
			task.Status.Message = "Sandbox execution failed"
		}
		revokeReason = "task failed"
		if isStartupFailureReason(sbStatus.TerminationReason) {
			if prov, provErr := r.resolveSandboxProvider(task); provErr == nil && prov != nil {
				if teardownErr := prov.Teardown(ctx, task); teardownErr != nil {
					return true, ctrl.Result{RequeueAfter: 5 * time.Second}, teardownErr
				}
			}
		}
	}
	if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal || (task.Spec.Preview != nil && task.Spec.Preview.Enabled) {
		if err := r.setLinkedPreviewEnvironmentHibernated(ctx, task, true); err != nil {
			return true, ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
	}
	if err := r.Status().Patch(ctx, task, patch); err != nil {
		return true, ctrl.Result{}, err
	}
	if task.Status.Phase == v1alpha1.AgentTaskPhaseCompleted {
		r.recordEvent(task, corev1.EventTypeNormal, "TaskCompleted", task.Status.Message)
	} else {
		reason := sbStatus.TerminationReason
		if reason == "" {
			reason = "TaskFailed"
		}
		r.recordEvent(task, corev1.EventTypeWarning, reason, task.Status.Message)
	}
	r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
	_ = r.cleanupTaskSecrets(ctx, task)
	if task.Spec.OrchestrationMode != v1alpha1.AgentTaskOrchestrationModeExternal {
		if err := r.revokeToken(ctx, task, revokeReason); err != nil {
			return true, ctrl.Result{}, err
		}
	}
	ttlRes, ttlErr := r.reconcileTerminalTTL(ctx, task)
	return true, ttlRes, ttlErr
}

func (r *AgentTaskReconciler) ensureActiveTokenMatchesSpec(ctx context.Context, task *v1alpha1.AgentTask) error {
	verifier, ok := r.TokenMinter.(*auth.MacaroonProvider)
	if !ok || verifier == nil {
		return nil
	}
	store := r.resolveTokenStore()
	rawTok, err := store.GetToken(ctx, task.Name, task.Namespace)
	if err != nil {
		return r.mintAndSaveToken(ctx, task)
	}
	_, claims, err := verifier.VerifyAndExtract(ctx, rawTok)
	if err != nil {
		return r.mintAndSaveToken(ctx, task)
	}
	var specCost float64
	if task.Spec.BudgetUSD != "" {
		if parsed, parseErr := strconv.ParseFloat(task.Spec.BudgetUSD, 64); parseErr == nil {
			specCost = parsed
		}
	}
	if claims.MaxTokens != task.Spec.BudgetTokens || math.Abs(claims.MaxCostUSD-specCost) > 1e-6 {
		return r.mintAndSaveToken(ctx, task)
	}
	return nil
}

// checkBudgetOrIterationLimit reports whether the AgentTask has reached its configured
// maxIterations, budgetUSD, or budgetTokens limit and returns the human-readable pause reason.
func (r *AgentTaskReconciler) checkBudgetOrIterationLimit(task *v1alpha1.AgentTask) (bool, string) {
	if task.Spec.MaxIterations > 0 && task.Status.Iteration > task.Spec.MaxIterations {
		return true, fmt.Sprintf("Reached max iterations limit (%d); paused", task.Spec.MaxIterations)
	}
	if task.Spec.BudgetUSD != "" && task.Status.CostUSD != "" {
		budget, err1 := strconv.ParseFloat(task.Spec.BudgetUSD, 64)
		cost, err2 := strconv.ParseFloat(task.Status.CostUSD, 64)
		if err1 == nil && err2 == nil && budget > 0 && cost >= budget {
			return true, fmt.Sprintf("Reached USD budget limit ($%s / $%s); paused", task.Status.CostUSD, task.Spec.BudgetUSD)
		}
	}
	if task.Spec.BudgetTokens > 0 && task.Status.TokensConsumed >= task.Spec.BudgetTokens {
		return true, fmt.Sprintf("Reached token budget limit (%d / %d); paused", task.Status.TokensConsumed, task.Spec.BudgetTokens)
	}
	return false, ""
}

// mintAndSaveToken mints a namespace- and task-bound Macaroon capability token for the
// given AgentTask and persists it via the configured TokenStore.
func (r *AgentTaskReconciler) mintAndSaveToken(ctx context.Context, task *v1alpha1.AgentTask) error {
	if r.TokenMinter == nil || task.Spec.OrchestrationMode == v1alpha1.AgentTaskOrchestrationModeExternal {
		return nil
	}
	logger := log.FromContext(ctx).WithValues("agenttask", client.ObjectKeyFromObject(task))
	timeoutSec := task.Spec.Sandbox.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 3600
	}
	allowedTools := []string{
		"diverge_wait_for_ready",
		"diverge_fetch_errors",
		"diverge_list_hook_jobs",
		"diverge_retry_hook",
		"diverge_doctor",
		"diverge_verify",
		"diverge_loadtest",
		"diverge_visual_test",
		"diverge_replay",
		"diverge_get_task",
		"diverge_list_tasks",
	}
	if !r.DisableDefaultMacaroonEnvMutations || hasAgentTaskEnvMutationCapability(task.Spec.Capabilities) {
		allowedTools = append([]string{
			"diverge_*_environment*",
			"diverge_*_preview_group*",
			"diverge_extend_ttl",
		}, allowedTools...)
	}
	claims := auth.Claims{
		TaskID:        task.Name,
		Namespace:     task.Namespace,
		RepoURL:       task.Spec.Repository.URL,
		Branch:        task.Spec.Repository.BaseBranch,
		AllowedTools:  allowedTools,
		AllowedModels: filterAgentTaskAllowedModels(task.Spec.Capabilities),
		MaxTokens:     task.Spec.BudgetTokens,
		ExpiresAt:     time.Now().Add(time.Duration(timeoutSec) * time.Second),
	}
	if task.Spec.BudgetUSD != "" {
		if cost, err := strconv.ParseFloat(task.Spec.BudgetUSD, 64); err == nil {
			claims.MaxCostUSD = cost
		}
	}

	tok, err := r.TokenMinter.Mint(ctx, claims)
	if err != nil {
		logger.Error(err, "Failed to mint task token")
		if r.TokenAuditor != nil {
			_ = r.TokenAuditor.RecordEvent(ctx, auth.AuthEvent{
				Type:      auth.EventMint,
				TaskID:    task.Name,
				Namespace: task.Namespace,
				Principal: "diverge-controller",
				Success:   false,
				Reason:    err.Error(),
				Timestamp: time.Now(),
			})
		}
		return fmt.Errorf("mint task token: %w", err)
	}

	tokBytes, err := tok.Serialize()
	if err != nil {
		logger.Error(err, "Failed to serialize task token")
		if r.TokenAuditor != nil {
			_ = r.TokenAuditor.RecordEvent(ctx, auth.AuthEvent{
				Type:      auth.EventMint,
				TaskID:    task.Name,
				Namespace: task.Namespace,
				Principal: "diverge-controller",
				Success:   false,
				Reason:    err.Error(),
				Timestamp: time.Now(),
			})
		}
		return fmt.Errorf("serialize task token: %w", err)
	}

	store := r.resolveTokenStore()
	saveErr := store.SaveToken(ctx, task.Name, task.Namespace, tokBytes)
	reason := ""
	if saveErr != nil {
		logger.Error(saveErr, "Failed to persist task token via TokenStore")
		reason = saveErr.Error()
	}
	if r.TokenAuditor != nil {
		_ = r.TokenAuditor.RecordEvent(ctx, auth.AuthEvent{
			Type:      auth.EventMint,
			TaskID:    task.Name,
			Namespace: task.Namespace,
			Principal: "diverge-controller",
			Success:   saveErr == nil,
			Reason:    reason,
			Timestamp: time.Now(),
		})
	}
	if saveErr != nil {
		return fmt.Errorf("persist task token: %w", saveErr)
	}
	return nil
}

// revokeToken marks the AgentTask's capability token as revoked in the TokenStore and records an audit event.
// Missing or already-revoked tokens are treated as idempotent success.
func (r *AgentTaskReconciler) revokeToken(ctx context.Context, task *v1alpha1.AgentTask, reason string) error {
	if task.Spec.OrchestrationMode == v1alpha1.AgentTaskOrchestrationModeExternal {
		return nil
	}
	store := r.resolveTokenStore()
	if store.IsRevoked(ctx, task.Name, task.Namespace) {
		return nil
	}
	if err := store.RevokeToken(ctx, task.Name, task.Namespace); err != nil {
		if errors.Is(err, auth.ErrTokenNotFound) || errors.Is(err, auth.ErrTokenRevoked) {
			return nil
		}
		return fmt.Errorf("revoke task token: %w", err)
	}
	if r.TokenAuditor != nil {
		_ = r.TokenAuditor.RecordEvent(ctx, auth.AuthEvent{
			Type:      auth.EventRevoke,
			TaskID:    task.Name,
			Namespace: task.Namespace,
			Principal: "diverge-controller",
			Success:   true,
			Reason:    reason,
			Timestamp: time.Now(),
		})
	}
	return nil
}

// resolveTokenStore returns the configured TokenStore or defaults to KubernetesSecretTokenStore.
func (r *AgentTaskReconciler) resolveTokenStore() auth.TokenStore {
	if r.TokenStore != nil {
		return r.TokenStore
	}
	return auth.NewKubernetesSecretTokenStore(r.Client, r.Scheme)
}

// resolveSandboxProvider resolves and instantiates the SandboxProvider for the given AgentTask.
func (r *AgentTaskReconciler) resolveSandboxProvider(task *v1alpha1.AgentTask) (pkgsandbox.SandboxProvider, error) {
	providerName := task.Spec.Sandbox.Provider
	if providerName == "" {
		if r.DefaultProvider != "" {
			providerName = r.DefaultProvider
		} else {
			providerName = "agent-sandbox"
		}
	}

	reg := r.SandboxRegistry
	if reg == nil {
		reg = pkgsandbox.Providers
	}

	if !reg.Has(providerName) {
		return nil, fmt.Errorf("sandbox provider %q not registered", providerName)
	}

	return reg.Create(providerName, registry.Deps{
		Client:    r.Client,
		Clientset: r.Clientset,
		Scheme:    r.Scheme,
	})
}

func isStartupFailureReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
		return true
	default:
		return false
	}
}

func isEnvMutationCapabilityMarker(c string) bool {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "diverge:env-mutations", "env-mutations", "environment:write", "diverge_*_environment*":
		return true
	default:
		return false
	}
}

func hasAgentTaskEnvMutationCapability(caps []string) bool {
	for _, c := range caps {
		if isEnvMutationCapabilityMarker(c) {
			return true
		}
	}
	return false
}

func filterAgentTaskAllowedModels(caps []string) []string {
	var models []string
	for _, c := range caps {
		trimmed := strings.TrimSpace(c)
		if trimmed == "" || isEnvMutationCapabilityMarker(trimmed) {
			continue
		}
		models = append(models, trimmed)
	}
	return models
}

func (r *AgentTaskReconciler) checkNamespaceAgentTaskQuota(ctx context.Context, task *v1alpha1.AgentTask) (ctrl.Result, bool, error) {
	if r == nil || r.Client == nil || task == nil {
		return ctrl.Result{}, false, nil
	}
	limit := r.DefaultMaxActiveTasks
	policy := ""

	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: task.Namespace}, &ns); err == nil {
		if raw := strings.TrimSpace(ns.Annotations[AnnotationMaxActiveAgentTasks]); raw != "" {
			if parsed, convErr := strconv.Atoi(raw); convErr == nil && parsed > 0 {
				limit = parsed
			}
		}
		policy = strings.ToLower(strings.TrimSpace(ns.Annotations[AnnotationQuotaExceedPolicy]))
	} else if !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err) {
		return ctrl.Result{}, false, fmt.Errorf("failed to get namespace %s for agenttask quota: %w", task.Namespace, err)
	}

	if limit <= 0 {
		return ctrl.Result{}, false, nil
	}

	var list v1alpha1.AgentTaskList
	if err := r.List(ctx, &list, client.InNamespace(task.Namespace)); err != nil {
		return ctrl.Result{}, false, fmt.Errorf("failed to list agenttasks in namespace %s: %w", task.Namespace, err)
	}
	occupiedCount := 0
	pendingTasks := []*v1alpha1.AgentTask{task}
	for i := range list.Items {
		item := &list.Items[i]
		if item.Name == task.Name || !item.DeletionTimestamp.IsZero() {
			continue
		}
		switch item.Status.Phase {
		case v1alpha1.AgentTaskPhaseCompleted, v1alpha1.AgentTaskPhaseFailed, v1alpha1.AgentTaskPhaseCheckpointed:
			continue
		case "", v1alpha1.AgentTaskPhasePending:
			pendingTasks = append(pendingTasks, item)
		default:
			// Provisioning, Active, Pausing, Paused count as occupied slots.
			occupiedCount++
		}
	}

	availableSlots := limit - occupiedCount
	if availableSlots > 0 {
		sort.Slice(pendingTasks, func(i, j int) bool {
			ti := pendingTasks[i].CreationTimestamp.Time
			tj := pendingTasks[j].CreationTimestamp.Time
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return pendingTasks[i].Name < pendingTasks[j].Name
		})
		for rank, p := range pendingTasks {
			if p.Name == task.Name {
				if rank < availableSlots {
					return ctrl.Result{}, false, nil
				}
				break
			}
		}
	}

	totalDemand := occupiedCount + 1
	msg := fmt.Sprintf("namespace %s quota exceeded: active agenttasks %d exceeds max-active-agenttasks=%d", task.Namespace, totalDemand, limit)
	r.recordEvent(task, corev1.EventTypeWarning, "QuotaExceeded", msg)

	patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
	now := metav1.Now()
	if policy == QuotaPolicyReject {
		oldPhase := task.Status.Phase
		task.Status.Phase = v1alpha1.AgentTaskPhaseFailed
		task.Status.Message = msg
		if task.Status.CompletionTime == nil {
			task.Status.CompletionTime = &now
		}
		setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
			Type:               conditionSandboxActive,
			Status:             metav1.ConditionFalse,
			Reason:             "MaxActiveAgentTasksExceeded",
			Message:            msg,
			ObservedGeneration: task.Generation,
			LastTransitionTime: now,
		}, false)
		if err := r.Status().Patch(ctx, task, patch); err != nil {
			return ctrl.Result{}, true, err
		}
		r.notifyPhaseChange(ctx, task, oldPhase, task.Status.Phase)
		if r.DefaultTTLSecondsAfterFinished > 0 {
			return ctrl.Result{RequeueAfter: time.Duration(r.DefaultTTLSecondsAfterFinished) * time.Second}, true, nil
		}
		return ctrl.Result{}, true, nil
	}

	task.Status.Phase = v1alpha1.AgentTaskPhasePending
	task.Status.Message = msg
	setLifecycleCondition(&task.Status.Conditions, metav1.Condition{
		Type:               conditionSandboxActive,
		Status:             metav1.ConditionFalse,
		Reason:             "MaxActiveAgentTasksExceeded",
		Message:            msg,
		ObservedGeneration: task.Generation,
		LastTransitionTime: now,
	}, false)
	if err := r.Status().Patch(ctx, task, patch); err != nil {
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, true, nil
}

func (r *AgentTaskReconciler) recordEvent(task *v1alpha1.AgentTask, eventType, reason, msg string) {
	if r == nil || r.Recorder == nil || r.Recorder.EventRecorder == nil || task == nil {
		return
	}
	r.Recorder.Event(task, eventType, reason, msg)
}

func sandboxClaimCRDAvailable(mapper meta.RESTMapper) bool {
	if mapper == nil {
		return false
	}
	_, err := mapper.RESTMapping(sandboxClaimGVK.GroupKind(), sandboxClaimGVK.Version)
	return err == nil
}

func (r *AgentTaskReconciler) mapSandboxPodToAgentTask(ctx context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok || pod == nil {
		return nil
	}
	for _, ref := range pod.OwnerReferences {
		if ref.Controller != nil && *ref.Controller && ref.Kind == "AgentTask" {
			return nil
		}
	}
	if strings.HasPrefix(pod.Name, "sb-claim-") {
		taskName := strings.TrimPrefix(pod.Name, "sb-claim-")
		if taskName == "" {
			return nil
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      taskName,
			},
		}}
	}
	lbl := strings.TrimSpace(pod.Labels["divergedev.com/agent-task"])
	if lbl == "" {
		return nil
	}
	if r != nil && r.Client != nil {
		var list v1alpha1.AgentTaskList
		if err := r.List(ctx, &list, client.InNamespace(pod.Namespace)); err == nil {
			for i := range list.Items {
				if auth.TaskLabelValue(list.Items[i].Name) == lbl {
					return []reconcile.Request{{
						NamespacedName: types.NamespacedName{
							Namespace: pod.Namespace,
							Name:      list.Items[i].Name,
						},
					}}
				}
			}
		}
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: pod.Namespace,
			Name:      lbl,
		},
	}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *AgentTaskReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Clientset == nil && mgr.GetConfig() != nil {
		if cs, err := kubernetes.NewForConfig(mgr.GetConfig()); err == nil {
			r.Clientset = cs
		}
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.AgentTask{}).
		Owns(&corev1.Pod{}).
		Owns(&v1alpha1.Environment{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.mapSandboxPodToAgentTask))
	if sandboxClaimCRDAvailable(mgr.GetRESTMapper()) {
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(sandboxClaimGVK)
		b = b.Owns(claim)
	} else {
		mgr.GetLogger().WithName("agenttask-setup").Info("SandboxClaim CRD not registered; skipping direct SandboxClaim watch", "gvk", sandboxClaimGVK.String())
	}
	return b.Complete(r)
}
