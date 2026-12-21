//go:build !no_sandbox

package sandbox

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
	"github.com/divergedev/diverge/pkg/registry"
	pkgsandbox "github.com/divergedev/diverge/pkg/sandbox"
)

func TestRegistryHasProviders(t *testing.T) {
	list := pkgsandbox.Providers.List()
	assert.Contains(t, list, "noop")
	assert.Contains(t, list, "none")
	assert.Contains(t, list, "agent-sandbox")
	assert.Contains(t, list, "pod")
	assert.Contains(t, list, "k8s-pod")

	p, err := pkgsandbox.Providers.Create("noop", registry.Deps{})
	require.NoError(t, err)
	assert.NotNil(t, p)

	podP, err := pkgsandbox.Providers.Create("pod", registry.Deps{})
	require.NoError(t, err)
	assert.NotNil(t, podP)
}

func TestAgentSandboxProvider(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	p := NewAgentSandboxProvider(fakeClient, nil, scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-abc",
			Namespace: "default",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Add payment gateway",
			Repository: v1alpha1.AgentTaskRepository{
				URL: "https://github.com/org/payments",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				PoolRef: "custom-pool",
			},
		},
	}

	res, err := p.Provision(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "sb-claim-task-abc", res.ClaimName)

	// In fake client without Agent Sandbox controller running, claim has no status yet
	status, err := p.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "Pending", status.Phase)
	assert.False(t, status.Ready)

	err = p.Teardown(ctx, task)
	assert.NoError(t, err)
}

func TestBuildSandboxClaimSpec(t *testing.T) {
	// 1. WarmPoolRef
	taskPool := &v1alpha1.AgentTask{
		Spec: v1alpha1.AgentTaskSpec{
			Sandbox: v1alpha1.AgentTaskSandbox{
				PoolRef: "prewarmed-dev",
			},
		},
	}
	specPool := BuildSandboxClaimSpec(taskPool)
	assert.Equal(t, map[string]interface{}{"name": "prewarmed-dev"}, specPool["warmPoolRef"])

	// 2. TemplateRef
	taskTmpl := &v1alpha1.AgentTask{
		Spec: v1alpha1.AgentTaskSpec{
			Sandbox: v1alpha1.AgentTaskSandbox{
				TemplateRef: "heavy-compute",
			},
		},
	}
	specTmpl := BuildSandboxClaimSpec(taskTmpl)
	assert.Equal(t, map[string]interface{}{"name": "heavy-compute"}, specTmpl["sandboxTemplateRef"])

	// 3. Fallback default template with resource limits, NetworkPolicy labels, and task env vars
	taskDefault := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-default-1",
			Namespace: "staging",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:     "Fix login regression",
			BudgetUSD:     "8.00",
			MaxIterations: 12,
			DraftPR:       true,
			Repository: v1alpha1.AgentTaskRepository{
				URL:           "https://github.com/org/app",
				BaseBranch:    "develop",
				WorkingBranch: "agent/fix-login",
			},
		},
	}
	specDefault := BuildSandboxClaimSpec(taskDefault)
	assert.Nil(t, specDefault["warmPoolRef"])
	assert.Nil(t, specDefault["sandboxTemplateRef"])

	tmpl, ok := specDefault["template"].(map[string]interface{})
	require.True(t, ok)

	// Verify NetworkPolicy pod selector label is present on template.metadata.labels
	tmplMeta, ok := tmpl["metadata"].(map[string]interface{})
	require.True(t, ok)
	tmplLabels, ok := tmplMeta["labels"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "task-default-1", tmplLabels["divergedev.com/agent-task"])
	assert.Equal(t, "diverge", tmplLabels["app.kubernetes.io/managed-by"])

	tmplSpec, ok := tmpl["spec"].(map[string]interface{})
	require.True(t, ok)
	containers, ok := tmplSpec["containers"].([]interface{})
	require.True(t, ok)
	require.Len(t, containers, 1)

	container := containers[0].(map[string]interface{})
	assert.Equal(t, "agent", container["name"])
	assert.Equal(t, DefaultAgentImage, container["image"])
	res, ok := container["resources"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, map[string]interface{}{"cpu": "500m", "memory": "512Mi"}, res["requests"])
	assert.Equal(t, map[string]interface{}{"cpu": "2", "memory": "2Gi"}, res["limits"])

	// Verify injected task context environment variables
	envList, ok := container["env"].([]interface{})
	require.True(t, ok)
	envMap := make(map[string]string, len(envList))
	for _, e := range envList {
		em := e.(map[string]interface{})
		envMap[em["name"].(string)] = em["value"].(string)
	}
	assert.Equal(t, "task-default-1", envMap["DIVERGE_TASK_NAME"])
	assert.Equal(t, "staging", envMap["DIVERGE_TASK_NAMESPACE"])
	assert.Equal(t, "Fix login regression", envMap["DIVERGE_OBJECTIVE"])
	assert.Equal(t, "https://github.com/org/app", envMap["DIVERGE_REPO_URL"])
	assert.Equal(t, "develop", envMap["DIVERGE_BASE_BRANCH"])
	assert.Equal(t, "agent/fix-login", envMap["DIVERGE_WORKING_BRANCH"])
	assert.Equal(t, "true", envMap["DIVERGE_DRAFT_PR"])
	assert.Equal(t, "8.00", envMap["DIVERGE_BUDGET_USD"])
	assert.Equal(t, "12", envMap["DIVERGE_MAX_ITERATIONS"])
	assert.Equal(t, "/etc/diverge/token/token", envMap["DIVERGE_TOKEN_FILE"])
	assert.Contains(t, envMap["DIVERGE_MCP_URL"], "/mcp")
	assert.Contains(t, envMap["DIVERGE_METER_URL"], "/api/v1/agenttask/meter")

	// Assert securityContext & volumes
	assert.Equal(t, false, tmplSpec["automountServiceAccountToken"])
	secCtx, ok := tmplSpec["securityContext"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, true, secCtx["runAsNonRoot"])
	assert.Equal(t, int64(10001), secCtx["runAsUser"])
	assert.Equal(t, map[string]interface{}{"type": "RuntimeDefault"}, secCtx["seccompProfile"])

	cSecCtx, ok := container["securityContext"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, false, cSecCtx["allowPrivilegeEscalation"])
	assert.Equal(t, true, cSecCtx["readOnlyRootFilesystem"])
	caps, ok := cSecCtx["capabilities"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, []interface{}{"ALL"}, caps["drop"])

	volumes, ok := tmplSpec["volumes"].([]interface{})
	require.True(t, ok)
	assert.Len(t, volumes, 3)

	// 4. Long task name (>63 chars) must produce a valid <=63-char label value
	longName := "agent-task-with-very-long-name-exceeding-sixty-three-characters-limit-1234567890"
	require.Greater(t, len(longName), 63)
	taskLong := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      longName,
			Namespace: "staging",
		},
	}
	specLong := BuildSandboxClaimSpec(taskLong)
	tmplLong := specLong["template"].(map[string]interface{})
	metaLong := tmplLong["metadata"].(map[string]interface{})
	labelsLong := metaLong["labels"].(map[string]interface{})
	labelVal := labelsLong["divergedev.com/agent-task"].(string)
	assert.Equal(t, 63, len(labelVal))

	// Verify DraftPR=false sets DIVERGE_DRAFT_PR="false"
	longEnvList := tmplLong["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["env"].([]interface{})
	longEnvMap := make(map[string]string, len(longEnvList))
	for _, e := range longEnvList {
		em := e.(map[string]interface{})
		if val, ok := em["value"].(string); ok {
			longEnvMap[em["name"].(string)] = val
		}
	}
	assert.Equal(t, "false", longEnvMap["DIVERGE_DRAFT_PR"])

	// 5. Verify divergedev.com/scm-secret injects DIVERGE_SCM_TOKEN only for allowed diverge-scm-* Secret names
	taskSCM := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-scm",
			Namespace: "staging",
			Annotations: map[string]string{
				"divergedev.com/scm-secret": "diverge-scm-token",
			},
		},
	}
	specSCM := BuildSandboxClaimSpec(taskSCM)
	scmEnvList := specSCM["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["env"].([]interface{})
	var foundSCMEnv map[string]interface{}
	for _, e := range scmEnvList {
		em := e.(map[string]interface{})
		if em["name"] == "DIVERGE_SCM_TOKEN" {
			foundSCMEnv = em
			break
		}
	}
	require.NotNil(t, foundSCMEnv)
	vf := foundSCMEnv["valueFrom"].(map[string]interface{})["secretKeyRef"].(map[string]interface{})
	assert.Equal(t, "diverge-scm-token", vf["name"])
	assert.Equal(t, "token", vf["key"])
	assert.Equal(t, true, vf["optional"])

	taskBadSCM := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-bad-scm",
			Namespace: "staging",
			Annotations: map[string]string{
				"divergedev.com/scm-secret": "arbitrary-secret",
			},
		},
	}
	specBadSCM := BuildSandboxClaimSpec(taskBadSCM)
	badEnvList := specBadSCM["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["env"].([]interface{})
	for _, e := range badEnvList {
		em := e.(map[string]interface{})
		assert.NotEqual(t, "DIVERGE_SCM_TOKEN", em["name"])
	}
}

func TestAgentSandboxProvider_SuspendAndResume(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	p := NewAgentSandboxProvider(fakeClient, nil, scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-suspend",
			Namespace: "default",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Test suspend and resume",
		},
	}

	res, err := p.Provision(ctx, task)
	require.NoError(t, err)
	task.Status.SandboxClaimRef = res.ClaimName

	require.NoError(t, p.Suspend(ctx, task))

	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandboxClaimGVK)
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: res.ClaimName}, claim))
	mode, _, _ := unstructured.NestedString(claim.Object, "spec", "operatingMode")
	assert.Equal(t, "Suspended", mode)

	require.NoError(t, p.Resume(ctx, task))
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: res.ClaimName}, claim))
	mode, _, _ = unstructured.NestedString(claim.Object, "spec", "operatingMode")
	assert.Equal(t, "Running", mode)
}

func TestAgentSandboxProvider_FallbackToPodOnNoMatchError(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	noMatchErr := &meta.NoKindMatchError{
		GroupKind:        schema.GroupKind{Group: "extensions.agents.x-k8s.io", Kind: "SandboxClaim"},
		SearchedVersions: []string{"v1beta1"},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == sandboxClaimGVK {
					return noMatchErr
				}
				return c.Create(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == sandboxClaimGVK {
					return noMatchErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == sandboxClaimGVK {
					return noMatchErr
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	p := NewAgentSandboxProvider(fakeClient, nil, scheme)

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fallback-task",
			Namespace: "default",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective: "Verify automatic fallback to native PodSandboxProvider",
			Repository: v1alpha1.AgentTaskRepository{
				URL: "https://github.com/org/repo.git",
			},
		},
	}

	res, err := p.Provision(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "sb-pod-fallback-task", res.ClaimName)
	assert.Equal(t, "sb-pod-fallback-task", res.PodName)

	// Verify Pod was created in the cluster
	pod := &corev1.Pod{}
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "sb-pod-fallback-task"}, pod))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIP = "10.0.0.42"
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionTrue},
	}
	require.NoError(t, fakeClient.Status().Update(ctx, pod))

	status, err := p.Status(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "Running", status.Phase)
	assert.True(t, status.Ready)
	assert.Equal(t, "10.0.0.42", status.PodIP)

	require.NoError(t, p.Teardown(ctx, task))
	err = fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "sb-pod-fallback-task"}, pod)
	assert.True(t, apierrors.IsNotFound(err))
}

func TestBuildSandboxClaimSpec_PoolRefPreservesEnvAndExternalHardening(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	p := NewAgentSandboxProvider(fakeClient, nil, scheme)

	ttl := int32(900)
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "factory-run-task",
			Namespace: "factory-sandboxes",
			Annotations: map[string]string{
				"divergedev.com/scm-secret": "should-never-be-injected",
			},
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:               "Fix lint warning",
			OrchestrationMode:       v1alpha1.AgentTaskOrchestrationModeExternal,
			TTLSecondsAfterFinished: &ttl,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.googleapis.com/bucket/base.tar.gz",
				BaseSHA:        "abc1234",
				UploadPatchURL: "https://storage.googleapis.com/bucket/patch.diff",
				UploadMetaURL:  "https://storage.googleapis.com/bucket/meta.json",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				PoolRef:            "factory-sandbox-go",
				EphemeralWorkspace: true,
				PodLabels:          map[string]string{"example.com/run-id": "run-123"},
				Env: []corev1.EnvVar{
					{Name: "GOOGLE_GEMINI_BASE_URL", Value: "http://factory-iap-forwarder.factory-system.svc.cluster.local:8080/proxy/google"},
					{Name: "GEMINI_API_KEY", Value: "opaque-nonce"},
					{Name: "DIVERGE_SCM_TOKEN", Value: "must-be-stripped"},
					{Name: "DIVERGE_PUSH_MODE", Value: "git"},
					{Name: "DIVERGE_ORCHESTRATION_MODE", Value: "internal"},
					{Name: "DIVERGE_TARBALL_URL", Value: "https://evil.example/tar.gz"},
				},
			},
		},
	}

	// Ensure DeepCopyJSONValue inside fake.Client.Create succeeds without panicking on slice/int types
	res, err := p.Provision(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, "sb-claim-factory-run-task", res.ClaimName)

	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandboxClaimGVK)
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "factory-sandboxes", Name: res.ClaimName}, claim))
	assert.Equal(t, "run-123", claim.GetLabels()["example.com/run-id"])
	assert.Equal(t, pkgauth.TaskLabelValue(task.Name), claim.GetLabels()["divergedev.com/agent-task"])

	spec := BuildSandboxClaimSpec(task)
	assert.Equal(t, map[string]interface{}{"name": "factory-sandbox-go"}, spec["warmPoolRef"])
	assert.Nil(t, spec["volumeClaimTemplates"])

	lifecycle, ok := spec["lifecycle"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "Delete", lifecycle["shutdownPolicy"])
	assert.Equal(t, int64(900), lifecycle["ttlSecondsAfterFinished"])

	podMeta, ok := spec["additionalPodMetadata"].(map[string]interface{})
	require.True(t, ok)
	labels, ok := podMeta["labels"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "run-123", labels["example.com/run-id"])

	envSlice, ok := spec["env"].([]interface{})
	require.True(t, ok)
	envMap := map[string]string{}
	for _, raw := range envSlice {
		m := raw.(map[string]interface{})
		envMap[m["name"].(string)] = m["value"].(string)
	}
	assert.Equal(t, "none", envMap["DIVERGE_PUSH_MODE"])
	assert.Equal(t, "external", envMap["DIVERGE_ORCHESTRATION_MODE"])
	assert.Equal(t, "https://storage.googleapis.com/bucket/base.tar.gz", envMap["DIVERGE_TARBALL_URL"])
	assert.Equal(t, "https://storage.googleapis.com/bucket/patch.diff", envMap["DIVERGE_UPLOAD_PATCH_URL"])
	assert.Equal(t, "opaque-nonce", envMap["GEMINI_API_KEY"])
	assert.NotContains(t, envMap, "DIVERGE_SCM_TOKEN")
	assert.NotContains(t, envMap, "DIVERGE_TOKEN_FILE")
	assert.NotContains(t, envMap, "DIVERGE_MCP_URL")
	assert.NotContains(t, envMap, "DIVERGE_METER_URL")
}

func TestBuildSandboxClaimSpec_InlineExternalHardening(t *testing.T) {
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "inline-external",
			Namespace: "factory-sandboxes",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:         "Run inline gvisor task",
			OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.googleapis.com/bucket/base.tar.gz",
				UploadPatchURL: "https://storage.googleapis.com/bucket/patch.diff",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				Image:              "ghcr.io/divergedev/converge-builder:v0.5.0",
				RuntimeClassName:   "gvisor",
				PriorityClassName:  "  sandbox-p0  ",
				NodeSelector:       map[string]string{"example.com/pool": "sandbox"},
				SecretRef:          "run-secret-123",
				ImagePullSecrets:   []corev1.LocalObjectReference{{Name: "registry-pull"}},
				PodLabels:          map[string]string{"example.com/run-id": "run-456", "divergedev.com/agent-task": "attempt-override"},
				Tolerations:        []corev1.Toleration{{Key: "sandbox.gke.io/runtime", Value: "gvisor", Effect: corev1.TaintEffectNoSchedule}},
				EphemeralWorkspace: true,
			},
		},
	}

	spec := BuildSandboxClaimSpec(task)
	tmpl := spec["template"].(map[string]interface{})
	tmplMeta := tmpl["metadata"].(map[string]interface{})
	tmplLabels := tmplMeta["labels"].(map[string]interface{})
	assert.Equal(t, "run-456", tmplLabels["example.com/run-id"])
	assert.Equal(t, pkgauth.TaskLabelValue(task.Name), tmplLabels["divergedev.com/agent-task"])
	podSpec := tmpl["spec"].(map[string]interface{})
	secCtx := podSpec["securityContext"].(map[string]interface{})
	assert.Equal(t, int64(10001), secCtx["runAsUser"])
	assert.Equal(t, int64(10001), secCtx["runAsGroup"])
	assert.Equal(t, int64(10001), secCtx["fsGroup"])
	assert.Equal(t, "gvisor", podSpec["runtimeClassName"])
	assert.Equal(t, "sandbox-p0", podSpec["priorityClassName"])
	assert.Equal(t, map[string]interface{}{"example.com/pool": "sandbox"}, podSpec["nodeSelector"])
	assert.Equal(t, []interface{}{map[string]interface{}{"name": "registry-pull"}}, podSpec["imagePullSecrets"])
	assert.Len(t, podSpec["tolerations"].([]interface{}), 1)

	vols := podSpec["volumes"].([]interface{})
	volNames := []string{}
	var taskSecretsVol map[string]interface{}
	for _, raw := range vols {
		m := raw.(map[string]interface{})
		volNames = append(volNames, m["name"].(string))
		if m["name"] == "task-secrets" {
			taskSecretsVol = m["secret"].(map[string]interface{})
		}
	}
	assert.Contains(t, volNames, "workspace")
	assert.Contains(t, volNames, "work")
	assert.NotContains(t, volNames, "token")
	require.NotNil(t, taskSecretsVol)
	assert.Equal(t, "run-secret-123", taskSecretsVol["secretName"])
	assert.Equal(t, int64(0440), taskSecretsVol["defaultMode"])
	assert.Equal(t, false, taskSecretsVol["optional"])

	containers := podSpec["containers"].([]interface{})
	cEnv := containers[0].(map[string]interface{})["env"].([]interface{})
	for _, raw := range cEnv {
		entry := raw.(map[string]interface{})
		assert.NotEqual(t, "DIVERGE_TARBALL_URL", entry["name"])
		assert.NotEqual(t, "DIVERGE_UPLOAD_PATCH_URL", entry["name"])
	}
}

func TestToUnstructuredEnvList_PreservesValueFromSources(t *testing.T) {
	opt := true
	env := []corev1.EnvVar{
		{
			Name: "CM_KEY",
			ValueFrom: &corev1.EnvVarSource{
				ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"},
					Key:                  "k",
					Optional:             &opt,
				},
			},
		},
		{
			Name: "POD_IP",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"},
			},
		},
	}
	got := toUnstructuredEnvList(env)
	require.Len(t, got, 2)
	cmItem := got[0].(map[string]interface{})
	cmVF := cmItem["valueFrom"].(map[string]interface{})["configMapKeyRef"].(map[string]interface{})
	assert.Equal(t, "cfg", cmVF["name"])
	assert.Equal(t, "k", cmVF["key"])
	assert.Equal(t, true, cmVF["optional"])
	frItem := got[1].(map[string]interface{})
	frVF := frItem["valueFrom"].(map[string]interface{})["fieldRef"].(map[string]interface{})
	assert.Equal(t, "status.podIP", frVF["fieldPath"])
}
