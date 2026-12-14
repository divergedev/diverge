package notifier

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGitLabCheckChangeState(t *testing.T) {
	ctx := context.Background()
	var status int
	var body string
	var gotToken string
	var gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("PRIVATE-TOKEN")
		gotPath = r.URL.RawPath
		if gotPath == "" {
			gotPath = r.URL.Path
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	gl := NewGitLabNotifier(srv.URL, "gl-token")

	tests := []struct {
		name      string
		status    int
		body      string
		wantState ChangeState
		wantErr   bool
	}{
		{"opened", http.StatusOK, `{"state":"opened"}`, ChangeStateOpen, false},
		{"merged", http.StatusOK, `{"state":"merged"}`, ChangeStateMerged, false},
		{"closed", http.StatusOK, `{"state":"closed"}`, ChangeStateClosed, false},
		{"not found", http.StatusNotFound, `{"message":"404"}`, ChangeStateNotFound, false},
		{"unauthorized fails open", http.StatusUnauthorized, `{}`, ChangeStateUnknown, true},
		{"rate limit fails open", http.StatusTooManyRequests, `{}`, ChangeStateUnknown, true},
		{"server error fails open", http.StatusInternalServerError, `{}`, ChangeStateUnknown, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status = tc.status
			body = tc.body
			state, err := gl.CheckChangeState(ctx, "gitlab", "org/sub/repo", 42)
			assert.Equal(t, "gl-token", gotToken)
			assert.Contains(t, gotPath, "/api/v4/projects/org%2Fsub%2Frepo/merge_requests/42")
			assert.Equal(t, tc.wantState, state)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGitHubCheckChangeState(t *testing.T) {
	ctx := context.Background()
	var status int
	var body string
	var gotAuth string
	var gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	gh := NewGitHubNotifier(srv.URL, "gh-token")

	tests := []struct {
		name      string
		status    int
		body      string
		wantState ChangeState
		wantErr   bool
	}{
		{"open", http.StatusOK, `{"state":"open","merged":false}`, ChangeStateOpen, false},
		{"merged", http.StatusOK, `{"state":"closed","merged":true}`, ChangeStateMerged, false},
		{"closed unmerged", http.StatusOK, `{"state":"closed","merged":false}`, ChangeStateClosed, false},
		{"not found", http.StatusNotFound, `{}`, ChangeStateNotFound, false},
		{"rate limit fails open", http.StatusForbidden, `{}`, ChangeStateUnknown, true},
		{"server error fails open", http.StatusBadGateway, `{}`, ChangeStateUnknown, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status = tc.status
			body = tc.body
			state, err := gh.CheckChangeState(ctx, "github", "acme/web", 17)
			assert.Equal(t, "Bearer gh-token", gotAuth)
			assert.Equal(t, "/repos/acme/web/pulls/17", gotPath)
			assert.Equal(t, tc.wantState, state)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCompositeChangeChecker(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":"merged"}`))
	}))
	defer srv.Close()

	composite := NewCompositeChangeChecker(map[string]SCMChangeChecker{
		"gitlab": NewGitLabNotifier(srv.URL, "tok"),
	})

	state, err := composite.CheckChangeState(ctx, "GitLab", "acme/api", 9)
	require.NoError(t, err)
	assert.Equal(t, ChangeStateMerged, state)

	unknown, err := composite.CheckChangeState(ctx, "bitbucket", "acme/api", 9)
	require.NoError(t, err)
	assert.Equal(t, ChangeStateUnknown, unknown)
}

func TestCompositeChangeChecker_PostChangeComment(t *testing.T) {
	ctx := context.Background()
	var (
		postCalls int
		gotMethod string
		gotPath   string
		notesBody string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.EscapedPath()
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			if notesBody != "" {
				_, _ = w.Write([]byte(notesBody))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
			return
		}
		postCalls++
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":42}`))
	}))
	defer srv.Close()

	composite := NewCompositeChangeChecker(map[string]SCMChangeChecker{
		"gitlab": NewGitLabNotifier(srv.URL, "gl-tok"),
		"github": NewGitHubNotifier(srv.URL, "gh-tok"),
	})

	marker := "<!-- diverge-expiry-warning:ns/env:2026-06-01T12:00:00Z -->"
	require.NoError(t, composite.PostChangeComment(ctx, "GitLab", "acme/api", 9, marker, "expiring soon\n\n"+marker))
	assert.Equal(t, 1, postCalls)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/api/v4/projects/acme%2Fapi/merge_requests/9/notes", gotPath)

	// Existing note carrying dedupeMarker suppresses duplicate POST.
	notesBody = `[{"id":42,"body":"expiring soon\n\n` + marker + `"}]`
	gotPath = ""
	require.NoError(t, composite.PostChangeComment(ctx, "GitLab", "acme/api", 9, marker, "expiring soon\n\n"+marker))
	assert.Equal(t, 1, postCalls)

	notesBody = ""
	gotPath = ""
	require.NoError(t, composite.PostChangeComment(ctx, "GitHub", "acme/web", 17, marker, "expiring soon\n\n"+marker))
	assert.Equal(t, 2, postCalls)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/repos/acme/web/issues/17/comments", gotPath)

	gotPath = ""
	err := composite.PostChangeComment(ctx, "bitbucket", "acme/api", 9, marker, "ignored")
	require.ErrorIs(t, err, ErrNoCommentPoster)
	assert.Empty(t, gotPath)
}
