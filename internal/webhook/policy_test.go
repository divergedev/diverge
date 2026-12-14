package webhook

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/divergedev/diverge/api/v1alpha1"
)

func TestParseMRWebhookMode(t *testing.T) {
	m, err := ParseMRWebhookMode("")
	require.NoError(t, err)
	assert.Equal(t, MRModeAuto, m)

	for _, valid := range []string{"auto", "NON-DRAFT", "opt-in"} {
		_, err := ParseMRWebhookMode(valid)
		require.NoError(t, err)
	}

	_, err = ParseMRWebhookMode("unknown")
	require.Error(t, err)
}

func TestWebhookAdmissionPolicy_EvaluateMR(t *testing.T) {
	tests := []struct {
		name       string
		policy     WebhookAdmissionPolicy
		meta       MRMetadata
		wantAllow  bool
		wantReason string
	}{
		{
			name:       "default auto mode allows creation",
			policy:     WebhookAdmissionPolicy{},
			meta:       MRMetadata{Branch: "feat/x", Draft: true},
			wantAllow:  true,
			wantReason: "allowed",
		},
		{
			name:       "non-draft rejects draft flag",
			policy:     WebhookAdmissionPolicy{MRMode: MRModeNonDraft},
			meta:       MRMetadata{Branch: "feat/x", Draft: true},
			wantAllow:  false,
			wantReason: "draft_mr",
		},
		{
			name:       "non-draft rejects Draft title prefix",
			policy:     WebhookAdmissionPolicy{MRMode: MRModeNonDraft},
			meta:       MRMetadata{Branch: "feat/x", Title: "Draft: fix bug"},
			wantAllow:  false,
			wantReason: "draft_mr",
		},
		{
			name:       "opt-in denies without required label",
			policy:     WebhookAdmissionPolicy{MRMode: MRModeOptIn, RequireLabel: "diverge:preview"},
			meta:       MRMetadata{Branch: "feat/x", Labels: []string{"other"}},
			wantAllow:  false,
			wantReason: "opt_in_required",
		},
		{
			name:       "opt-in allows with required label (case-insensitive)",
			policy:     WebhookAdmissionPolicy{MRMode: MRModeOptIn, RequireLabel: "diverge:preview"},
			meta:       MRMetadata{Branch: "feat/x", Labels: []string{"Diverge:Preview"}},
			wantAllow:  true,
			wantReason: "allowed",
		},
		{
			name:       "opt-in + ignore drafts denies draft even with label",
			policy:     WebhookAdmissionPolicy{MRMode: MRModeOptIn, RequireLabel: "diverge:preview", IgnoreDrafts: true},
			meta:       MRMetadata{Branch: "feat/x", Draft: true, Labels: []string{"diverge:preview"}},
			wantAllow:  false,
			wantReason: "draft_mr",
		},
		{
			name:       "blocked user rejected",
			policy:     WebhookAdmissionPolicy{BlockedMRUsers: []string{"999", "converge-bot"}},
			meta:       MRMetadata{Branch: "feat/x", UserID: "999"},
			wantAllow:  false,
			wantReason: "blocked_user",
		},
		{
			name:       "allowed users rejects unlisted user",
			policy:     WebhookAdmissionPolicy{AllowedMRUsers: []string{"10688700"}},
			meta:       MRMetadata{Branch: "feat/x", UserID: "42"},
			wantAllow:  false,
			wantReason: "user_not_allowed",
		},
		{
			name:       "ignore branch prefix rejects converge/",
			policy:     WebhookAdmissionPolicy{IgnoreBranchPrefixes: []string{"converge/", "renovate/"}},
			meta:       MRMetadata{Branch: "converge/run-123"},
			wantAllow:  false,
			wantReason: "ignored_branch_prefix",
		},
		{
			name:       "existing environment always syncs even in opt-in mode",
			policy:     WebhookAdmissionPolicy{MRMode: MRModeOptIn, RequireLabel: "diverge:preview", BlockedMRUsers: []string{"999"}},
			meta:       MRMetadata{Branch: "converge/run-123", UserID: "999", Exists: true},
			wantAllow:  true,
			wantReason: "existing_environment",
		},
		{
			name:       "auto mode still enforces nonblank RequireLabel",
			policy:     WebhookAdmissionPolicy{MRMode: MRModeAuto, RequireLabel: "diverge:preview"},
			meta:       MRMetadata{Branch: "feat/x", Labels: []string{"other"}},
			wantAllow:  false,
			wantReason: "required_label_missing",
		},
		{
			name:       "non-draft mode allows when RequireLabel matches and non-draft",
			policy:     WebhookAdmissionPolicy{MRMode: MRModeNonDraft, RequireLabel: "diverge:preview"},
			meta:       MRMetadata{Branch: "feat/x", Labels: []string{"diverge:preview"}},
			wantAllow:  true,
			wantReason: "allowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allow, reason := tt.policy.EvaluateMR(tt.meta)
			assert.Equal(t, tt.wantAllow, allow)
			assert.Equal(t, tt.wantReason, reason)
		})
	}
}

func TestApplyDefaultLifecycle(t *testing.T) {
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "mr-1", Namespace: "default"}}
	ApplyDefaultLifecycle(env, 48*time.Hour, 1*time.Hour, "webhook", "mr")

	assert.Equal(t, "webhook", env.Labels[LabelCreatedBy])
	assert.Equal(t, "mr", env.Labels[LabelSourceType])
	require.NotNil(t, env.Spec.Lifecycle.TTL)
	assert.Equal(t, 48*time.Hour, env.Spec.Lifecycle.TTL.Duration)
	assert.Equal(t, "1h0m0s", env.Annotations[annotationHibernateAfter])

	// Existing explicit TTL and hibernate-after are preserved
	explicit := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "mr-2",
			Namespace:   "default",
			Annotations: map[string]string{annotationHibernateAfter: "15m"},
		},
		Spec: v1alpha1.EnvironmentSpec{
			Lifecycle: v1alpha1.EnvironmentLifecycle{
				TTL: &metav1.Duration{Duration: 6 * time.Hour},
			},
		},
	}
	ApplyDefaultLifecycle(explicit, 48*time.Hour, 1*time.Hour, "slash-command", "mr")
	assert.Equal(t, 6*time.Hour, explicit.Spec.Lifecycle.TTL.Duration)
	assert.Equal(t, "15m", explicit.Annotations[annotationHibernateAfter])
	assert.Equal(t, "slash-command", explicit.Labels[LabelCreatedBy])
}

func TestExecutePreviewCommand_AnchorsTTLOnExistingEnvWithoutTTL(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	oldCreated := metav1.NewTime(time.Now().Add(-72 * time.Hour))
	existing := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              previewEnvName("mr", "team/repo", 77),
			Namespace:         "default",
			CreationTimestamp: oldCreated,
		},
		Spec: v1alpha1.EnvironmentSpec{
			Source: v1alpha1.EnvironmentSource{Provider: "gitlab", Project: "team/repo", MR: 77, Branch: "feat/old"},
		},
		Status: v1alpha1.EnvironmentStatus{CreatedAt: &oldCreated},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	ctx := WithDefaultLifecycle(context.Background(), 24*time.Hour, 0)
	_, err := executePreviewCommand(ctx, c, "default", "https://gitlab.example.com/team/repo", "feat/old", 77)
	require.NoError(t, err)

	var updated v1alpha1.Environment
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: existing.Name, Namespace: "default"}, &updated))
	require.NotNil(t, updated.Spec.Lifecycle.TTL)
	assert.Equal(t, 24*time.Hour, updated.Spec.Lifecycle.TTL.Duration)
	renewedRaw := updated.Annotations["divergedev.com/ttl-renewed-at"]
	require.NotEmpty(t, renewedRaw)
	parsed, err := time.Parse(time.RFC3339, renewedRaw)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().UTC(), parsed, 30*time.Second)
}
