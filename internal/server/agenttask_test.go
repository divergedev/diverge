package server

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	pb "github.com/divergedev/diverge/api/gen/diverge/v1alpha1"
	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/server/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	coretesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func buildTaskTestSetupWithAuditBuffer() (*runtime.Scheme, *AgentTaskService, *bytes.Buffer) {
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	k8s := fakek8s.NewSimpleClientset()
	k8s.PrependReactor("create", "subjectaccessreviews", func(action coretesting.Action) (handled bool, ret runtime.Object, err error) {
		sar := action.(coretesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		sar.Status.Allowed = true
		return true, sar, nil
	})

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	audit := NewAuditLogger(logger)

	svc := NewAgentTaskService(c, k8s, nil, nil, logger, audit)
	return scheme, svc, &buf
}

func buildTaskTestSetup() (*runtime.Scheme, *AgentTaskService) {
	scheme, svc, _ := buildTaskTestSetupWithAuditBuffer()
	return scheme, svc
}

func TestAgentTaskServiceCRUD(t *testing.T) {
	ctx := context.Background()
	ctx = auth.ContextWithUserInfo(ctx, &auth.UserInfo{Username: "test-user"})
	_, svc, auditBuf := buildTaskTestSetupWithAuditBuffer()

	// 1. CreateTask
	createReq := connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "task-auth-fix",
		Spec: &pb.AgentTaskSpec{
			Objective:    "Fix auth race condition",
			BudgetUsd:    "5.00",
			BudgetTokens: 50000,
			Capabilities: []string{"gemini-2.5-pro"},
			Repository: &pb.AgentTaskRepository{
				Url:        "https://github.com/divergedev/diverge",
				BaseBranch: "main",
			},
			Sandbox: &pb.AgentTaskSandbox{
				Provider: "agent-sandbox",
			},
		},
	})

	createRes, err := svc.CreateTask(ctx, createReq)
	require.NoError(t, err)
	require.NotNil(t, createRes.Msg.Task)
	assert.Equal(t, "task-auth-fix", createRes.Msg.Task.Name)
	assert.Equal(t, "Fix auth race condition", createRes.Msg.Task.Spec.Objective)
	assert.Contains(t, auditBuf.String(), "event=resource.created")

	// 2. Duplicate CreateTask fails
	_, err = svc.CreateTask(ctx, createReq)
	assert.Error(t, err)
	var connectErr *connect.Error
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodeAlreadyExists, connectErr.Code())
	}

	// 3. GetTask
	getRes, err := svc.GetTask(ctx, connect.NewRequest(&pb.GetTaskRequest{
		Namespace: "default",
		Name:      "task-auth-fix",
	}))
	require.NoError(t, err)
	assert.Equal(t, "task-auth-fix", getRes.Msg.Task.Name)

	// 4. ListTasks
	listRes, err := svc.ListTasks(ctx, connect.NewRequest(&pb.ListTasksRequest{
		Namespace: "default",
	}))
	require.NoError(t, err)
	assert.Len(t, listRes.Msg.Tasks, 1)

	// 5. GuideTask
	guideRes, err := svc.GuideTask(ctx, connect.NewRequest(&pb.GuideTaskRequest{
		Namespace: "default",
		Name:      "task-auth-fix",
		Message:   "Use sync.Map for caching",
	}))
	require.NoError(t, err)
	assert.True(t, guideRes.Msg.Accepted)
	assert.Contains(t, auditBuf.String(), "event=resource.guided")

	// 6. PauseTask
	pauseRes, err := svc.PauseTask(ctx, connect.NewRequest(&pb.PauseTaskRequest{
		Namespace: "default",
		Name:      "task-auth-fix",
	}))
	require.NoError(t, err)
	assert.True(t, pauseRes.Msg.Task.Spec.Suspended)
	assert.Contains(t, auditBuf.String(), "event=resource.paused")

	// 7. ResumeTask with budget bump (additive)
	resumeRes, err := svc.ResumeTask(ctx, connect.NewRequest(&pb.ResumeTaskRequest{
		Namespace:        "default",
		Name:             "task-auth-fix",
		BudgetUsdBump:    "10.00",
		BudgetTokensBump: 100000,
	}))
	require.NoError(t, err)
	assert.False(t, resumeRes.Msg.Task.Spec.Suspended)
	assert.Equal(t, "15.00", resumeRes.Msg.Task.Spec.BudgetUsd)
	assert.Equal(t, int64(150000), resumeRes.Msg.Task.Spec.BudgetTokens)
	assert.Contains(t, auditBuf.String(), "event=resource.resumed")

	// 8. DeleteTask
	_, err = svc.DeleteTask(ctx, connect.NewRequest(&pb.DeleteTaskRequest{
		Namespace: "default",
		Name:      "task-auth-fix",
	}))
	require.NoError(t, err)
	assert.Contains(t, auditBuf.String(), "event=resource.deleted")

	// 9. Get after delete returns CodeNotFound
	_, err = svc.GetTask(ctx, connect.NewRequest(&pb.GetTaskRequest{
		Namespace: "default",
		Name:      "task-auth-fix",
	}))
	assert.Error(t, err)
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodeNotFound, connectErr.Code())
	}
}

func TestAgentTaskServiceValidation(t *testing.T) {
	ctx := context.Background()
	ctx = auth.ContextWithUserInfo(ctx, &auth.UserInfo{Username: "test-user"})
	_, svc := buildTaskTestSetup()

	// Missing name
	_, err := svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "",
	}))
	assert.Error(t, err)

	// Invalid DNS label name
	_, err = svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "Invalid_Uppercase_Name",
	}))
	assert.Error(t, err)

	// Missing Spec
	_, err = svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "task-no-spec",
		Spec:      nil,
	}))
	assert.Error(t, err)

	// Missing Objective
	_, err = svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "task-no-objective",
		Spec: &pb.AgentTaskSpec{
			Objective: "",
			Repository: &pb.AgentTaskRepository{
				Url: "https://github.com/org/repo",
			},
		},
	}))
	assert.Error(t, err)

	// Missing Repository URL
	_, err = svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "task-no-repo",
		Spec: &pb.AgentTaskSpec{
			Objective: "Some task",
			Repository: &pb.AgentTaskRepository{
				Url: "",
			},
		},
	}))
	assert.Error(t, err)

	// Invalid negative budget_usd
	_, err = svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "task-bad-budget",
		Spec: &pb.AgentTaskSpec{
			Objective: "Some task",
			BudgetUsd: "-5.00",
			Repository: &pb.AgentTaskRepository{
				Url: "https://github.com/org/repo",
			},
		},
	}))
	assert.Error(t, err)
}

func TestAgentTaskServiceListAllNamespacesAndBudgetValidation(t *testing.T) {
	ctx := context.Background()
	ctx = auth.ContextWithUserInfo(ctx, &auth.UserInfo{Username: "test-user"})
	_, svc := buildTaskTestSetup()

	for _, tc := range []struct {
		ns   string
		name string
	}{
		{ns: "default", name: "task-default"},
		{ns: "staging", name: "task-staging"},
	} {
		_, err := svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
			Namespace: tc.ns,
			Name:      tc.name,
			Spec: &pb.AgentTaskSpec{
				Objective: "Cross-namespace test",
				BudgetUsd: "10.00",
				Repository: &pb.AgentTaskRepository{
					Url: "https://github.com/divergedev/diverge",
				},
			},
		}))
		require.NoError(t, err)
	}

	// Empty namespace lists tasks across all namespaces (used by Web UI /tasks page)
	allRes, err := svc.ListTasks(ctx, connect.NewRequest(&pb.ListTasksRequest{
		Namespace:  "",
		Pagination: &pb.PaginationRequest{PageSize: 50},
	}))
	require.NoError(t, err)
	assert.Len(t, allRes.Msg.Tasks, 2)
	assert.NotNil(t, allRes.Msg.Pagination)

	// Specific namespace filters to only that namespace
	stagingRes, err := svc.ListTasks(ctx, connect.NewRequest(&pb.ListTasksRequest{
		Namespace: "staging",
	}))
	require.NoError(t, err)
	require.Len(t, stagingRes.Msg.Tasks, 1)
	assert.Equal(t, "task-staging", stagingRes.Msg.Tasks[0].Name)

	// ResumeTask rejects negative or non-numeric budgetUsdBump
	for _, badBump := range []string{"-10.00", "0", "not-a-number"} {
		_, err = svc.ResumeTask(ctx, connect.NewRequest(&pb.ResumeTaskRequest{
			Namespace:     "default",
			Name:          "task-default",
			BudgetUsdBump: badBump,
		}))
		require.Error(t, err, "expected error for budgetUsdBump=%q", badBump)
		var connectErr *connect.Error
		if assert.ErrorAs(t, err, &connectErr) {
			assert.Equal(t, connect.CodeInvalidArgument, connectErr.Code())
		}
	}
}

func TestAgentTaskMacaroonCapabilityAuthorization(t *testing.T) {
	_, svc := buildTaskTestSetup()

	// Seed task-1 and task-2 in "default" and task-1 in "other-ns" as a normal user
	adminCtx := auth.ContextWithUserInfo(context.Background(), &auth.UserInfo{Username: "admin"})
	for _, tc := range []struct {
		ns   string
		name string
	}{
		{ns: "default", name: "task-1"},
		{ns: "default", name: "task-2"},
		{ns: "other-ns", name: "task-1"},
	} {
		_, err := svc.CreateTask(adminCtx, connect.NewRequest(&pb.CreateTaskRequest{
			Namespace: tc.ns,
			Name:      tc.name,
			Spec: &pb.AgentTaskSpec{
				Objective: "Test macaroon authz",
				Repository: &pb.AgentTaskRepository{
					Url: "https://github.com/divergedev/diverge",
				},
			},
		}))
		require.NoError(t, err)
	}

	// Macaroon user bound to "default" / "task-1"
	macaroonCtx := auth.ContextWithUserInfo(context.Background(), &auth.UserInfo{
		Username: "system:agenttask:default:task-1",
		Groups:   []string{"system:authenticated", "diverge:agenttasks"},
		Extra: map[string]authorizationv1.ExtraValue{
			auth.ExtraKeyAuthType:     {"macaroon"},
			auth.ExtraKeyTaskID:       {"task-1"},
			auth.ExtraKeyNamespace:    {"default"},
			auth.ExtraKeyAllowedTools: {"diverge_*"},
		},
	})

	// 1. GetTask on its own task ("task-1") in bound namespace ("default") succeeds
	getRes, err := svc.GetTask(macaroonCtx, connect.NewRequest(&pb.GetTaskRequest{
		Namespace: "default",
		Name:      "task-1",
	}))
	require.NoError(t, err)
	assert.Equal(t, "task-1", getRes.Msg.Task.Name)

	// 2. GetTask on a different task ("task-2") in the SAME namespace is denied
	_, err = svc.GetTask(macaroonCtx, connect.NewRequest(&pb.GetTaskRequest{
		Namespace: "default",
		Name:      "task-2",
	}))
	require.Error(t, err)
	var connectErr *connect.Error
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodePermissionDenied, connectErr.Code())
	}

	// 3. GetTask in different namespace ("other-ns") is denied
	_, err = svc.GetTask(macaroonCtx, connect.NewRequest(&pb.GetTaskRequest{
		Namespace: "other-ns",
		Name:      "task-1",
	}))
	require.Error(t, err)
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodePermissionDenied, connectErr.Code())
	}

	// 4. ListTasks and lifecycle/budget mutations (ResumeTask, DeleteTask) are denied even with diverge_* glob
	_, err = svc.ListTasks(macaroonCtx, connect.NewRequest(&pb.ListTasksRequest{
		Namespace: "default",
	}))
	require.Error(t, err)
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodePermissionDenied, connectErr.Code())
	}

	_, err = svc.ResumeTask(macaroonCtx, connect.NewRequest(&pb.ResumeTaskRequest{
		Namespace:     "default",
		Name:          "task-1",
		BudgetUsdBump: "100.00",
	}))
	require.Error(t, err)
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodePermissionDenied, connectErr.Code())
	}

	_, err = svc.DeleteTask(macaroonCtx, connect.NewRequest(&pb.DeleteTaskRequest{
		Namespace: "default",
		Name:      "task-1",
	}))
	require.Error(t, err)
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodePermissionDenied, connectErr.Code())
	}

	// 5. Macaroon attenuated strictly to diverge_retry_hook authorizes RetryHook without authorizing CreateEnvironment
	retryOnlyCtx := auth.ContextWithUserInfo(context.Background(), &auth.UserInfo{
		Username: "system:agenttask:default:task-1",
		Groups:   []string{"system:authenticated", "diverge:agenttasks"},
		Extra: map[string]authorizationv1.ExtraValue{
			auth.ExtraKeyAuthType:     {"macaroon"},
			auth.ExtraKeyTaskID:       {"task-1"},
			auth.ExtraKeyNamespace:    {"default"},
			auth.ExtraKeyAllowedTools: {"diverge_retry_hook"},
		},
	})
	require.NoError(t, AuthorizeRetryHook(retryOnlyCtx, svc.k8sClient, svc.auditLogger, "default"))
	err = AuthorizeAction(retryOnlyCtx, svc.k8sClient, svc.auditLogger, "create", "default", "environments")
	require.Error(t, err)
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodePermissionDenied, connectErr.Code())
	}
}

func TestAgentTaskService_ResumeClearsFailureMessageAndSupportsPlusPrefix(t *testing.T) {
	ctx := auth.ContextWithUserInfo(context.Background(), &auth.UserInfo{Username: "test-user"})
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()
	k8s := fakek8s.NewSimpleClientset()
	k8s.PrependReactor("create", "subjectaccessreviews", func(action coretesting.Action) (handled bool, ret runtime.Object, err error) {
		sar := action.(coretesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		sar.Status.Allowed = true
		return true, sar, nil
	})
	svc := NewAgentTaskService(c, k8s, nil, nil, nil, nil)

	_, err := svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "task-resume-clear",
		Spec: &pb.AgentTaskSpec{
			Objective: "Fix checkout",
			BudgetUsd: "5.00",
			Suspended: true,
			Repository: &pb.AgentTaskRepository{
				Url: "https://github.com/divergedev/diverge",
			},
		},
	}))
	require.NoError(t, err)

	// Simulate controller setting Paused phase and a budget failure message in status
	task := &v1alpha1.AgentTask{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "task-resume-clear"}, task))
	task.Status.Phase = v1alpha1.AgentTaskPhasePaused
	task.Status.Message = "Budget of $5.00 USD reached (spent $5.00)"
	require.NoError(t, c.Status().Update(ctx, task))

	// ResumeTask with "+$2.50" bump increments budget to "7.50" and clears status.message
	res, err := svc.ResumeTask(ctx, connect.NewRequest(&pb.ResumeTaskRequest{
		Namespace:     "default",
		Name:          "task-resume-clear",
		BudgetUsdBump: "+$2.50",
	}))
	require.NoError(t, err)
	assert.False(t, res.Msg.Task.Spec.Suspended)
	assert.Equal(t, "7.50", res.Msg.Task.Spec.BudgetUsd)
	assert.Empty(t, res.Msg.Task.Status.Message)
}

func TestGuideTask_RejectsCheckpointed(t *testing.T) {
	ctx := auth.ContextWithUserInfo(context.Background(), &auth.UserInfo{Username: "test-user"})
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.AgentTask{}).
		Build()
	k8s := fakek8s.NewSimpleClientset()
	k8s.PrependReactor("create", "subjectaccessreviews", func(action coretesting.Action) (handled bool, ret runtime.Object, err error) {
		sar := action.(coretesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		sar.Status.Allowed = true
		return true, sar, nil
	})
	svc := NewAgentTaskService(c, k8s, nil, nil, nil, nil)

	_, err := svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
		Namespace: "default",
		Name:      "task-chk-phase",
		Spec: &pb.AgentTaskSpec{
			Objective: "Checkpointed guide guard",
			Repository: &pb.AgentTaskRepository{
				Url: "https://github.com/divergedev/diverge",
			},
		},
	}))
	require.NoError(t, err)

	task := &v1alpha1.AgentTask{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "task-chk-phase"}, task))
	task.Status.Phase = v1alpha1.AgentTaskPhaseCheckpointed
	require.NoError(t, c.Status().Update(ctx, task))

	_, err = svc.GuideTask(ctx, connect.NewRequest(&pb.GuideTaskRequest{
		Namespace: "default",
		Name:      "task-chk-phase",
		Message:   "should be rejected",
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

func TestAgentTaskServiceDLPGate(t *testing.T) {
	ctx := auth.ContextWithUserInfo(context.Background(), &auth.UserInfo{Username: "test-user"})
	_, svc := buildTaskTestSetup()

	t.Run("CreateTask rejects PHI in objective without echoing raw value", func(t *testing.T) {
		secret := "123-45-6789"
		_, err := svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
			Namespace: "default",
			Name:      "task-dlp-create",
			Spec: &pb.AgentTaskSpec{
				Objective: "Fix lookup for patient SSN " + secret,
				Repository: &pb.AgentTaskRepository{
					Url: "https://github.com/divergedev/diverge",
				},
			},
		}))
		require.Error(t, err)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		assert.Contains(t, err.Error(), "phi_ssn_pattern")
		assert.NotContains(t, err.Error(), secret)
	})

	t.Run("CreateTask rejects private key in repository URL", func(t *testing.T) {
		_, err := svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
			Namespace: "default",
			Name:      "task-dlp-url",
			Spec: &pb.AgentTaskSpec{
				Objective: "Clean objective",
				Repository: &pb.AgentTaskRepository{
					Url: "https://github.com/org/repo?k=" + "glpat-" + "synthetic12345",
				},
			},
		}))
		require.Error(t, err)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		assert.Contains(t, err.Error(), "secret_token_pattern")
	})

	t.Run("GuideTask rejects HL7/FHIR/MRN without echoing raw value", func(t *testing.T) {
		_, err := svc.CreateTask(ctx, connect.NewRequest(&pb.CreateTaskRequest{
			Namespace: "default",
			Name:      "task-dlp-guide",
			Spec: &pb.AgentTaskSpec{
				Objective: "Refactor retry backoff",
				Repository: &pb.AgentTaskRepository{
					Url: "https://github.com/divergedev/diverge",
				},
			},
		}))
		require.NoError(t, err)

		for _, tc := range []struct {
			name   string
			msg    string
			marker string
			code   string
		}{
			{"hl7_pid", "debug PID|1||99887766^^^HOSP^MR||DOE^JANE", "DOE^JANE", "phi_hl7_pid"},
			{"hl7_obx", "OBX|1|NM|718-7^Hemoglobin||13.5|g/dL", "Hemoglobin", "phi_hl7_segment"},
			{"mrn", "check MRN: A12345678", "A12345678", "phi_mrn_pattern"},
			{"fhir_patient", `payload {"resourceType":"Patient","id":"p-99"}`, "p-99", "phi_fhir_resource"},
			{"private_key", "-----BEGIN RSA PRIVATE KEY-----\nMIIE", "MIIE", "private_key_material"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, gErr := svc.GuideTask(ctx, connect.NewRequest(&pb.GuideTaskRequest{
					Namespace: "default",
					Name:      "task-dlp-guide",
					Message:   tc.msg,
				}))
				require.Error(t, gErr)
				assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(gErr))
				assert.Contains(t, gErr.Error(), tc.code)
				assert.NotContains(t, gErr.Error(), tc.marker)
			})
		}

		// Clean engineering guidance still succeeds.
		res, err := svc.GuideTask(ctx, connect.NewRequest(&pb.GuideTaskRequest{
			Namespace: "default",
			Name:      "task-dlp-guide",
			Message:   "Add exponential backoff capped at 30 seconds and keep unit tests green.",
		}))
		require.NoError(t, err)
		assert.True(t, res.Msg.Accepted)
	})
}
