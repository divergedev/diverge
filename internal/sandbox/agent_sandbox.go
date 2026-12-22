//go:build !no_sandbox

package sandbox

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
	pkgsandbox "github.com/divergedev/diverge/pkg/sandbox"
)

var (
	sandboxClaimGVK = schema.GroupVersionKind{
		Group:   "extensions.agents.x-k8s.io",
		Version: "v1beta1",
		Kind:    "SandboxClaim",
	}
)

func isCRDUnavailableError(err error) bool {
	return meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err)
}

// resolveServerBaseURL returns the base URL for diverge-server reachable from inside sandbox pods.
func resolveServerBaseURL() string {
	if raw := strings.TrimSpace(os.Getenv("DIVERGE_SERVER_URL")); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return "http://diverge-server.diverge-system.svc:8080"
}

// AgentSandboxProvider integrates with the Kubernetes Agent Sandbox (SIG Apps) controller.
type AgentSandboxProvider struct {
	client    client.Client
	clientset kubernetes.Interface
	scheme    *runtime.Scheme
}

var (
	_ pkgsandbox.SandboxProvider    = (*AgentSandboxProvider)(nil)
	_ pkgsandbox.SandboxSuspender   = (*AgentSandboxProvider)(nil)
	_ pkgsandbox.SandboxInterrupter = (*AgentSandboxProvider)(nil)
)

// NewAgentSandboxProvider initializes a new AgentSandboxProvider.
func NewAgentSandboxProvider(c client.Client, cs kubernetes.Interface, scheme *runtime.Scheme) *AgentSandboxProvider {
	return &AgentSandboxProvider{
		client:    c,
		clientset: cs,
		scheme:    scheme,
	}
}

// Provision creates a SandboxClaim for the AgentTask.
func (p *AgentSandboxProvider) Provision(ctx context.Context, task *v1alpha1.AgentTask) (*pkgsandbox.SandboxResult, error) {
	claimName := fmt.Sprintf("sb-claim-%s", task.Name)
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandboxClaimGVK)
	claim.SetName(claimName)
	claim.SetNamespace(task.Namespace)

	claim.Object["spec"] = BuildSandboxClaimSpec(task)
	claim.SetLabels(taskPodLabelsMap(task))

	if p.scheme != nil {
		if err := controllerutil.SetControllerReference(task, claim, p.scheme); err != nil {
			return nil, fmt.Errorf("set controller reference: %w", err)
		}
	}

	err := p.client.Create(ctx, claim)
	if err != nil {
		if isCRDUnavailableError(err) {
			return NewPodSandboxProvider(p.client, p.clientset, p.scheme).Provision(ctx, task)
		}
		if !apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("create SandboxClaim: %w", err)
		}
	}

	// Fetch status
	status, err := p.Status(ctx, task)
	if err != nil {
		return &pkgsandbox.SandboxResult{
			ClaimName: claimName,
			Ready:     false,
			Message:   "SandboxClaim created; waiting for binding",
		}, nil
	}

	return &pkgsandbox.SandboxResult{
		ClaimName:      claimName,
		PodName:        status.PodName,
		PodIP:          status.PodIP,
		TokenMountPath: "/etc/diverge/token/token",
		Ready:          status.Ready,
		Message:        status.Message,
	}, nil
}

// Interrupt sends a finalizer-guarded graceful SIGTERM to the backing Pod for checkpoint capture,
// or deletes the SandboxClaim immediately on terminate.
func (p *AgentSandboxProvider) Interrupt(ctx context.Context, task *v1alpha1.AgentTask, mode v1alpha1.AgentTaskInterruptMode) error {
	if mode == v1alpha1.AgentTaskInterruptTerminate {
		if err := p.ReleaseInterruptHold(ctx, task); err != nil {
			return err
		}
		return p.Teardown(ctx, task)
	}
	pod, err := p.resolveBackingPodStrict(ctx, task, task.Status.SandboxPodName)
	if err != nil {
		return err
	}
	if pod == nil {
		return nil
	}
	return interruptPodWithCheckpointHold(ctx, p.client, pod)
}

// ReleaseInterruptHold removes the checkpoint capture finalizer from the backing Pod if present.
func (p *AgentSandboxProvider) ReleaseInterruptHold(ctx context.Context, task *v1alpha1.AgentTask) error {
	pod, err := p.resolveBackingPodStrict(ctx, task, task.Status.SandboxPodName)
	if err != nil {
		return err
	}
	if pod == nil {
		return nil
	}
	return releasePodCheckpointHold(ctx, p.client, pod)
}

// Teardown deletes the SandboxClaim.
func (p *AgentSandboxProvider) Teardown(ctx context.Context, task *v1alpha1.AgentTask) error {
	claimName := fmt.Sprintf("sb-claim-%s", task.Name)
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandboxClaimGVK)
	claim.SetName(claimName)
	claim.SetNamespace(task.Namespace)

	if err := p.client.Delete(ctx, claim); err != nil {
		if isCRDUnavailableError(err) {
			return NewPodSandboxProvider(p.client, p.clientset, p.scheme).Teardown(ctx, task)
		}
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("delete SandboxClaim %s: %w", claimName, err)
	}
	return nil
}

// Suspend sets spec.operatingMode = "Suspended" on the SandboxClaim without destroying workspace state.
func (p *AgentSandboxProvider) Suspend(ctx context.Context, task *v1alpha1.AgentTask) error {
	return p.setOperatingMode(ctx, task, "Suspended")
}

// Resume sets spec.operatingMode = "Running" on the SandboxClaim.
func (p *AgentSandboxProvider) Resume(ctx context.Context, task *v1alpha1.AgentTask) error {
	return p.setOperatingMode(ctx, task, "Running")
}

func (p *AgentSandboxProvider) setOperatingMode(ctx context.Context, task *v1alpha1.AgentTask, mode string) error {
	claimName := fmt.Sprintf("sb-claim-%s", task.Name)
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandboxClaimGVK)
	if err := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: claimName}, claim); err != nil {
		if isCRDUnavailableError(err) || (apierrors.IsNotFound(err) && task.Status.SandboxClaimRef == SandboxPodName(task.Name)) {
			podProvider := NewPodSandboxProvider(p.client, p.clientset, p.scheme)
			if mode == "Suspended" {
				return podProvider.Suspend(ctx, task)
			}
			return podProvider.Resume(ctx, task)
		}
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get SandboxClaim %s: %w", claimName, err)
	}
	specMap, _ := claim.Object["spec"].(map[string]interface{})
	if specMap == nil {
		specMap = map[string]interface{}{}
	}
	if specMap["operatingMode"] == mode {
		return nil
	}
	specMap["operatingMode"] = mode
	claim.Object["spec"] = specMap
	if err := p.client.Update(ctx, claim); err != nil {
		return fmt.Errorf("update SandboxClaim %s operatingMode=%s: %w", claimName, mode, err)
	}
	return nil
}

// Status inspects the SandboxClaim and resolves its bound pod and phase.
func (p *AgentSandboxProvider) Status(ctx context.Context, task *v1alpha1.AgentTask) (*pkgsandbox.SandboxStatus, error) {
	claimName := fmt.Sprintf("sb-claim-%s", task.Name)
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandboxClaimGVK)

	if err := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: claimName}, claim); err != nil {
		if isCRDUnavailableError(err) {
			return NewPodSandboxProvider(p.client, p.clientset, p.scheme).Status(ctx, task)
		}
		if apierrors.IsNotFound(err) {
			return &pkgsandbox.SandboxStatus{
				ClaimName: claimName,
				Phase:     "Pending",
				Ready:     false,
				Message:   "SandboxClaim not found",
			}, nil
		}
		return nil, fmt.Errorf("get SandboxClaim %s: %w", claimName, err)
	}

	statusMap, ok := claim.Object["status"].(map[string]interface{})
	if !ok || statusMap == nil {
		return &pkgsandbox.SandboxStatus{
			ClaimName: claimName,
			Phase:     "Pending",
			Ready:     false,
			Message:   "Waiting for sandbox assignment",
		}, nil
	}

	podName, _ := statusMap["podName"].(string)
	podIP, _ := statusMap["podIP"].(string)
	if sandboxMap, ok := statusMap["sandbox"].(map[string]interface{}); ok && sandboxMap != nil {
		if strings.TrimSpace(podName) == "" {
			if n, _ := sandboxMap["name"].(string); strings.TrimSpace(n) != "" {
				podName = strings.TrimSpace(n)
			}
		}
		if strings.TrimSpace(podIP) == "" {
			if ips, ok := sandboxMap["podIPs"].([]interface{}); ok {
				for _, rawIP := range ips {
					if ip, _ := rawIP.(string); strings.TrimSpace(ip) != "" {
						podIP = strings.TrimSpace(ip)
						break
					}
				}
			}
		}
	}
	rawPhase, _ := statusMap["phase"].(string)
	rawPhase = strings.TrimSpace(rawPhase)
	phase := rawPhase
	if phase == "" {
		phase = "Pending"
	}

	isReady := false
	if conditions, ok := statusMap["conditions"].([]interface{}); ok {
		for _, c := range conditions {
			if condMap, ok := c.(map[string]interface{}); ok {
				if condMap["type"] == "Ready" && condMap["status"] == "True" {
					isReady = true
					break
				}
			}
		}
	}

	out := &pkgsandbox.SandboxStatus{
		ClaimName: claimName,
		PodName:   podName,
		PodIP:     podIP,
		Phase:     phase,
		Ready:     isReady,
		Message:   fmt.Sprintf("Sandbox phase: %s", phase),
	}
	if reason, _ := statusMap["terminationReason"].(string); strings.TrimSpace(reason) != "" {
		out.TerminationReason = strings.TrimSpace(reason)
	}
	switch v := statusMap["exitCode"].(type) {
	case int64:
		ec := int32(v)
		out.ExitCode = &ec
	case int32:
		ec := v
		out.ExitCode = &ec
	case float64:
		ec := int32(v)
		out.ExitCode = &ec
	}
	if rawStarted, _ := statusMap["startedAt"].(string); strings.TrimSpace(rawStarted) != "" {
		if parsed, err := time.Parse(time.RFC3339, rawStarted); err == nil {
			t := metav1.NewTime(parsed)
			out.StartedAt = &t
		}
	}
	pod, lookupErr := p.resolveBackingPodStrict(ctx, task, podName)
	if lookupErr != nil {
		return nil, lookupErr
	}
	if task != nil && task.Spec.Repository.PushMode == v1alpha1.AgentTaskPushModeNone && rawPhase == "Succeeded" {
		lookupName := strings.TrimSpace(podName)
		if pod != nil && pod.Name != "" {
			lookupName = pod.Name
		}
		if (pod == nil || !podAgentContainerTerminated(pod)) && p.clientset != nil && lookupName != "" {
			if livePod, err := p.clientset.CoreV1().Pods(task.Namespace).Get(ctx, lookupName, metav1.GetOptions{}); err == nil && livePod != nil {
				pod = livePod
			}
		}
	}
	if pod != nil {
		out.PodName = pod.Name
		if out.PodIP == "" && pod.Status.PodIP != "" {
			out.PodIP = pod.Status.PodIP
		}
		if rawPhase == "" {
			switch pod.Status.Phase {
			case corev1.PodRunning:
				out.Phase = "Running"
				out.Ready = podHasReadyCondition(pod)
			case corev1.PodSucceeded:
				out.Phase = "Succeeded"
				out.Ready = false
			case corev1.PodFailed:
				out.Phase = "Failed"
				out.Ready = false
			default:
				out.Phase = "Pending"
				out.Ready = false
			}
			out.Message = fmt.Sprintf("Sandbox pod phase: %s", out.Phase)
		} else if task != nil && task.Spec.Repository.PushMode == v1alpha1.AgentTaskPushModeNone && rawPhase == "Succeeded" && !podAgentContainerTerminated(pod) {
			out.Phase = "Running"
			out.Ready = false
			out.Message = "Waiting for sandbox container termination record"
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
	}
	return out, nil
}

func podAgentContainerTerminated(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	target := selectAgentContainerName(pod)
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name == target && cs.State.Terminated != nil {
			return true
		}
	}
	if len(pod.Status.ContainerStatuses) == 1 && pod.Status.ContainerStatuses[0].State.Terminated != nil {
		return true
	}
	return false
}

func podHasReadyCondition(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func selectAgentContainerName(pod *corev1.Pod) string {
	if pod != nil {
		for _, preferred := range []string{"agent", "sandbox"} {
			for _, c := range pod.Spec.Containers {
				if c.Name == preferred {
					return preferred
				}
			}
		}
		if len(pod.Spec.Containers) > 0 && pod.Spec.Containers[0].Name != "" {
			return pod.Spec.Containers[0].Name
		}
	}
	return "agent"
}

func (p *AgentSandboxProvider) resolveBackingPod(ctx context.Context, task *v1alpha1.AgentTask, podName string) *corev1.Pod {
	pod, _ := p.resolveBackingPodStrict(ctx, task, podName)
	return pod
}

func (p *AgentSandboxProvider) resolveBackingPodStrict(ctx context.Context, task *v1alpha1.AgentTask, podName string) (*corev1.Pod, error) {
	if p == nil || p.client == nil || task == nil {
		return nil, nil
	}
	var getErr error
	if name := strings.TrimSpace(podName); name != "" {
		pod := &corev1.Pod{}
		err := p.client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: name}, pod)
		if err == nil {
			return pod, nil
		}
		if !apierrors.IsNotFound(err) {
			getErr = err
		}
	}
	podList := &corev1.PodList{}
	if err := p.client.List(ctx, podList, client.InNamespace(task.Namespace), client.MatchingLabels{
		"divergedev.com/agent-task": pkgauth.TaskLabelValue(task.Name),
	}); err != nil {
		if getErr != nil {
			return nil, fmt.Errorf("lookup backing pod for %s: get=%v list=%w", task.Name, getErr, err)
		}
		return nil, fmt.Errorf("list backing pods for %s: %w", task.Name, err)
	}
	if len(podList.Items) == 0 {
		if getErr != nil {
			return nil, fmt.Errorf("get backing pod for %s: %w", task.Name, getErr)
		}
		return nil, nil
	}
	best := &podList.Items[0]
	for i := range podList.Items[1:] {
		cand := &podList.Items[i+1]
		bestDeleting := !best.DeletionTimestamp.IsZero()
		candDeleting := !cand.DeletionTimestamp.IsZero()
		if bestDeleting != candDeleting {
			if !candDeleting {
				best = cand
			}
			continue
		}
		if cand.CreationTimestamp.After(best.CreationTimestamp.Time) {
			best = cand
		} else if cand.CreationTimestamp.Equal(&best.CreationTimestamp) && cand.Name > best.Name {
			best = cand
		}
	}
	return best, nil
}

// StreamLogs streams the logs of the sandbox pod.
func (p *AgentSandboxProvider) StreamLogs(ctx context.Context, task *v1alpha1.AgentTask, opts pkgsandbox.LogOptions) (io.ReadCloser, error) {
	status, err := p.Status(ctx, task)
	if err != nil {
		return nil, err
	}
	if status.PodName == "" {
		return nil, fmt.Errorf("sandbox pod not yet scheduled for task %s", task.Name)
	}

	if p.clientset == nil {
		return io.NopCloser(strings.NewReader("clientset not available for log streaming\n")), nil
	}

	containerName := "agent"
	if p.client != nil {
		if pod := p.resolveBackingPod(ctx, task, status.PodName); pod != nil {
			containerName = selectAgentContainerName(pod)
		}
	}

	podLogOpts := &corev1.PodLogOptions{
		Container:  containerName,
		Follow:     opts.Follow,
		Timestamps: opts.Timestamps,
	}
	if opts.TailLines != nil {
		podLogOpts.TailLines = opts.TailLines
	}

	streamCtx, cancel := context.WithCancel(ctx)
	req := p.clientset.CoreV1().Pods(task.Namespace).GetLogs(status.PodName, podLogOpts)
	stream, err := req.Stream(streamCtx)
	if err != nil {
		cancel()
		return nil, err
	}
	return &cancelableReadCloser{ReadCloser: stream, cancel: cancel}, nil
}

type cancelableReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelableReadCloser) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	return c.ReadCloser.Close()
}

// DefaultAgentImage is the fallback container image for autonomous agent sandboxes.
const DefaultAgentImage = "ghcr.io/divergedev/diverge-agent:latest"

// DefaultResourceBounds specifies conservative CPU and memory bounds for sandbox workloads.
var DefaultResourceBounds = map[string]interface{}{
	"requests": map[string]interface{}{
		"cpu":    "500m",
		"memory": "512Mi",
	},
	"limits": map[string]interface{}{
		"cpu":    "2",
		"memory": "2Gi",
	},
}

// buildTaskContainerEnv constructs the canonical environment variables for an AgentTask sandbox container,
// enforcing external orchestration and PushMode=none credential isolation.
func buildTaskContainerEnv(task *v1alpha1.AgentTask) []corev1.EnvVar {
	baseBranch := task.Spec.Repository.BaseBranch
	if baseBranch == "" {
		baseBranch = "main"
	}

	previewEnvName := strings.TrimSpace(task.Annotations["divergedev.com/preview-environment"])
	if previewEnvName == "" {
		previewEnvName = fmt.Sprintf("agent-preview-%s", pkgauth.TaskLabelValue(task.Name))
	}

	env := []corev1.EnvVar{
		{Name: "HOME", Value: "/tmp"},
		{Name: "GIT_CONFIG_GLOBAL", Value: "/tmp/.gitconfig"},
		{Name: "GIT_AUTHOR_NAME", Value: "Diverge Agent"},
		{Name: "GIT_AUTHOR_EMAIL", Value: "agent@divergedev.com"},
		{Name: "GIT_COMMITTER_NAME", Value: "Diverge Agent"},
		{Name: "GIT_COMMITTER_EMAIL", Value: "agent@divergedev.com"},
		{Name: "DIVERGE_TASK_NAME", Value: task.Name},
		{Name: "DIVERGE_TASK_NAMESPACE", Value: task.Namespace},
		{Name: "DIVERGE_OBJECTIVE", Value: task.Spec.Objective},
		{Name: "DIVERGE_REPO_URL", Value: task.Spec.Repository.URL},
		{Name: "DIVERGE_BASE_BRANCH", Value: baseBranch},
		{Name: "DIVERGE_WORKING_BRANCH", Value: task.Spec.Repository.WorkingBranch},
		{Name: "DIVERGE_DRAFT_PR", Value: strconv.FormatBool(task.Spec.DraftPR)},
		{Name: "DIVERGE_BUDGET_USD", Value: task.Spec.BudgetUSD},
		{Name: "DIVERGE_MAX_ITERATIONS", Value: strconv.Itoa(int(task.Spec.MaxIterations))},
		{Name: "DIVERGE_PREVIEW_HEADER_KEY", Value: "x-diverge-env"},
		{Name: "DIVERGE_PREVIEW_HEADER_VALUE", Value: previewEnvName},
	}

	if task.Spec.OrchestrationMode == v1alpha1.AgentTaskOrchestrationModeExternal {
		env = append(env, corev1.EnvVar{Name: "DIVERGE_ORCHESTRATION_MODE", Value: string(v1alpha1.AgentTaskOrchestrationModeExternal)})
	} else {
		serverBaseURL := resolveServerBaseURL()
		env = append(env,
			corev1.EnvVar{Name: "DIVERGE_TOKEN_FILE", Value: "/etc/diverge/token/token"},
			corev1.EnvVar{Name: "DIVERGE_MCP_URL", Value: serverBaseURL + "/mcp"},
			corev1.EnvVar{Name: "DIVERGE_METER_URL", Value: serverBaseURL + "/api/v1/agenttask/meter"},
		)
	}

	if previewURL := strings.TrimSpace(task.Annotations["divergedev.com/preview-url"]); previewURL != "" {
		env = append(env, corev1.EnvVar{Name: "DIVERGE_PREVIEW_URL", Value: previewURL})
	}
	if guidance := strings.TrimSpace(task.Annotations["divergedev.com/guidance"]); guidance != "" {
		env = append(env, corev1.EnvVar{Name: "DIVERGE_GUIDANCE", Value: guidance})
	}

	useSecretsMount := hasTaskSecretsMount(task)
	if useSecretsMount {
		env = append(env, corev1.EnvVar{Name: "DIVERGE_SECRETS_DIR", Value: taskSecretsMountPath})
	}

	if task.Spec.Repository.PushMode == v1alpha1.AgentTaskPushModeNone {
		env = append(env,
			corev1.EnvVar{Name: "DIVERGE_PUSH_MODE", Value: string(v1alpha1.AgentTaskPushModeNone)},
			corev1.EnvVar{Name: "DIVERGE_OUT_DIR", Value: "/work/out"},
		)
		if sha := strings.TrimSpace(task.Spec.Repository.BaseSHA); sha != "" {
			env = append(env, corev1.EnvVar{Name: "DIVERGE_BASE_SHA", Value: sha})
		}
		if len(task.Spec.Sandbox.SecretEnv) == 0 && strings.TrimSpace(task.Spec.Sandbox.SecretRef) == "" {
			if u := strings.TrimSpace(task.Spec.Repository.TarballURL); u != "" {
				env = append(env, corev1.EnvVar{Name: "DIVERGE_TARBALL_URL", Value: u})
			}
			if u := strings.TrimSpace(task.Spec.Repository.UploadPatchURL); u != "" {
				env = append(env, corev1.EnvVar{Name: "DIVERGE_UPLOAD_PATCH_URL", Value: u})
			}
			if u := strings.TrimSpace(task.Spec.Repository.UploadMetaURL); u != "" {
				env = append(env, corev1.EnvVar{Name: "DIVERGE_UPLOAD_META_URL", Value: u})
			}
			if u := strings.TrimSpace(task.Spec.Repository.UploadCheckpointURL); u != "" {
				env = append(env, corev1.EnvVar{Name: "DIVERGE_UPLOAD_CHECKPOINT_URL", Value: u})
			}
		}
	} else if scmSecret := strings.TrimSpace(task.Annotations["divergedev.com/scm-secret"]); IsAllowedSCMSecretName(scmSecret) {
		env = append(env, corev1.EnvVar{
			Name: "DIVERGE_SCM_TOKEN",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: scmSecret},
					Key:                  "token",
					Optional:             ptr(true),
				},
			},
		})
	}

	if len(task.Spec.Sandbox.Env) > 0 {
		env = mergeTaskEnvVars(env, task.Spec.Sandbox.Env, task.Spec.Repository.PushMode == v1alpha1.AgentTaskPushModeNone, task.Spec.OrchestrationMode == v1alpha1.AgentTaskOrchestrationModeExternal)
	}
	return env
}

func mergeTaskEnvVars(base, overrides []corev1.EnvVar, pushNone, external bool) []corev1.EnvVar {
	indexByName := make(map[string]int, len(base))
	out := make([]corev1.EnvVar, len(base))
	copy(out, base)
	for i, e := range out {
		indexByName[e.Name] = i
	}
	for _, ov := range overrides {
		name := strings.TrimSpace(ov.Name)
		if name == "" {
			continue
		}
		switch name {
		case "DIVERGE_PUSH_MODE", "DIVERGE_ORCHESTRATION_MODE", "DIVERGE_TARBALL_URL",
			"DIVERGE_UPLOAD_PATCH_URL", "DIVERGE_UPLOAD_META_URL", "DIVERGE_UPLOAD_CHECKPOINT_URL", "DIVERGE_OUT_DIR", "DIVERGE_SECRETS_DIR":
			continue
		}
		if pushNone && (name == "DIVERGE_SCM_TOKEN" || name == "GITHUB_TOKEN" || name == "GITLAB_TOKEN") {
			continue
		}
		if external && (name == "DIVERGE_TOKEN_FILE" || name == "DIVERGE_MCP_URL" || name == "DIVERGE_METER_URL" || name == "DIVERGE_MACAROON_TOKEN") {
			continue
		}
		ov.Name = name
		if idx, exists := indexByName[name]; exists {
			out[idx] = ov
		} else {
			indexByName[name] = len(out)
			out = append(out, ov)
		}
	}
	return out
}

func toUnstructuredEnvList(env []corev1.EnvVar) []interface{} {
	out := make([]interface{}, 0, len(env))
	for _, e := range env {
		item := map[string]interface{}{"name": e.Name}
		if e.ValueFrom != nil {
			vf := map[string]interface{}{}
			if e.ValueFrom.SecretKeyRef != nil {
				sec := map[string]interface{}{
					"name": e.ValueFrom.SecretKeyRef.Name,
					"key":  e.ValueFrom.SecretKeyRef.Key,
				}
				if e.ValueFrom.SecretKeyRef.Optional != nil {
					sec["optional"] = *e.ValueFrom.SecretKeyRef.Optional
				}
				vf["secretKeyRef"] = sec
			}
			if e.ValueFrom.ConfigMapKeyRef != nil {
				cm := map[string]interface{}{
					"name": e.ValueFrom.ConfigMapKeyRef.Name,
					"key":  e.ValueFrom.ConfigMapKeyRef.Key,
				}
				if e.ValueFrom.ConfigMapKeyRef.Optional != nil {
					cm["optional"] = *e.ValueFrom.ConfigMapKeyRef.Optional
				}
				vf["configMapKeyRef"] = cm
			}
			if e.ValueFrom.FieldRef != nil {
				fr := map[string]interface{}{
					"fieldPath": e.ValueFrom.FieldRef.FieldPath,
				}
				if e.ValueFrom.FieldRef.APIVersion != "" {
					fr["apiVersion"] = e.ValueFrom.FieldRef.APIVersion
				}
				vf["fieldRef"] = fr
			}
			if e.ValueFrom.ResourceFieldRef != nil {
				rf := map[string]interface{}{
					"resource": e.ValueFrom.ResourceFieldRef.Resource,
				}
				if e.ValueFrom.ResourceFieldRef.ContainerName != "" {
					rf["containerName"] = e.ValueFrom.ResourceFieldRef.ContainerName
				}
				if !e.ValueFrom.ResourceFieldRef.Divisor.IsZero() {
					rf["divisor"] = e.ValueFrom.ResourceFieldRef.Divisor.String()
				}
				vf["resourceFieldRef"] = rf
			}
			if len(vf) > 0 {
				item["valueFrom"] = vf
			} else {
				item["value"] = e.Value
			}
		} else {
			item["value"] = e.Value
		}
		out = append(out, item)
	}
	return out
}

func toClaimEnvList(env []corev1.EnvVar) []interface{} {
	out := make([]interface{}, 0, len(env))
	for _, e := range env {
		if e.ValueFrom != nil {
			continue
		}
		out = append(out, map[string]interface{}{
			"name":  e.Name,
			"value": e.Value,
		})
	}
	return out
}

func resolvedImage(task *v1alpha1.AgentTask) string {
	if img := strings.TrimSpace(task.Spec.Sandbox.Image); img != "" {
		return img
	}
	if img := strings.TrimSpace(task.Annotations["divergedev.com/sandbox-image"]); img != "" {
		return img
	}
	return DefaultAgentImage
}

func resolvedRuntimeClass(task *v1alpha1.AgentTask) string {
	if rc := strings.TrimSpace(task.Spec.Sandbox.RuntimeClassName); rc != "" {
		return rc
	}
	return strings.TrimSpace(task.Annotations["divergedev.com/runtime-class"])
}

func resolvedVolumeSize(task *v1alpha1.AgentTask) string {
	if sz := strings.TrimSpace(task.Spec.Sandbox.VolumeSize); sz != "" {
		return sz
	}
	return "10Gi"
}

func resolvedTaskSecretsName(task *v1alpha1.AgentTask) string {
	if ref := strings.TrimSpace(task.Spec.Sandbox.SecretRef); ref != "" {
		return ref
	}
	return pkgauth.TaskSecretsName(task.Name)
}

func hasTaskSecretsMount(task *v1alpha1.AgentTask) bool {
	return task.Spec.Repository.PushMode == v1alpha1.AgentTaskPushModeNone ||
		len(task.Spec.Sandbox.SecretEnv) > 0 ||
		strings.TrimSpace(task.Spec.Sandbox.SecretRef) != ""
}

func taskPodLabelsMap(task *v1alpha1.AgentTask, extra ...map[string]string) map[string]string {
	labels := make(map[string]string, len(task.Spec.Sandbox.PodLabels)+4)
	for k, v := range task.Spec.Sandbox.PodLabels {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" {
			continue
		}
		labels[trimmedKey] = v
	}
	for _, m := range extra {
		for k, v := range m {
			labels[k] = v
		}
	}
	labels["divergedev.com/agent-task"] = pkgauth.TaskLabelValue(task.Name)
	labels["app.kubernetes.io/managed-by"] = "diverge"
	return labels
}

func taskPodLabels(task *v1alpha1.AgentTask) map[string]interface{} {
	raw := taskPodLabelsMap(task)
	labels := make(map[string]interface{}, len(raw))
	for k, v := range raw {
		labels[k] = v
	}
	return labels
}

// BuildSandboxClaimSpec constructs a modular SandboxClaim spec according to task configurations.
// When PoolRef or TemplateRef is set, runtimeClassName, nodeSelector, tolerations, and volumes
// are inherited from the referenced SandboxTemplate / SandboxWarmPool (only env literals, labels,
// and lifecycle are set on the SandboxClaim per the agents.x-k8s.io SandboxClaim schema).
func BuildSandboxClaimSpec(task *v1alpha1.AgentTask) map[string]interface{} {
	spec := map[string]interface{}{}
	env := buildTaskContainerEnv(task)
	labels := taskPodLabels(task)

	hasPool := strings.TrimSpace(task.Spec.Sandbox.PoolRef) != ""
	hasTemplate := strings.TrimSpace(task.Spec.Sandbox.TemplateRef) != ""

	if hasPool || hasTemplate {
		if hasPool {
			spec["warmPoolRef"] = map[string]interface{}{
				"name": task.Spec.Sandbox.PoolRef,
			}
		}
		if hasTemplate {
			spec["sandboxTemplateRef"] = map[string]interface{}{
				"name": task.Spec.Sandbox.TemplateRef,
			}
		}
		spec["env"] = toClaimEnvList(env)
		spec["additionalPodMetadata"] = map[string]interface{}{
			"labels": labels,
		}
		lifecycle := map[string]interface{}{
			"shutdownPolicy": "Delete",
		}
		if task.Spec.TTLSecondsAfterFinished != nil {
			lifecycle["ttlSecondsAfterFinished"] = int64(*task.Spec.TTLSecondsAfterFinished)
		}
		spec["lifecycle"] = lifecycle
		return spec
	}

	isExternal := task.Spec.OrchestrationMode == v1alpha1.AgentTaskOrchestrationModeExternal
	useOutWorkDir := task.Spec.Repository.PushMode == v1alpha1.AgentTaskPushModeNone || task.Spec.Sandbox.EphemeralWorkspace

	resources := DefaultResourceBounds
	if task.Spec.Sandbox.Resources != nil {
		resMap := map[string]interface{}{}
		if len(task.Spec.Sandbox.Resources.Requests) > 0 {
			reqs := map[string]interface{}{}
			for k, q := range task.Spec.Sandbox.Resources.Requests {
				reqs[string(k)] = q.String()
			}
			resMap["requests"] = reqs
		}
		if len(task.Spec.Sandbox.Resources.Limits) > 0 {
			lims := map[string]interface{}{}
			for k, q := range task.Spec.Sandbox.Resources.Limits {
				lims[string(k)] = q.String()
			}
			resMap["limits"] = lims
		}
		if len(resMap) > 0 {
			resources = resMap
		}
	}

	mounts := []interface{}{
		map[string]interface{}{
			"name":      "workspace",
			"mountPath": "/workspace",
		},
		map[string]interface{}{
			"name":      "tmp",
			"mountPath": "/tmp",
		},
	}
	volumes := []interface{}{
		map[string]interface{}{
			"name": "workspace",
			"emptyDir": map[string]interface{}{
				"sizeLimit": resolvedVolumeSize(task),
			},
		},
		map[string]interface{}{
			"name": "tmp",
			"emptyDir": map[string]interface{}{
				"sizeLimit": "1Gi",
			},
		},
	}
	if useOutWorkDir {
		mounts = append(mounts, map[string]interface{}{
			"name":      "work",
			"mountPath": "/work",
		})
		volumes = append(volumes, map[string]interface{}{
			"name": "work",
			"emptyDir": map[string]interface{}{
				"sizeLimit": "2Gi",
			},
		})
	}
	if !isExternal {
		mounts = append(mounts, map[string]interface{}{
			"name":      "token",
			"mountPath": "/etc/diverge/token",
			"readOnly":  true,
		})
		volumes = append(volumes, map[string]interface{}{
			"name": "token",
			"secret": map[string]interface{}{
				"secretName":  pkgauth.SecretName(task.Name),
				"defaultMode": int64(0440),
				"optional":    true,
			},
		})
	}
	if hasTaskSecretsMount(task) {
		optionalMount := strings.TrimSpace(task.Spec.Sandbox.SecretRef) == ""
		mounts = append(mounts, map[string]interface{}{
			"name":      "task-secrets",
			"mountPath": taskSecretsMountPath,
			"readOnly":  true,
		})
		volumes = append(volumes, map[string]interface{}{
			"name": "task-secrets",
			"secret": map[string]interface{}{
				"secretName":  resolvedTaskSecretsName(task),
				"defaultMode": int64(0440),
				"optional":    optionalMount,
			},
		})
	}
	for _, cv := range task.Spec.Sandbox.CacheVolumes {
		ro := true
		if cv.ReadOnly != nil {
			ro = *cv.ReadOnly
		}
		vm := map[string]interface{}{
			"name":      cv.Name,
			"mountPath": cv.MountPath,
			"readOnly":  ro,
		}
		if strings.TrimSpace(cv.SubPath) != "" {
			vm["subPath"] = strings.TrimSpace(cv.SubPath)
		}
		mounts = append(mounts, vm)
		volumes = append(volumes, map[string]interface{}{
			"name": cv.Name,
			"persistentVolumeClaim": map[string]interface{}{
				"claimName": cv.ClaimName,
				"readOnly":  ro,
			},
		})
	}

	podSpec := map[string]interface{}{
		"automountServiceAccountToken": false,
		"securityContext": map[string]interface{}{
			"runAsNonRoot": true,
			"runAsUser":    int64(10001),
			"runAsGroup":   int64(10001),
			"fsGroup":      int64(10001),
			"seccompProfile": map[string]interface{}{
				"type": "RuntimeDefault",
			},
		},
		"containers": []interface{}{
			map[string]interface{}{
				"name":      "agent",
				"image":     resolvedImage(task),
				"env":       toUnstructuredEnvList(env),
				"resources": resources,
				"securityContext": map[string]interface{}{
					"allowPrivilegeEscalation": false,
					"readOnlyRootFilesystem":   true,
					"capabilities": map[string]interface{}{
						"drop": []interface{}{"ALL"},
					},
				},
				"volumeMounts": mounts,
			},
		},
		"volumes": volumes,
	}

	if rc := resolvedRuntimeClass(task); rc != "" {
		podSpec["runtimeClassName"] = rc
	}
	if pc := strings.TrimSpace(task.Spec.Sandbox.PriorityClassName); pc != "" {
		podSpec["priorityClassName"] = pc
	}
	if len(task.Spec.Sandbox.ImagePullSecrets) > 0 {
		pullSecrets := make([]interface{}, 0, len(task.Spec.Sandbox.ImagePullSecrets))
		for _, ips := range task.Spec.Sandbox.ImagePullSecrets {
			if name := strings.TrimSpace(ips.Name); name != "" {
				pullSecrets = append(pullSecrets, map[string]interface{}{"name": name})
			}
		}
		if len(pullSecrets) > 0 {
			podSpec["imagePullSecrets"] = pullSecrets
		}
	}
	if len(task.Spec.Sandbox.NodeSelector) > 0 {
		ns := map[string]interface{}{}
		for k, v := range task.Spec.Sandbox.NodeSelector {
			ns[k] = v
		}
		podSpec["nodeSelector"] = ns
	}
	if len(task.Spec.Sandbox.Tolerations) > 0 {
		tols := make([]interface{}, 0, len(task.Spec.Sandbox.Tolerations))
		for _, t := range task.Spec.Sandbox.Tolerations {
			m := map[string]interface{}{}
			if t.Key != "" {
				m["key"] = t.Key
			}
			if t.Operator != "" {
				m["operator"] = string(t.Operator)
			}
			if t.Value != "" {
				m["value"] = t.Value
			}
			if t.Effect != "" {
				m["effect"] = string(t.Effect)
			}
			if t.TolerationSeconds != nil {
				m["tolerationSeconds"] = *t.TolerationSeconds
			}
			tols = append(tols, m)
		}
		podSpec["tolerations"] = tols
	}

	// Standalone pod template fallback with explicit resource bounds, ephemeral disk limits,
	// NetworkPolicy isolation labels, and non-root security context.
	spec["template"] = map[string]interface{}{
		"metadata": map[string]interface{}{
			"labels": labels,
		},
		"spec": podSpec,
	}
	return spec
}
