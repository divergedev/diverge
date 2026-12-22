//go:build !no_sandbox

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
	pkgsandbox "github.com/divergedev/diverge/pkg/sandbox"
)

// PodSandboxProvider provisions standalone hardened Kubernetes Pods for AgentTask sandboxes.
type PodSandboxProvider struct {
	client    client.Client
	clientset kubernetes.Interface
	scheme    *runtime.Scheme
}

const (
	taskSecretsMountPath       = "/run/diverge/secrets"
	checkpointCaptureFinalizer = "divergedev.com/checkpoint-capture"
	checkpointGraceSeconds     = int64(30)
)

var (
	_ pkgsandbox.SandboxProvider    = (*PodSandboxProvider)(nil)
	_ pkgsandbox.SandboxSuspender   = (*PodSandboxProvider)(nil)
	_ pkgsandbox.SandboxInterrupter = (*PodSandboxProvider)(nil)
)

// NewPodSandboxProvider initializes a new PodSandboxProvider.
func NewPodSandboxProvider(c client.Client, cs kubernetes.Interface, scheme *runtime.Scheme) *PodSandboxProvider {
	return &PodSandboxProvider{
		client:    c,
		clientset: cs,
		scheme:    scheme,
	}
}

// SandboxPodName returns a valid DNS-1123 pod name (<= 63 chars) for an AgentTask.
func SandboxPodName(taskName string) string {
	name := fmt.Sprintf("sb-pod-%s", strings.ToLower(taskName))
	if len(name) <= 63 {
		return name
	}
	h := sha256.Sum256([]byte(taskName))
	suffix := hex.EncodeToString(h[:4]) // 8 hex chars
	maxPrefix := 63 - 1 - len(suffix)
	prefix := strings.TrimRight(name[:maxPrefix], "-.")
	return fmt.Sprintf("%s-%s", prefix, suffix)
}

// ptr returns a pointer to v.
func ptr[T any](v T) *T {
	return &v
}

// IsAllowedSCMSecretName reports whether a Secret name referenced by divergedev.com/scm-secret
// matches the dedicated diverge-scm-* naming pattern, preventing arbitrary namespace Secret mounting.
func IsAllowedSCMSecretName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(trimmed) > 63 {
		return false
	}
	if trimmed != "diverge-scm-token" && !strings.HasPrefix(trimmed, "diverge-scm-") {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		isLowerOrDigit := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if !isLowerOrDigit && ch != '-' {
			return false
		}
		if (i == 0 || i == len(trimmed)-1) && !isLowerOrDigit {
			return false
		}
	}
	return true
}

// Provision creates a hardened Kubernetes Pod for the AgentTask.
func (p *PodSandboxProvider) Provision(ctx context.Context, task *v1alpha1.AgentTask) (*pkgsandbox.SandboxResult, error) {
	podName := SandboxPodName(task.Name)

	timeoutSec := int64(task.Spec.Sandbox.TimeoutSeconds)
	if timeoutSec <= 0 {
		timeoutSec = 3600
	}

	image := resolvedImage(task)

	var runtimeClassName *string
	if rc := resolvedRuntimeClass(task); rc != "" {
		runtimeClassName = ptr(rc)
	}

	containerEnv := buildTaskContainerEnv(task)
	isExternal := task.Spec.OrchestrationMode == v1alpha1.AgentTaskOrchestrationModeExternal
	useOutWorkDir := task.Spec.Repository.PushMode == v1alpha1.AgentTaskPushModeNone || task.Spec.Sandbox.EphemeralWorkspace

	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("2Gi"),
		},
	}
	if task.Spec.Sandbox.Resources != nil && (len(task.Spec.Sandbox.Resources.Requests) > 0 || len(task.Spec.Sandbox.Resources.Limits) > 0) {
		resources = *task.Spec.Sandbox.Resources.DeepCopy()
	}

	workspaceLimit, err := resource.ParseQuantity(resolvedVolumeSize(task))
	if err != nil {
		return nil, fmt.Errorf("invalid sandbox workspace volumeSize %q: %w", resolvedVolumeSize(task), err)
	}
	volumeMounts := []corev1.VolumeMount{
		{
			Name:      "workspace",
			MountPath: "/workspace",
		},
		{
			Name:      "tmp",
			MountPath: "/tmp",
		},
	}
	volumes := []corev1.Volume{
		{
			Name: "workspace",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: &workspaceLimit,
				},
			},
		},
		{
			Name: "tmp",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: ptr(resource.MustParse("1Gi")),
				},
			},
		},
	}
	if useOutWorkDir {
		workLimit := resource.MustParse("2Gi")
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "work",
			MountPath: "/work",
		})
		volumes = append(volumes, corev1.Volume{
			Name: "work",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: &workLimit,
				},
			},
		})
	}
	if hasTaskSecretsMount(task) {
		optionalMount := strings.TrimSpace(task.Spec.Sandbox.SecretRef) == ""
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "task-secrets",
			MountPath: taskSecretsMountPath,
			ReadOnly:  true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "task-secrets",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  resolvedTaskSecretsName(task),
					DefaultMode: ptr(int32(0440)),
					Optional:    ptr(optionalMount),
				},
			},
		})
	}
	for _, cv := range task.Spec.Sandbox.CacheVolumes {
		ro := true
		if cv.ReadOnly != nil {
			ro = *cv.ReadOnly
		}
		vm := corev1.VolumeMount{
			Name:      cv.Name,
			MountPath: cv.MountPath,
			ReadOnly:  ro,
		}
		if strings.TrimSpace(cv.SubPath) != "" {
			vm.SubPath = strings.TrimSpace(cv.SubPath)
		}
		volumeMounts = append(volumeMounts, vm)
		volumes = append(volumes, corev1.Volume{
			Name: cv.Name,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: cv.ClaimName,
					ReadOnly:  ro,
				},
			},
		})
	}
	if !isExternal {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "token",
			MountPath: "/etc/diverge/token",
			ReadOnly:  true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "token",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  pkgauth.SecretName(task.Name),
					DefaultMode: ptr(int32(0440)),
					Optional:    ptr(true),
				},
			},
		})
	}

	var pullSecrets []corev1.LocalObjectReference
	for _, ips := range task.Spec.Sandbox.ImagePullSecrets {
		if name := strings.TrimSpace(ips.Name); name != "" {
			pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: name})
		}
	}

	var terminationGrace *int64
	if strings.TrimSpace(task.Spec.Repository.UploadCheckpointURL) != "" {
		terminationGrace = ptr(checkpointGraceSeconds)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: task.Namespace,
			Labels: taskPodLabelsMap(task, map[string]string{
				"divergedev.com/sandbox-provider": "pod",
			}),
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken:  ptr(false),
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         ptr(timeoutSec),
			TerminationGracePeriodSeconds: terminationGrace,
			RuntimeClassName:              runtimeClassName,
			PriorityClassName:             strings.TrimSpace(task.Spec.Sandbox.PriorityClassName),
			ImagePullSecrets:              pullSecrets,
			NodeSelector:                  task.Spec.Sandbox.NodeSelector,
			Tolerations:                   task.Spec.Sandbox.Tolerations,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr(true),
				RunAsUser:    ptr(int64(10001)),
				RunAsGroup:   ptr(int64(10001)),
				FSGroup:      ptr(int64(10001)),
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{
				{
					Name:      "agent",
					Image:     image,
					Env:       containerEnv,
					Resources: resources,
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: ptr(false),
						ReadOnlyRootFilesystem:   ptr(true),
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL"},
						},
					},
					VolumeMounts: volumeMounts,
				},
			},
			Volumes: volumes,
		},
	}

	if p.scheme != nil {
		if err := controllerutil.SetControllerReference(task, pod, p.scheme); err != nil {
			return nil, fmt.Errorf("set controller reference: %w", err)
		}
	}

	if err := p.client.Create(ctx, pod); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("create sandbox pod: %w", err)
		}
		existing := &corev1.Pod{}
		if getErr := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: podName}, existing); getErr == nil {
			if existing.DeletionTimestamp != nil || existing.Status.Phase == corev1.PodFailed || existing.Status.Phase == corev1.PodSucceeded {
				return nil, fmt.Errorf("sandbox pod %s is terminating or in terminal phase %s; waiting for deletion", podName, existing.Status.Phase)
			}
		}
	}

	status, err := p.Status(ctx, task)
	if err != nil {
		return &pkgsandbox.SandboxResult{
			ClaimName:      podName,
			PodName:        podName,
			TokenMountPath: "/etc/diverge/token/token",
			Ready:          false,
			Message:        "Sandbox pod created; waiting for scheduling",
		}, nil
	}

	return &pkgsandbox.SandboxResult{
		ClaimName:      podName,
		PodName:        podName,
		PodIP:          status.PodIP,
		TokenMountPath: "/etc/diverge/token/token",
		Ready:          status.Ready,
		Message:        status.Message,
	}, nil
}

// Status inspects the sandbox Pod and resolves its phase and readiness.
func (p *PodSandboxProvider) Status(ctx context.Context, task *v1alpha1.AgentTask) (*pkgsandbox.SandboxStatus, error) {
	podName := SandboxPodName(task.Name)
	pod := &corev1.Pod{}
	if err := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: podName}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return &pkgsandbox.SandboxStatus{
				ClaimName: podName,
				Phase:     "Pending",
				Ready:     false,
				Message:   "Sandbox pod not found",
			}, nil
		}
		return nil, fmt.Errorf("get sandbox pod %s: %w", podName, err)
	}

	var phase string
	switch pod.Status.Phase {
	case corev1.PodRunning:
		phase = "Running"
	case corev1.PodSucceeded:
		phase = "Succeeded"
	case corev1.PodFailed:
		phase = "Failed"
	default:
		phase = "Pending"
	}

	isReady := false
	if pod.Status.Phase == corev1.PodRunning {
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				isReady = true
				break
			}
		}
	}

	out := &pkgsandbox.SandboxStatus{
		ClaimName: podName,
		PodName:   pod.Name,
		PodIP:     pod.Status.PodIP,
		Phase:     phase,
		Ready:     isReady,
		Message:   fmt.Sprintf("Sandbox pod phase: %s", phase),
	}
	populatePodContainerStatus(pod, out)
	if out.Phase != "Succeeded" && out.Phase != "Failed" && podAgentContainerTerminated(pod) && out.ExitCode != nil {
		if *out.ExitCode == 0 {
			out.Phase = "Succeeded"
		} else {
			out.Phase = "Failed"
		}
		out.Ready = false
	}
	return out, nil
}

type terminationSummary struct {
	PatchSHA256      string `json:"patchSha256"`
	MetaSHA256       string `json:"metaSha256"`
	CheckpointSHA256 string `json:"checkpointSha256"`
	Interrupted      bool   `json:"interrupted"`
}

func isFatalContainerWaitingReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
		return true
	default:
		return false
	}
}

func selectAgentContainerStatus(statuses []corev1.ContainerStatus) (corev1.ContainerStatus, bool) {
	for _, preferred := range []string{"agent", "sandbox"} {
		for _, cs := range statuses {
			if cs.Name == preferred {
				return cs, true
			}
		}
	}
	if len(statuses) > 0 {
		return statuses[0], true
	}
	return corev1.ContainerStatus{}, false
}

func populatePodContainerStatus(pod *corev1.Pod, out *pkgsandbox.SandboxStatus) {
	if pod == nil || out == nil {
		return
	}
	if pod.Status.StartTime != nil && !pod.Status.StartTime.IsZero() {
		startCopy := pod.Status.StartTime.DeepCopy()
		out.StartedAt = startCopy
	}
	var agentTerminated bool
	if cs, ok := selectAgentContainerStatus(pod.Status.ContainerStatuses); ok && cs.State.Terminated != nil {
		agentTerminated = true
		term := cs.State.Terminated
		exitCode := term.ExitCode
		out.ExitCode = &exitCode
		if strings.TrimSpace(term.Reason) != "" {
			out.TerminationReason = strings.TrimSpace(term.Reason)
		}
		msg := strings.TrimSpace(term.Message)
		if strings.HasPrefix(msg, "{") {
			var sum terminationSummary
			if json.Unmarshal([]byte(msg), &sum) == nil {
				out.PatchSHA256 = strings.TrimSpace(sum.PatchSHA256)
				out.MetaSHA256 = strings.TrimSpace(sum.MetaSHA256)
				out.CheckpointSHA256 = strings.TrimSpace(sum.CheckpointSHA256)
				out.Interrupted = sum.Interrupted
			}
		}
	}
	if !agentTerminated && out.Phase != "Succeeded" {
		for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
			for _, cs := range statuses {
				if cs.State.Waiting == nil {
					continue
				}
				reason := strings.TrimSpace(cs.State.Waiting.Reason)
				if !isFatalContainerWaitingReason(reason) {
					continue
				}
				out.Phase = "Failed"
				out.Ready = false
				out.TerminationReason = reason
				if waitMsg := strings.TrimSpace(cs.State.Waiting.Message); waitMsg != "" {
					out.Message = fmt.Sprintf("Sandbox container %s failed to start (%s): %s", cs.Name, reason, waitMsg)
				} else {
					out.Message = fmt.Sprintf("Sandbox container %s failed to start (%s)", cs.Name, reason)
				}
				return
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(pod.Status.Reason), "DeadlineExceeded") {
		out.TerminationReason = "DeadlineExceeded"
	}
}

// Interrupt sends a finalizer-guarded graceful SIGTERM for checkpoint capture, or tears down immediately.
func (p *PodSandboxProvider) Interrupt(ctx context.Context, task *v1alpha1.AgentTask, mode v1alpha1.AgentTaskInterruptMode) error {
	if mode == v1alpha1.AgentTaskInterruptTerminate {
		if err := p.ReleaseInterruptHold(ctx, task); err != nil {
			return err
		}
		return p.Teardown(ctx, task)
	}
	pod := &corev1.Pod{}
	podName := SandboxPodName(task.Name)
	if err := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: podName}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get sandbox pod %s for interrupt: %w", podName, err)
	}
	return interruptPodWithCheckpointHold(ctx, p.client, pod)
}

// ReleaseInterruptHold removes the checkpoint capture finalizer from the backing Pod if present.
func (p *PodSandboxProvider) ReleaseInterruptHold(ctx context.Context, task *v1alpha1.AgentTask) error {
	pod := &corev1.Pod{}
	podName := SandboxPodName(task.Name)
	if err := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: podName}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get sandbox pod %s to release interrupt hold: %w", podName, err)
	}
	return releasePodCheckpointHold(ctx, p.client, pod)
}

func interruptPodWithCheckpointHold(ctx context.Context, c client.Client, pod *corev1.Pod) error {
	if pod == nil || podAgentContainerTerminated(pod) {
		return nil
	}
	if pod.Spec.NodeName == "" && pod.Status.Phase == corev1.PodPending {
		var opts []client.DeleteOption
		if pod.UID != "" || pod.ResourceVersion != "" {
			pre := client.Preconditions{}
			if pod.UID != "" {
				uid := pod.UID
				pre.UID = &uid
			}
			if pod.ResourceVersion != "" {
				rv := pod.ResourceVersion
				pre.ResourceVersion = &rv
			}
			opts = append(opts, pre)
		}
		if err := c.Delete(ctx, pod, opts...); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete unscheduled sandbox pod %s for checkpoint: %w", pod.Name, err)
		}
		return nil
	}
	if !controllerutil.ContainsFinalizer(pod, checkpointCaptureFinalizer) {
		patch := client.MergeFrom(pod.DeepCopy())
		controllerutil.AddFinalizer(pod, checkpointCaptureFinalizer)
		if err := c.Patch(ctx, pod, patch); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("add checkpoint finalizer to pod %s: %w", pod.Name, err)
		}
	}
	if pod.DeletionTimestamp.IsZero() {
		if err := c.Delete(ctx, pod, client.GracePeriodSeconds(checkpointGraceSeconds)); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("signal sandbox pod %s for checkpoint: %w", pod.Name, err)
		}
	}
	return nil
}

func releasePodCheckpointHold(ctx context.Context, c client.Client, pod *corev1.Pod) error {
	if pod == nil || !controllerutil.ContainsFinalizer(pod, checkpointCaptureFinalizer) {
		return nil
	}
	patch := client.MergeFrom(pod.DeepCopy())
	controllerutil.RemoveFinalizer(pod, checkpointCaptureFinalizer)
	if err := c.Patch(ctx, pod, patch); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove checkpoint finalizer from pod %s: %w", pod.Name, err)
	}
	return nil
}

// Teardown deletes the sandbox Pod.
func (p *PodSandboxProvider) Teardown(ctx context.Context, task *v1alpha1.AgentTask) error {
	podName := SandboxPodName(task.Name)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: task.Namespace,
		},
	}
	if err := p.client.Delete(ctx, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("delete sandbox pod %s: %w", podName, err)
	}
	return nil
}

// Suspend deletes the standalone sandbox Pod when paused to reclaim cluster compute.
func (p *PodSandboxProvider) Suspend(ctx context.Context, task *v1alpha1.AgentTask) error {
	return p.Teardown(ctx, task)
}

// Resume ensures a healthy sandbox Pod is running, re-provisioning if missing or in a terminal phase.
func (p *PodSandboxProvider) Resume(ctx context.Context, task *v1alpha1.AgentTask) error {
	podName := SandboxPodName(task.Name)
	pod := &corev1.Pod{}
	err := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: podName}, pod)
	if err != nil {
		if apierrors.IsNotFound(err) {
			_, provErr := p.Provision(ctx, task)
			return provErr
		}
		return fmt.Errorf("get sandbox pod %s on resume: %w", podName, err)
	}
	if pod.DeletionTimestamp != nil {
		return fmt.Errorf("sandbox pod %s is terminating; waiting for deletion before reprovisioning", podName)
	}
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		if delErr := p.Teardown(ctx, task); delErr != nil {
			return delErr
		}
		if getErr := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: podName}, &corev1.Pod{}); getErr == nil || !apierrors.IsNotFound(getErr) {
			return fmt.Errorf("sandbox pod %s deletion in progress; retry reprovisioning once deleted", podName)
		}
		_, provErr := p.Provision(ctx, task)
		return provErr
	}
	return nil
}

// StreamLogs streams the logs of the sandbox Pod.
func (p *PodSandboxProvider) StreamLogs(ctx context.Context, task *v1alpha1.AgentTask, opts pkgsandbox.LogOptions) (io.ReadCloser, error) {
	podName := SandboxPodName(task.Name)

	if p.clientset == nil {
		return io.NopCloser(strings.NewReader("clientset not available for log streaming\n")), nil
	}

	podLogOpts := &corev1.PodLogOptions{
		Follow:     opts.Follow,
		Timestamps: opts.Timestamps,
	}
	if opts.TailLines != nil {
		podLogOpts.TailLines = opts.TailLines
	}

	streamCtx, cancel := context.WithCancel(ctx)
	req := p.clientset.CoreV1().Pods(task.Namespace).GetLogs(podName, podLogOpts)
	stream, err := req.Stream(streamCtx)
	if err != nil {
		cancel()
		return nil, err
	}
	return &cancelableReadCloser{ReadCloser: stream, cancel: cancel}, nil
}
