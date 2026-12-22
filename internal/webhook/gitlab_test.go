package webhook

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGitLabWebhookTokenValidation(t *testing.T) {
	fakeK8s := newTestClient()

	config := WebhookConfig{SecretToken: "secret-token"}
	handler := &GitLabWebhookHandler{Client: fakeK8s, Config: config, DefaultNS: "default"}

	tests := []struct {
		name       string
		token      string
		body       string
		statusCode int
	}{
		{
			name:       "valid token",
			token:      "secret-token",
			body:       `{"object_kind": "merge_request", "object_attributes": {"iid": 1, "action": "open", "source_branch": "feat/test", "last_commit": {"id": "abc123def456"}}, "project": {"path_with_namespace": "team/repo"}}`,
			statusCode: http.StatusOK,
		},
		{
			name:       "invalid token",
			token:      "wrong-token",
			body:       `{}`,
			statusCode: http.StatusUnauthorized,
		},
		{
			name:       "missing token",
			token:      "",
			body:       `{}`,
			statusCode: http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(tt.body))
			if err != nil {
				t.Fatalf("Failed to create request: %v", err)
			}
			req.Header.Set("X-Gitlab-Token", tt.token)

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if rr.Code != tt.statusCode {
				t.Errorf("Expected status %d, got %d", tt.statusCode, rr.Code)
			}
		})
	}
}

func TestGitLabWebhookEmptySecretTokenRejected(t *testing.T) {
	fakeK8s := newTestClient()
	body := `{"object_kind": "merge_request", "object_attributes": {"iid": 1, "action": "open", "source_branch": "feat/test", "last_commit": {"id": "abc123def456"}}, "project": {"path_with_namespace": "team/repo"}}`

	for _, secret := range []string{"", "   "} {
		handler := &GitLabWebhookHandler{
			Client:    fakeK8s,
			Config:    WebhookConfig{SecretToken: secret},
			DefaultNS: "default",
		}
		req, err := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
		if err != nil {
			t.Fatalf("Failed to create request: %v", err)
		}
		req.Header.Set("X-Gitlab-Token", secret)

		if ValidateGitLabWebhookToken(req, secret) {
			t.Errorf("ValidateGitLabWebhookToken should return false for empty/whitespace secret %q", secret)
		}

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Errorf("secret=%q: expected status %d, got %d", secret, http.StatusUnauthorized, rr.Code)
		}
	}
}

func TestGitLabWebhookMalformedJSON(t *testing.T) {
	config := WebhookConfig{SecretToken: "secret"}
	handler := &GitLabWebhookHandler{Config: config}

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{bad json`))
	req.Header.Set("X-Gitlab-Token", "secret")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("Expected status 400 for malformed json, got %d", rr.Code)
	}
}

func TestGitLabWebhookUnsupportedEvent(t *testing.T) {
	config := WebhookConfig{SecretToken: "secret"}
	handler := &GitLabWebhookHandler{Config: config}

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"object_kind": "push"}`))
	req.Header.Set("X-Gitlab-Token", "secret")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("Expected status 200 for unsupported event, got %d", rr.Code)
	}
}

func TestGitLabWebhookCreatesEnvironment(t *testing.T) {
	fakeK8s := newTestClient()

	config := WebhookConfig{SecretToken: "secret"}
	handler := &GitLabWebhookHandler{
		Client:    fakeK8s,
		Config:    config,
		DefaultNS: "preview",
	}

	body := `{
		"object_kind": "merge_request",
		"object_attributes": {
			"iid": 42,
			"action": "open",
			"source_branch": "feat/new-payments",
			"last_commit": {"id": "abc123def456789"}
		},
		"project": {"path_with_namespace": "team/payments-api"}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", rr.Code)
	}

	// Verify CR contents
	env := &divergeiov1alpha1.Environment{}
	err := fakeK8s.Get(context.Background(), client.ObjectKey{Name: "mr-0d7c4cc4-42", Namespace: "preview"}, env)
	if err != nil {
		t.Fatalf("Expected Environment CR to be created, got %v", err)
	}
	if env.Spec.Source.Provider != "gitlab" {
		t.Errorf("Expected Provider gitlab, got %s", env.Spec.Source.Provider)
	}
	if env.Spec.Source.Project != "team/payments-api" {
		t.Errorf("Expected Project team/payments-api, got %s", env.Spec.Source.Project)
	}
	if env.Spec.Source.MR != 42 {
		t.Errorf("Expected MR 42, got %d", env.Spec.Source.MR)
	}
	if env.Spec.Source.Branch != "feat/new-payments" {
		t.Errorf("Expected Branch feat/new-payments, got %s", env.Spec.Source.Branch)
	}
}

func TestGitLabWebhookWithConfigFetcher(t *testing.T) {
	fakeK8s := newTestClient()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// editorconfig-checker-disable
		_, _ = w.Write([]byte(`apiVersion: divergedev.com/v1alpha1
kind: ServicePreview
metadata:
  name: payment-api
spec:
  serviceName: payment-api
  namespace: my-namespace
  routing:
    headerKey: "x-custom-preview"
`))
		// editorconfig-checker-enable
	}))
	defer ts.Close()

	configFetcher := &GitLabConfigFetcher{
		BaseURL:    ts.URL,
		Token:      "secret-token",
		HTTPClient: ts.Client(),
	}

	config := WebhookConfig{SecretToken: "secret"}
	handler := &GitLabWebhookHandler{
		Client:        fakeK8s,
		Config:        config,
		ConfigFetcher: configFetcher,
		DefaultNS:     "preview",
	}

	body := `{
		"object_kind": "merge_request",
		"object_attributes": {
			"iid": 42,
			"action": "open",
			"source_branch": "feat/new-payments",
			"last_commit": {"id": "abc123def456789"}
		},
		"project": {"path_with_namespace": "team/payments-api"}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", rr.Code)
	}

	// Verify CR contents with ConfigFetcher
	env := &divergeiov1alpha1.Environment{}
	err := fakeK8s.Get(context.Background(), client.ObjectKey{Name: "mr-0d7c4cc4-42", Namespace: "preview"}, env)
	if err != nil {
		t.Fatalf("Expected Environment CR to be created, got %v", err)
	}

	if env.Spec.ServiceConfig == nil {
		t.Fatalf("Expected ServiceConfig to be populated")
	}
	if env.Spec.ServiceConfig.ServiceName != "payment-api" {
		t.Errorf("Expected ServiceName payment-api, got %s", env.Spec.ServiceConfig.ServiceName)
	}
	if len(env.Spec.Deploy.ChangedServices) != 1 || env.Spec.Deploy.ChangedServices[0] != "payment-api" {
		t.Errorf("Expected ChangedServices [payment-api], got %v", env.Spec.Deploy.ChangedServices)
	}
	if env.Spec.ServiceConfig.Image != "team/payments-api:abc123def456" {
		t.Errorf("Expected Image team/payments-api:abc123def456, got %s", env.Spec.ServiceConfig.Image)
	}
}

func TestGitLabWebhookWithConfigFetcherImageRepository(t *testing.T) {
	fakeK8s := newTestClient()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// editorconfig-checker-disable
		_, _ = w.Write([]byte(`apiVersion: divergedev.com/v1alpha1
kind: ServicePreview
metadata:
  name: payment-api
spec:
  serviceName: payment-api
  image:
    repository: registry.example.com/previews/payment-api
`))
		// editorconfig-checker-enable
	}))
	defer ts.Close()

	handler := &GitLabWebhookHandler{
		Client: fakeK8s,
		Config: WebhookConfig{SecretToken: "secret"},
		ConfigFetcher: &GitLabConfigFetcher{
			BaseURL:    ts.URL,
			Token:      "secret-token",
			HTTPClient: ts.Client(),
		},
		DefaultNS: "preview",
	}

	body := `{
		"object_kind": "merge_request",
		"object_attributes": {
			"iid": 42,
			"action": "open",
			"source_branch": "feat/new-payments",
			"last_commit": {"id": "abc123def456789"}
		},
		"project": {"path_with_namespace": "team/payments-api"}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", rr.Code)
	}

	env := &divergeiov1alpha1.Environment{}
	if err := fakeK8s.Get(context.Background(), client.ObjectKey{Name: "mr-0d7c4cc4-42", Namespace: "preview"}, env); err != nil {
		t.Fatalf("Expected Environment CR to be created, got %v", err)
	}
	if env.Spec.ServiceConfig == nil {
		t.Fatalf("Expected ServiceConfig to be populated")
	}
	if want := "registry.example.com/previews/payment-api:abc123def456"; env.Spec.ServiceConfig.Image != want {
		t.Errorf("Expected Image %s, got %s", want, env.Spec.ServiceConfig.Image)
	}
}

func TestGitLabWebhookDeletesEnvironment(t *testing.T) {
	existingEnv := &divergeiov1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mr-7b9bcf5f-42",
			Namespace: "preview",
		},
	}
	fakeK8s := newTestClient(existingEnv)

	config := WebhookConfig{SecretToken: "secret"}
	handler := &GitLabWebhookHandler{
		Client:    fakeK8s,
		Config:    config,
		DefaultNS: "preview",
	}

	body := `{
		"object_kind": "merge_request",
		"object_attributes": {
			"iid": 42,
			"action": "merge",
			"source_branch": "feat/test",
			"last_commit": {"id": "abc123"}
		},
		"project": {"path_with_namespace": "team/repo"}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", rr.Code)
	}

	err := fakeK8s.Get(context.Background(), client.ObjectKey{Name: "mr-7b9bcf5f-42", Namespace: "preview"}, &divergeiov1alpha1.Environment{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Expected NotFound, got %v", err)
	}
}

func TestGitLabWebhookDeletesEnvironmentError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = divergeiov1alpha1.AddToScheme(scheme)
	fakeK8s := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := WebhookConfig{SecretToken: "secret"}
	handler := &GitLabWebhookHandler{
		Client:    &errorClient{Client: fakeK8s},
		Config:    config,
		DefaultNS: "preview",
	}

	body := `{
		"object_kind": "merge_request",
		"object_attributes": {
			"iid": 42,
			"action": "merge",
			"source_branch": "feat/test",
			"last_commit": {"id": "abc123"}
		},
		"project": {"path_with_namespace": "team/repo"}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("Expected 500, got %d", rr.Code)
	}
}

func TestGitLabWebhookDeletesOnMerge(t *testing.T) {
	fakeK8s := newTestClient()

	config := WebhookConfig{SecretToken: "secret"}
	handler := &GitLabWebhookHandler{
		Client:    fakeK8s,
		Config:    config,
		DefaultNS: "preview",
	}

	body := `{
		"object_kind": "merge_request",
		"object_attributes": {
			"iid": 42,
			"action": "merge",
			"source_branch": "feat/test",
			"last_commit": {"id": "abc123"}
		},
		"project": {"path_with_namespace": "team/repo"}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", rr.Code)
	}
}

// TestGitLabWebhookNoteSlashCommand verifies that an authorized GitLab Note Hook MR comment dispatches a slash command.
func TestGitLabWebhookNoteSlashCommand(t *testing.T) {
	fakeK8s := newTestClient()

	handler := &GitLabWebhookHandler{
		Client:       fakeK8s,
		Config:       WebhookConfig{SecretToken: "secret"},
		AllowedUsers: []string{"10"},
		DefaultNS:    "preview",
	}

	body := `{
		"object_kind": "note",
		"user": {
			"id": 10,
			"username": "maintainer"
		},
		"object_attributes": {
			"note": "/diverge fix update database connection pool timeout",
			"noteable_type": "MergeRequest"
		},
		"merge_request": {
			"iid": 88,
			"source_branch": "feat/db-pool"
		},
		"project": {
			"path_with_namespace": "team/payments-api",
			"git_http_url": "https://gitlab.com/team/payments-api.git"
		}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")
	req.Header.Set("X-Gitlab-Event", "Note Hook")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", rr.Code)
	}

	var tasks divergeiov1alpha1.AgentTaskList
	if err := fakeK8s.List(context.Background(), &tasks, client.InNamespace("preview")); err != nil {
		t.Fatalf("Failed to list AgentTasks: %v", err)
	}
	if len(tasks.Items) != 1 {
		t.Fatalf("Expected 1 AgentTask created, got %d", len(tasks.Items))
	}
	if tasks.Items[0].Spec.Objective != "update database connection pool timeout" {
		t.Errorf("Unexpected objective: %s", tasks.Items[0].Spec.Objective)
	}
	if tasks.Items[0].Annotations["divergedev.com/provider"] != "gitlab" {
		t.Errorf("Expected provider annotation gitlab, got %s", tasks.Items[0].Annotations["divergedev.com/provider"])
	}
	if tasks.Items[0].Annotations["divergedev.com/project"] != "team/payments-api" {
		t.Errorf("Expected project annotation team/payments-api, got %s", tasks.Items[0].Annotations["divergedev.com/project"])
	}
	if tasks.Items[0].Annotations["divergedev.com/mr-iid"] != "88" {
		t.Errorf("Expected mr-iid annotation 88, got %s", tasks.Items[0].Annotations["divergedev.com/mr-iid"])
	}
	if tasks.Items[0].Annotations["divergedev.com/pr-number"] != "88" {
		t.Errorf("Expected pr-number annotation 88, got %s", tasks.Items[0].Annotations["divergedev.com/pr-number"])
	}
	if !w3cTraceparentPattern.MatchString(tasks.Items[0].Annotations[TraceparentAnnotation]) {
		t.Errorf("Expected valid W3C traceparent annotation on AgentTask, got %q", tasks.Items[0].Annotations[TraceparentAnnotation])
	}
}

func TestGitLabWebhookTraceparentPropagation(t *testing.T) {
	fakeK8s := newTestClient()
	handler := &GitLabWebhookHandler{
		Client:    fakeK8s,
		Config:    WebhookConfig{SecretToken: "secret"},
		DefaultNS: "preview",
	}

	expectedTP := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	body := `{
		"object_kind": "merge_request",
		"object_attributes": {
			"iid": 42,
			"action": "open",
			"source_branch": "feat/new-payments",
			"last_commit": {"id": "abc123def456789"}
		},
		"project": {"path_with_namespace": "team/payments-api"}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")
	req.Header.Set("traceparent", expectedTP)

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", rr.Code)
	}

	env := &divergeiov1alpha1.Environment{}
	if err := fakeK8s.Get(context.Background(), client.ObjectKey{Name: "mr-0d7c4cc4-42", Namespace: "preview"}, env); err != nil {
		t.Fatalf("Expected Environment CR to be created, got %v", err)
	}
	if env.Annotations[TraceparentAnnotation] != expectedTP {
		t.Errorf("Expected Environment traceparent %q, got %q", expectedTP, env.Annotations[TraceparentAnnotation])
	}
}

// TestGitLabWebhookNoteAuthorization verifies that GitLab Note Hook slash commands enforce numeric user ID authorization and fail closed when AllowedUsers is empty.
func TestGitLabWebhookNoteAuthorization(t *testing.T) {
	fakeK8s := newTestClient()

	handler := &GitLabWebhookHandler{
		Client:       fakeK8s,
		Config:       WebhookConfig{SecretToken: "secret"},
		AllowedUsers: []string{"1"},
		DefaultNS:    "preview",
	}

	cases := []struct {
		name string
		body string
	}{
		{
			name: "plain issue note is ignored",
			body: `{
				"object_kind": "note",
				"user": {"id": 1, "username": "trusted-dev"},
				"object_attributes": {
					"iid": 88,
					"note": "/diverge fix should not run on issues",
					"noteable_type": "Issue"
				},
				"project": {"path_with_namespace": "team/payments-api"}
			}`,
		},
		{
			name: "unauthorized user ID not in AllowedUsers is ignored even with matching username",
			body: `{
				"object_kind": "note",
				"user": {"id": 2, "username": "trusted-dev"},
				"object_attributes": {
					"note": "/diverge fix should not run for untrusted user",
					"noteable_type": "MergeRequest"
				},
				"merge_request": {"iid": 88, "source_branch": "feat/db-pool"},
				"project": {"path_with_namespace": "team/payments-api"}
			}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(tc.body))
			req.Header.Set("X-Gitlab-Token", "secret")
			req.Header.Set("X-Gitlab-Event", "Note Hook")

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("Expected 200, got %d", rr.Code)
			}

			var tasks divergeiov1alpha1.AgentTaskList
			if err := fakeK8s.List(context.Background(), &tasks, client.InNamespace("preview")); err != nil {
				t.Fatalf("Failed to list AgentTasks: %v", err)
			}
			if len(tasks.Items) != 0 {
				t.Fatalf("Expected 0 AgentTasks created, got %d", len(tasks.Items))
			}
		})
	}

	t.Run("empty AllowedUsers fails closed", func(t *testing.T) {
		commenter := &testMockCommenter{}
		unconfiguredHandler := &GitLabWebhookHandler{
			Client:    fakeK8s,
			Config:    WebhookConfig{SecretToken: "secret"},
			Commenter: commenter,
			DefaultNS: "preview",
		}
		body := `{
			"object_kind": "note",
			"user": {"id": 1, "username": "trusted-dev"},
			"object_attributes": {
				"note": "/diverge replay /healthz",
				"noteable_type": "MergeRequest"
			},
			"merge_request": {"iid": 88, "source_branch": "feat/db-pool"},
			"project": {"path_with_namespace": "team/payments-api"}
		}`
		req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
		req.Header.Set("X-Gitlab-Token", "secret")
		req.Header.Set("X-Gitlab-Event", "Note Hook")

		rr := httptest.NewRecorder()
		unconfiguredHandler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("Expected 200, got %d", rr.Code)
		}
		if len(commenter.postedComments) != 0 {
			t.Fatalf("Expected 0 comments posted, got %d", len(commenter.postedComments))
		}
	})
}

// TestGitLabWebhookNoteWithCommenterFeedback verifies that an authorized GitLab Note Hook slash command posts feedback via the configured Commenter.
func TestGitLabWebhookNoteWithCommenterFeedback(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = divergeiov1alpha1.AddToScheme(scheme)
	fakeK8s := fake.NewClientBuilder().WithScheme(scheme).Build()

	commenter := &testMockCommenter{}
	handler := &GitLabWebhookHandler{
		Client:       fakeK8s,
		Config:       WebhookConfig{SecretToken: "secret"},
		Commenter:    commenter,
		AllowedUsers: []string{"1"},
		DefaultNS:    "preview",
	}

	body := `{
		"object_kind": "note",
		"user": {"id": 1, "username": "developer"},
		"object_attributes": {
			"iid": 99,
			"note": "/diverge status",
			"noteable_type": "MergeRequest"
		},
		"merge_request": {
			"iid": 99,
			"source_branch": "feat/api"
		},
		"project": {
			"path_with_namespace": "team/payments-api",
			"git_http_url": "https://gitlab.com/team/payments-api.git"
		}
	}`

	req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("X-Gitlab-Token", "secret")
	req.Header.Set("X-Gitlab-Event", "Note Hook")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", rr.Code)
	}

	if commenter.postedProject != "team/payments-api" {
		t.Errorf("Expected project team/payments-api, got %s", commenter.postedProject)
	}
	if commenter.postedMRID != 99 {
		t.Errorf("Expected MR ID 99, got %d", commenter.postedMRID)
	}
	if len(commenter.postedComments) != 1 {
		t.Fatalf("Expected 1 feedback comment posted, got %d", len(commenter.postedComments))
	}
	assert.Contains(t, commenter.postedComments[0], "No active agent tasks or preview environments found")
}

func TestGitLabWebhook_AdmissionPolicyOptInAndMetadataFilter(t *testing.T) {
	fakeK8s := newTestClient()
	handler := &GitLabWebhookHandler{
		Client:                fakeK8s,
		Config:                WebhookConfig{SecretToken: "secret"},
		DefaultNS:             "default",
		DefaultTTL:            48 * time.Hour,
		DefaultHibernateAfter: 1 * time.Hour,
		Policy: WebhookAdmissionPolicy{
			MRMode:                MRModeOptIn,
			RequireLabel:          "diverge:preview",
			IgnoreDrafts:          true,
			AllowedMRUsers:        []string{"101"},
			IgnoreBranchPrefixes:  []string{"converge/"},
			IgnoreMetadataUpdates: true,
		},
	}

	postMR := func(body string) *httptest.ResponseRecorder {
		req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
		req.Header.Set("X-Gitlab-Token", "secret")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// 1. Draft MR from converge/* without label -> skipped (200 OK, no Environment)
	rr := postMR(`{
		"object_kind": "merge_request",
		"user": {"id": 999, "username": "converge-bot"},
		"object_attributes": {"iid": 10, "action": "open", "draft": true, "source_branch": "converge/run-1", "last_commit": {"id": "aaa111"}},
		"project": {"path_with_namespace": "team/repo"}
	}`)
	assert.Equal(t, http.StatusOK, rr.Code)

	var envList divergeiov1alpha1.EnvironmentList
	_ = fakeK8s.List(context.Background(), &envList)
	assert.Empty(t, envList.Items)

	// 2. Allowed user, non-draft, non-converge branch, WITH diverge:preview label -> created with defaults & provenance
	rr = postMR(`{
		"object_kind": "merge_request",
		"user": {"id": 101, "username": "dev"},
		"object_attributes": {"iid": 11, "action": "open", "draft": false, "source_branch": "feat/auth", "last_commit": {"id": "bbb222"}},
		"labels": [{"title": "diverge:preview"}],
		"project": {"path_with_namespace": "team/repo"}
	}`)
	assert.Equal(t, http.StatusOK, rr.Code)

	var created divergeiov1alpha1.Environment
	envName := previewEnvName("mr", "team/repo", 11)
	if err := fakeK8s.Get(context.Background(), client.ObjectKey{Name: envName, Namespace: "default"}, &created); err != nil {
		t.Fatalf("expected Environment %s to be created: %v", envName, err)
	}
	assert.Equal(t, "webhook", created.Labels[LabelCreatedBy])
	assert.Equal(t, "mr", created.Labels[LabelSourceType])
	if assert.NotNil(t, created.Spec.Lifecycle.TTL) {
		assert.Equal(t, 48*time.Hour, created.Spec.Lifecycle.TTL.Duration)
	}
	assert.Equal(t, "1h0m0s", created.Annotations[annotationHibernateAfter])

	// 3. Metadata-only update (oldrev empty) does not overwrite commitSHA
	rr = postMR(`{
		"object_kind": "merge_request",
		"user": {"id": 101, "username": "dev"},
		"object_attributes": {"iid": 11, "action": "update", "source_branch": "feat/auth", "last_commit": {"id": "ccc333"}},
		"project": {"path_with_namespace": "team/repo"}
	}`)
	assert.Equal(t, http.StatusOK, rr.Code)
	_ = fakeK8s.Get(context.Background(), client.ObjectKey{Name: envName, Namespace: "default"}, &created)
	assert.Equal(t, "bbb222", created.Spec.Source.CommitSHA)

	// 4. Commit update (oldrev non-empty) syncs existing Environment even without repeating labels
	rr = postMR(`{
		"object_kind": "merge_request",
		"user": {"id": 101, "username": "dev"},
		"object_attributes": {"iid": 11, "action": "update", "oldrev": "bbb222", "source_branch": "feat/auth", "last_commit": {"id": "ccc333"}},
		"project": {"path_with_namespace": "team/repo"}
	}`)
	assert.Equal(t, http.StatusOK, rr.Code)
	_ = fakeK8s.Get(context.Background(), client.ObjectKey{Name: envName, Namespace: "default"}, &created)
	assert.Equal(t, "ccc333", created.Spec.Source.CommitSHA)

	// 5. Merge always tears down regardless of policy
	rr = postMR(`{
		"object_kind": "merge_request",
		"user": {"id": 999, "username": "bot"},
		"object_attributes": {"iid": 11, "action": "merge", "source_branch": "feat/auth", "last_commit": {"id": "ccc333"}},
		"project": {"path_with_namespace": "team/repo"}
	}`)
	assert.Equal(t, http.StatusOK, rr.Code)
	err := fakeK8s.Get(context.Background(), client.ObjectKey{Name: envName, Namespace: "default"}, &created)
	assert.True(t, apierrors.IsNotFound(err))
}

func TestGitLabWebhookHandler_AdmissionRelevantUpdatesAndAuthorIdentity(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = divergeiov1alpha1.AddToScheme(scheme)

	fakeK8s := fake.NewClientBuilder().WithScheme(scheme).Build()
	handler := &GitLabWebhookHandler{
		Client: fakeK8s,
		Config: WebhookConfig{SecretToken: "gl-sec"},
		Policy: WebhookAdmissionPolicy{
			MRMode:                MRModeOptIn,
			RequireLabel:          "diverge:preview",
			BlockedMRUsers:        []string{"999", "blocked-author"},
			IgnoreMetadataUpdates: true,
		},
		DefaultTTL: 24 * time.Hour,
	}

	postMR := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/gitlab-webhook", strings.NewReader(body))
		req.Header.Set("X-Gitlab-Token", "gl-sec")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// 1. Metadata-only label addition (oldrev="", changes.labels present) by blocked author_id=999
	// MUST be rejected even when event actor user.id=101 is allowed.
	rr := postMR(`{
		"object_kind": "merge_request",
		"user": {"id": 101, "username": "maintainer"},
		"object_attributes": {"iid": 12, "author_id": 999, "action": "update", "source_branch": "feat/auth", "last_commit": {"id": "aaa111"}},
		"labels": [{"title": "diverge:preview"}],
		"changes": {"labels": {"previous": [], "current": [{"title": "diverge:preview"}]}},
		"project": {"path_with_namespace": "team/repo"}
	}`)
	assert.Equal(t, http.StatusOK, rr.Code)
	envName := previewEnvName("mr", "team/repo", 12)
	var env divergeiov1alpha1.Environment
	assert.True(t, apierrors.IsNotFound(fakeK8s.Get(context.Background(), client.ObjectKey{Name: envName, Namespace: "default"}, &env)))

	// 2. Metadata-only label addition (oldrev="", changes.labels present) by allowed author_id=101 creates Environment.
	rr = postMR(`{
		"object_kind": "merge_request",
		"user": {"id": 101, "username": "dev"},
		"object_attributes": {"iid": 13, "author_id": 101, "action": "update", "source_branch": "feat/label", "last_commit": {"id": "bbb222"}},
		"labels": [{"title": "diverge:preview"}],
		"changes": {"labels": {"previous": [], "current": [{"title": "diverge:preview"}]}},
		"project": {"path_with_namespace": "team/repo"}
	}`)
	assert.Equal(t, http.StatusOK, rr.Code)
	envName2 := previewEnvName("mr", "team/repo", 13)
	require.NoError(t, fakeK8s.Get(context.Background(), client.ObjectKey{Name: envName2, Namespace: "default"}, &env))
	assert.Equal(t, "bbb222", env.Spec.Source.CommitSHA)
}

func TestGitLabWebhook_ExternalURL(t *testing.T) {
	tests := []struct {
		name       string
		fetcher    ConfigFetcher
		defaultURL string
		wantURL    string
	}{
		{
			name: "uses externalUrl from .diverge.yaml",
			fetcher: &staticConfigFetcher{
				data: []byte("spec:\n  serviceName: web\n  routing:\n    externalUrl: https://{env}.app.example.com\n"),
			},
			defaultURL: "https://default.example.com",
			wantURL:    "https://{env}.app.example.com",
		},
		{
			name: "falls back to DefaultExternalURL when omitted in .diverge.yaml",
			fetcher: &staticConfigFetcher{
				data: []byte("spec:\n  serviceName: web\n"),
			},
			defaultURL: "https://default.example.com",
			wantURL:    "https://default.example.com",
		},
		{
			name: "falls back to DefaultExternalURL when .diverge.yaml is missing",
			fetcher: &staticConfigFetcher{
				err: config.ErrConfigNotFound,
			},
			defaultURL: "https://default.example.com",
			wantURL:    "https://default.example.com",
		},
		{
			name: "empty when neither set",
			fetcher: &staticConfigFetcher{
				data: []byte("spec:\n  serviceName: web\n"),
			},
			defaultURL: "",
			wantURL:    "",
		},
		{
			name:       "empty when fetcher is nil and no default",
			fetcher:    nil,
			defaultURL: "",
			wantURL:    "",
		},
		{
			name:       "uses DefaultExternalURL when fetcher is nil",
			fetcher:    nil,
			defaultURL: "https://fallback.example.com",
			wantURL:    "https://fallback.example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeK8s := newTestClient()
			handler := &GitLabWebhookHandler{
				Client:             fakeK8s,
				Config:             WebhookConfig{SecretToken: "gl-sec"},
				ConfigFetcher:      tt.fetcher,
				DefaultNS:          "preview",
				DefaultExternalURL: tt.defaultURL,
			}
			body := `{
				"object_kind": "merge_request",
				"object_attributes": {"iid": 77, "action": "open", "source_branch": "feat/url", "last_commit": {"id": "aaa111222"}},
				"project": {"path_with_namespace": "team/web"}
			}`
			req := httptest.NewRequest(http.MethodPost, "/gitlab-webhook", strings.NewReader(body))
			req.Header.Set("X-Gitlab-Token", "gl-sec")
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code)

			var env divergeiov1alpha1.Environment
			envName := previewEnvName("mr", "team/web", 77)
			require.NoError(t, fakeK8s.Get(context.Background(), client.ObjectKey{Name: envName, Namespace: "preview"}, &env))
			assert.Equal(t, tt.wantURL, env.Spec.Routing.ExternalURL)
		})
	}

	t.Run("preserves existing ExternalURL when neither config nor default sets one", func(t *testing.T) {
		fakeK8s := newTestClient()
		envName := previewEnvName("mr", "team/web", 77)
		require.NoError(t, fakeK8s.Create(context.Background(), &divergeiov1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: envName, Namespace: "preview"},
			Spec: divergeiov1alpha1.EnvironmentSpec{
				Routing: divergeiov1alpha1.EnvironmentRouting{ExternalURL: "https://existing.example.com"},
			},
		}))
		handler := &GitLabWebhookHandler{
			Client:        fakeK8s,
			Config:        WebhookConfig{SecretToken: "gl-sec"},
			ConfigFetcher: &staticConfigFetcher{data: []byte("spec:\n  serviceName: web\n")},
			DefaultNS:     "preview",
		}
		body := `{
			"object_kind": "merge_request",
			"object_attributes": {"iid": 77, "action": "update", "oldrev": "000", "source_branch": "feat/url", "last_commit": {"id": "bbb222333"}},
			"project": {"path_with_namespace": "team/web"}
		}`
		req := httptest.NewRequest(http.MethodPost, "/gitlab-webhook", strings.NewReader(body))
		req.Header.Set("X-Gitlab-Token", "gl-sec")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)

		var env divergeiov1alpha1.Environment
		require.NoError(t, fakeK8s.Get(context.Background(), client.ObjectKey{Name: envName, Namespace: "preview"}, &env))
		assert.Equal(t, "https://existing.example.com", env.Spec.Routing.ExternalURL)
	})
}
