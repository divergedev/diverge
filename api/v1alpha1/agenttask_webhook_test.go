package v1alpha1

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateAgentTask(t *testing.T) {
	tests := []struct {
		name      string
		task      *AgentTask
		wantErrs  int
		wantField string
	}{
		{
			name: "valid minimal AgentTask",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-1",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix NPE in payment handler",
					Repository: AgentTaskRepository{
						URL: "https://github.com/org/repo.git",
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "valid AgentTask with ssh/git@ URL and budgets",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-2",
					Namespace: "agents",
				},
				Spec: AgentTaskSpec{
					Objective: "Add rate limiting middleware",
					Repository: AgentTaskRepository{
						URL:           "git@github.com:org/repo.git",
						BaseBranch:    "main",
						WorkingBranch: "agent/rate-limit",
					},
					BudgetUSD:     "5.00",
					BudgetTokens:  500000,
					MaxIterations: 5,
					Sandbox: AgentTaskSandbox{
						Provider:       "agent-sandbox",
						TimeoutSeconds: 3600,
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "blocked namespace",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-3",
					Namespace: "kube-system",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix NPE",
					Repository: AgentTaskRepository{
						URL: "https://github.com/org/repo",
					},
				},
			},
			wantErrs:  1,
			wantField: "metadata.namespace",
		},
		{
			name: "empty objective",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-4",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective: "   ",
					Repository: AgentTaskRepository{
						URL: "https://github.com/org/repo",
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.objective",
		},
		{
			name: "missing repository URL",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-5",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective:  "Fix NPE",
					Repository: AgentTaskRepository{},
				},
			},
			wantErrs:  1,
			wantField: "spec.repository.url",
		},
		{
			name: "invalid repository URL scheme",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-6",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix NPE",
					Repository: AgentTaskRepository{
						URL: "file:///etc/passwd",
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.repository.url",
		},
		{
			name: "non-numeric budgetUSD",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-7",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix NPE",
					Repository: AgentTaskRepository{
						URL: "https://github.com/org/repo",
					},
					BudgetUSD: "abc",
				},
			},
			wantErrs:  1,
			wantField: "spec.budgetUSD",
		},
		{
			name: "negative budgetUSD",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-8",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix NPE",
					Repository: AgentTaskRepository{
						URL: "https://github.com/org/repo",
					},
					BudgetUSD: "-5.00",
				},
			},
			wantErrs:  1,
			wantField: "spec.budgetUSD",
		},
		{
			name: "zero budgetUSD",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-9",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix NPE",
					Repository: AgentTaskRepository{
						URL: "https://github.com/org/repo",
					},
					BudgetUSD: "0",
				},
			},
			wantErrs:  1,
			wantField: "spec.budgetUSD",
		},
		{
			name: "negative budgetTokens",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-10",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix NPE",
					Repository: AgentTaskRepository{
						URL: "https://github.com/org/repo",
					},
					BudgetTokens: -100,
				},
			},
			wantErrs:  1,
			wantField: "spec.budgetTokens",
		},
		{
			name: "negative maxIterations and timeoutSeconds",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fix-bug-11",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix NPE",
					Repository: AgentTaskRepository{
						URL: "https://github.com/org/repo",
					},
					MaxIterations: -1,
					Sandbox: AgentTaskSandbox{
						TimeoutSeconds: -60,
					},
				},
			},
			wantErrs:  2,
			wantField: "spec.maxIterations",
		},
		{
			name: "valid pushMode=none with external orchestration and signed URLs",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "builder-run-1",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective:         "Run deterministic go mod tidy",
					OrchestrationMode: AgentTaskOrchestrationModeExternal,
					Repository: AgentTaskRepository{
						PushMode:       AgentTaskPushModeNone,
						TarballURL:     "https://storage.googleapis.com/bucket/base.tar.gz?X-Goog-Signature=abc",
						BaseSHA:        "deadbeef",
						UploadPatchURL: "https://storage.googleapis.com/bucket/patch.diff?X-Goog-Signature=def",
						UploadMetaURL:  "https://storage.googleapis.com/bucket/meta.json?X-Goog-Signature=ghi",
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "pushMode=none rejects scm-secret annotation and missing tarballURL",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "builder-run-bad",
					Namespace:   "factory-sandboxes",
					Annotations: map[string]string{"divergedev.com/scm-secret": "gitlab-token"},
				},
				Spec: AgentTaskSpec{
					Objective: "Fix lint",
					Repository: AgentTaskRepository{
						PushMode:       AgentTaskPushModeNone,
						UploadPatchURL: "https://storage.googleapis.com/bucket/patch.diff",
					},
				},
			},
			wantErrs:  2,
			wantField: "tarballURL",
		},
		{
			name: "pushMode=none rejects DIVERGE_SCM_TOKEN in sandbox env",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "builder-run-env-bad",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix lint",
					Repository: AgentTaskRepository{
						PushMode:       AgentTaskPushModeNone,
						TarballURL:     "https://storage.googleapis.com/bucket/base.tar.gz",
						UploadPatchURL: "https://storage.googleapis.com/bucket/patch.diff",
					},
					Sandbox: AgentTaskSandbox{
						Env: []corev1.EnvVar{{Name: "DIVERGE_SCM_TOKEN", Value: "glpat-secret"}},
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.sandbox.env",
		},
		{
			name: "invalid orchestrationMode",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bad-orch",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective:         "Fix bug",
					OrchestrationMode: AgentTaskOrchestrationMode("unknown"),
					Repository:        AgentTaskRepository{URL: "https://github.com/org/repo"},
				},
			},
			wantErrs:  1,
			wantField: "spec.orchestrationMode",
		},
		{
			name: "pushMode=none rejects plain http signed URLs",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "builder-http-url",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective: "Fix lint",
					Repository: AgentTaskRepository{
						PushMode:       AgentTaskPushModeNone,
						TarballURL:     "http://storage.googleapis.com/bucket/base.tar.gz",
						UploadPatchURL: "https://storage.googleapis.com/bucket/patch.diff",
					},
				},
			},
			wantErrs:  1,
			wantField: "tarballURL",
		},
		{
			name: "invalid sandbox.volumeSize rejected",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bad-vol-size",
					Namespace: "default",
				},
				Spec: AgentTaskSpec{
					Objective:  "Fix bug",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox:    AgentTaskSandbox{VolumeSize: "not-a-quantity"},
				},
			},
			wantErrs:  1,
			wantField: "spec.sandbox.volumeSize",
		},
		{
			name: "poolRef rejects template-owned runtime, placement, emptyDir, and valueFrom",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pool-conflicts",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective:  "Fix bug",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox: AgentTaskSandbox{
						PoolRef:            "factory-sandbox-go",
						RuntimeClassName:   "gvisor",
						EphemeralWorkspace: true,
						Env: []corev1.EnvVar{{
							Name: "SECRET_ENV",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: "s"},
									Key:                  "k",
								},
							},
						}},
					},
				},
			},
			wantErrs: 2,
		},
		{
			name: "poolRef allows ephemeralWorkspace safety assertion",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pool-ephemeral-ok",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective:  "Run codemod in warm pool",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox: AgentTaskSandbox{
						PoolRef:            "factory-sandbox-go",
						EphemeralWorkspace: true,
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "poolRef rejects priorityClassName override",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pool-priority-conflict",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective:  "Run p0 task in warm pool",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox: AgentTaskSandbox{
						PoolRef:           "factory-sandbox-go",
						PriorityClassName: "sandbox-p0",
					},
				},
			},
			wantErrs: 1,
		},
		{
			name: "inline sandbox allows priorityClassName",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "inline-priority-ok",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective:  "Run p0 inline task",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox: AgentTaskSandbox{
						PriorityClassName: "sandbox-p0",
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "valid networkProfile, allowedEgressCIDRs, and secretEnv",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "netpol-secret-ok",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective:  "Run sandbox with hardened profile",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox: AgentTaskSandbox{
						NetworkProfile:     AgentTaskNetworkProfileEgressProxyOnly,
						AllowedEgressCIDRs: []string{"199.36.153.4/30"},
						SecretEnv:          map[string]string{"CONVERGE_EGRESS_TOKEN": "tok-1"},
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "invalid networkProfile, CIDR, and secretEnv key rejected",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "netpol-secret-bad",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective:  "Run sandbox with invalid fields",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox: AgentTaskSandbox{
						NetworkProfile:     AgentTaskNetworkProfile("open-internet"),
						AllowedEgressCIDRs: []string{"not-a-cidr"},
						SecretEnv:          map[string]string{"../escape": "bad"},
					},
				},
			},
			wantErrs: 3,
		},
		{
			name: "valid cacheVolumes and preview spec",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cache-preview-ok",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective: "Run cached verification with preview",
					Repository: AgentTaskRepository{
						PushMode:       AgentTaskPushModeNone,
						TarballURL:     "https://storage.example/base.tar.gz",
						UploadPatchURL: "https://storage.example/patch.diff",
					},
					Sandbox: AgentTaskSandbox{
						CacheVolumes: []AgentTaskCacheVolume{
							{
								Name:      "gomod-cache",
								ClaimName: "shared-gomod-pvc",
								MountPath: "/cache/gomod",
								SubPath:   "linux-amd64",
							},
						},
					},
					Preview: &AgentTaskPreviewSpec{
						Enabled: true,
						Service: "payments-api",
						Image:   "ghcr.io/example/payments:candidate",
						Port:    8080,
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "invalid cacheVolumes reserved mount and bad preview port rejected",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cache-preview-bad",
					Namespace: "factory-sandboxes",
				},
				Spec: AgentTaskSpec{
					Objective:  "Reject unsafe cache volume",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox: AgentTaskSandbox{
						CacheVolumes: []AgentTaskCacheVolume{
							{
								Name:      "workspace",
								ClaimName: "shared-pvc",
								MountPath: "/run/diverge/secrets",
								SubPath:   "../escape",
							},
						},
					},
					Preview: &AgentTaskPreviewSpec{
						Enabled: true,
						Port:    70000,
					},
				},
			},
			wantErrs: 4,
		},
		{
			name: "valid pushMode=none with secretRef omitting inline URLs",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{Name: "builder-secretref-ok", Namespace: "factory-sandboxes"},
				Spec: AgentTaskSpec{
					Objective:         "Run deterministic build",
					OrchestrationMode: AgentTaskOrchestrationModeExternal,
					Repository:        AgentTaskRepository{PushMode: AgentTaskPushModeNone},
					Sandbox: AgentTaskSandbox{
						SecretRef:                  "run-secret-1",
						ImagePullSecrets:           []corev1.LocalObjectReference{{Name: "harbor-pull"}},
						EgressProxyPorts:           []int32{8080, 443},
						PreviewNamespace:           "diverge-previews",
						ProvisioningTimeoutSeconds: 120,
						PodLabels:                  map[string]string{"example.com/run-id": "run-1"},
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "secretRef mutually exclusive with secretEnv",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{Name: "builder-secretref-conflict", Namespace: "factory-sandboxes"},
				Spec: AgentTaskSpec{
					Objective: "Run deterministic build",
					Repository: AgentTaskRepository{
						PushMode:       AgentTaskPushModeNone,
						TarballURL:     "https://storage.googleapis.com/b/t.tar.gz",
						UploadPatchURL: "https://storage.googleapis.com/b/p.diff",
					},
					Sandbox: AgentTaskSandbox{
						SecretRef: "run-secret-1",
						SecretEnv: map[string]string{"TOKEN": "val"},
					},
				},
			},
			wantErrs:  1,
			wantField: "mutually exclusive",
		},
		{
			name: "invalid secretRef, imagePullSecrets, egressProxyPorts, previewNamespace, provisioningTimeoutSeconds, and reserved podLabels",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{Name: "builder-invalid-hardening", Namespace: "factory-sandboxes"},
				Spec: AgentTaskSpec{
					Objective:  "Fix bug",
					Repository: AgentTaskRepository{URL: "https://github.com/org/repo"},
					Sandbox: AgentTaskSandbox{
						SecretRef:                  "INVALID_SECRET",
						ImagePullSecrets:           []corev1.LocalObjectReference{{Name: ""}},
						EgressProxyPorts:           []int32{0, 70000},
						PreviewNamespace:           "INVALID_NS",
						ProvisioningTimeoutSeconds: -5,
						PodLabels:                  map[string]string{"divergedev.com/agent-task": "hijack"},
					},
				},
			},
			wantErrs:  7,
			wantField: "spec.sandbox",
		},
		{
			name: "poolRef rejects secretRef and imagePullSecrets",
			task: &AgentTask{
				ObjectMeta: metav1.ObjectMeta{Name: "pool-rejects-secretref", Namespace: "factory-sandboxes"},
				Spec: AgentTaskSpec{
					Objective: "Fix bug",
					Repository: AgentTaskRepository{
						PushMode:       AgentTaskPushModeNone,
						TarballURL:     "https://storage.googleapis.com/b/t.tar.gz",
						UploadPatchURL: "https://storage.googleapis.com/b/p.diff",
					},
					Sandbox: AgentTaskSandbox{
						PoolRef:          "warm-go",
						SecretRef:        "run-secret-1",
						ImagePullSecrets: []corev1.LocalObjectReference{{Name: "pull-sec"}},
					},
				},
			},
			wantErrs:  2,
			wantField: "SandboxTemplate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := ValidateAgentTask(tt.task)
			if len(errs) != tt.wantErrs {
				t.Errorf("got %d errors, want %d:\n%v", len(errs), tt.wantErrs, errs)
				return
			}
			if tt.wantField != "" && len(errs) > 0 {
				found := false
				for _, e := range errs {
					if contains(e.Field, tt.wantField) || contains(e.Detail, tt.wantField) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected error mentioning %q, got: %v", tt.wantField, errs)
				}
			}
		})
	}
}

func TestAgentTaskValidatorLifecycle(t *testing.T) {
	v := &agentTaskValidator{}
	ctx := context.Background()

	validTask := &AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-1",
			Namespace: "default",
		},
		Spec: AgentTaskSpec{
			Objective: "Fix bug",
			Repository: AgentTaskRepository{
				URL: "https://github.com/org/repo",
			},
		},
	}

	if _, err := v.ValidateCreate(ctx, validTask); err != nil {
		t.Errorf("ValidateCreate on valid task returned error: %v", err)
	}

	invalidTask := &AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-1",
			Namespace: "istio-system",
		},
		Spec: AgentTaskSpec{},
	}

	if _, err := v.ValidateCreate(ctx, invalidTask); err == nil {
		t.Error("ValidateCreate on invalid task expected error, got nil")
	}

	if _, err := v.ValidateUpdate(ctx, validTask, invalidTask); err == nil {
		t.Error("ValidateUpdate to invalid task expected error, got nil")
	}

	if _, err := v.ValidateUpdate(ctx, validTask, validTask); err != nil {
		t.Errorf("ValidateUpdate to valid task returned error: %v", err)
	}

	externalTask := validTask.DeepCopy()
	externalTask.Spec.OrchestrationMode = AgentTaskOrchestrationModeExternal
	if _, err := v.ValidateUpdate(ctx, validTask, externalTask); err == nil {
		t.Error("ValidateUpdate changing orchestrationMode expected error, got nil")
	}

	internalExplicitTask := validTask.DeepCopy()
	internalExplicitTask.Spec.OrchestrationMode = AgentTaskOrchestrationModeInternal
	if _, err := v.ValidateUpdate(ctx, validTask, internalExplicitTask); err != nil {
		t.Errorf("ValidateUpdate from empty to explicit internal returned error: %v", err)
	}

	if _, err := v.ValidateDelete(ctx, invalidTask); err != nil {
		t.Errorf("ValidateDelete returned error: %v", err)
	}

	now := metav1.Now()
	deletingInvalidTask := invalidTask.DeepCopy()
	deletingInvalidTask.DeletionTimestamp = &now
	if _, err := v.ValidateUpdate(ctx, invalidTask, deletingInvalidTask); err != nil {
		t.Errorf("ValidateUpdate on deleting task returned error: %v", err)
	}
}

func TestValidateAgentTask_InterruptAndCheckpointURL(t *testing.T) {
	v := &agentTaskValidator{}
	ctx := context.Background()

	baseNoPush := func() *AgentTask {
		return &AgentTask{
			ObjectMeta: metav1.ObjectMeta{Name: "chk-task", Namespace: "default"},
			Spec: AgentTaskSpec{
				Objective:         "Implement feature",
				OrchestrationMode: AgentTaskOrchestrationModeExternal,
				Repository: AgentTaskRepository{
					PushMode:            AgentTaskPushModeNone,
					TarballURL:          "https://storage.example/base.tar.gz",
					UploadPatchURL:      "https://storage.example/patch.diff",
					UploadCheckpointURL: "https://storage.example/wip.patch",
				},
			},
		}
	}

	t.Run("valid pushMode none with uploadCheckpointURL and mutable interrupt", func(t *testing.T) {
		oldTask := baseNoPush()
		if _, err := v.ValidateCreate(ctx, oldTask); err != nil {
			t.Fatalf("unexpected create error: %v", err)
		}
		for _, mode := range []AgentTaskInterruptMode{AgentTaskInterruptNone, AgentTaskInterruptCheckpoint, AgentTaskInterruptTerminate} {
			next := oldTask.DeepCopy()
			next.Spec.Interrupt = mode
			if _, err := v.ValidateUpdate(ctx, oldTask, next); err != nil {
				t.Fatalf("unexpected update error for mode=%q: %v", mode, err)
			}
		}
	})

	t.Run("invalid interrupt mode rejected", func(t *testing.T) {
		task := baseNoPush()
		task.Spec.Interrupt = AgentTaskInterruptMode("pause-now")
		if errs := ValidateAgentTask(task); len(errs) == 0 {
			t.Fatal("expected error for invalid spec.interrupt")
		}
	})

	t.Run("invalid non-https uploadCheckpointURL rejected", func(t *testing.T) {
		task := baseNoPush()
		task.Spec.Repository.UploadCheckpointURL = "http://insecure.example/wip.patch"
		if errs := ValidateAgentTask(task); len(errs) == 0 {
			t.Fatal("expected error for http:// uploadCheckpointURL")
		}
	})

	t.Run("uploadCheckpointURL forbidden when pushMode is git", func(t *testing.T) {
		task := &AgentTask{
			ObjectMeta: metav1.ObjectMeta{Name: "git-chk", Namespace: "default"},
			Spec: AgentTaskSpec{
				Objective: "Fix bug",
				Repository: AgentTaskRepository{
					URL:                 "https://github.com/org/repo",
					PushMode:            AgentTaskPushModeGit,
					UploadCheckpointURL: "https://storage.example/wip.patch",
				},
			},
		}
		if errs := ValidateAgentTask(task); len(errs) == 0 {
			t.Fatal("expected error when uploadCheckpointURL is set with pushMode=git")
		}
	})
}
