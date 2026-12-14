package notifier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrNoCommentPoster indicates no SCM comment poster is configured for the requested provider or target.
var ErrNoCommentPoster = errors.New("no SCM comment poster configured for provider")

// ChangeState represents the current lifecycle state of an upstream SCM PR/MR.
type ChangeState string

const (
	ChangeStateOpen     ChangeState = "open"
	ChangeStateClosed   ChangeState = "closed"
	ChangeStateMerged   ChangeState = "merged"
	ChangeStateNotFound ChangeState = "not_found"
	ChangeStateUnknown  ChangeState = "unknown"
)

// SCMChangeChecker queries upstream SCM providers for the state of a PR or MR.
// Implementations must fail open by returning ChangeStateUnknown + error on
// transient failures, authentication errors, or rate limiting.
type SCMChangeChecker interface {
	CheckChangeState(ctx context.Context, provider, project string, number int) (ChangeState, error)
}

// SCMCommentPoster posts lifecycle comments on an upstream SCM PR or MR.
// Implementations should check dedupeMarker (when non-empty) before posting to
// avoid duplicate comments across retries or restarts.
type SCMCommentPoster interface {
	PostChangeComment(ctx context.Context, provider, project string, number int, dedupeMarker, body string) error
}

// CheckChangeState queries the GitLab Merge Requests API for the state of an MR.
func (g *GitLabNotifier) CheckChangeState(ctx context.Context, provider, project string, number int) (ChangeState, error) {
	if g == nil || !strings.EqualFold(strings.TrimSpace(provider), "gitlab") || strings.TrimSpace(project) == "" || number <= 0 {
		return ChangeStateUnknown, nil
	}
	baseURL := strings.TrimRight(strings.TrimSpace(g.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://gitlab.com"
	}
	reqURL := fmt.Sprintf("%s/api/v4/projects/%s/merge_requests/%d", baseURL, url.PathEscape(project), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return ChangeStateUnknown, err
	}
	if g.Token != "" {
		req.Header.Set("PRIVATE-TOKEN", g.Token)
	}

	httpClient := g.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return ChangeStateUnknown, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return ChangeStateNotFound, nil
	}
	if resp.StatusCode != http.StatusOK {
		return ChangeStateUnknown, fmt.Errorf("gitlab merge request check failed with status %d", resp.StatusCode)
	}

	var payload struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return ChangeStateUnknown, fmt.Errorf("decode gitlab merge request state: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(payload.State)) {
	case "opened":
		return ChangeStateOpen, nil
	case "merged":
		return ChangeStateMerged, nil
	case "closed":
		return ChangeStateClosed, nil
	default:
		return ChangeStateUnknown, nil
	}
}

// PostChangeComment posts a markdown comment on the specified GitLab merge request,
// skipping publication if dedupeMarker already appears on an existing note.
func (g *GitLabNotifier) PostChangeComment(ctx context.Context, provider, project string, number int, dedupeMarker, body string) error {
	if g == nil || !strings.EqualFold(strings.TrimSpace(provider), "gitlab") || strings.TrimSpace(project) == "" || number <= 0 {
		return ErrNoCommentPoster
	}
	if dedupeMarker != "" {
		existingID, err := g.FindExistingComment(ctx, project, number, dedupeMarker)
		if err != nil {
			return err
		}
		if existingID > 0 {
			return nil
		}
	}
	_, err := g.PostComment(ctx, project, number, body)
	return err
}

// CheckChangeState queries the GitHub Pull Requests API for the state of a PR.
func (g *GitHubNotifier) CheckChangeState(ctx context.Context, provider, project string, number int) (ChangeState, error) {
	if g == nil || !strings.EqualFold(strings.TrimSpace(provider), "github") || strings.TrimSpace(project) == "" || number <= 0 {
		return ChangeStateUnknown, nil
	}
	escapedProject, err := escapeProjectPath(project)
	if err != nil {
		return ChangeStateUnknown, err
	}
	baseURL := strings.TrimRight(strings.TrimSpace(g.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	reqURL := fmt.Sprintf("%s/repos/%s/pulls/%d", baseURL, escapedProject, number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return ChangeStateUnknown, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}

	httpClient := g.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return ChangeStateUnknown, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return ChangeStateNotFound, nil
	}
	if resp.StatusCode != http.StatusOK {
		return ChangeStateUnknown, fmt.Errorf("github pull request check failed with status %d", resp.StatusCode)
	}

	var payload struct {
		State  string `json:"state"`
		Merged bool   `json:"merged"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return ChangeStateUnknown, fmt.Errorf("decode github pull request state: %w", err)
	}

	if payload.Merged {
		return ChangeStateMerged, nil
	}
	switch strings.ToLower(strings.TrimSpace(payload.State)) {
	case "open":
		return ChangeStateOpen, nil
	case "closed":
		return ChangeStateClosed, nil
	default:
		return ChangeStateUnknown, nil
	}
}

// PostChangeComment posts a markdown comment on the specified GitHub pull request,
// skipping publication if dedupeMarker already appears on an existing comment.
func (g *GitHubNotifier) PostChangeComment(ctx context.Context, provider, project string, number int, dedupeMarker, body string) error {
	if g == nil || !strings.EqualFold(strings.TrimSpace(provider), "github") || strings.TrimSpace(project) == "" || number <= 0 {
		return ErrNoCommentPoster
	}
	if dedupeMarker != "" {
		existingID, err := g.FindExistingComment(ctx, project, number, dedupeMarker)
		if err != nil {
			return err
		}
		if existingID > 0 {
			return nil
		}
	}
	_, err := g.PostComment(ctx, project, number, body)
	return err
}

// CompositeChangeChecker dispatches CheckChangeState calls by normalized provider name.
type CompositeChangeChecker struct {
	Checkers map[string]SCMChangeChecker
}

// NewCompositeChangeChecker constructs a provider-keyed SCMChangeChecker.
func NewCompositeChangeChecker(checkers map[string]SCMChangeChecker) *CompositeChangeChecker {
	normalized := make(map[string]SCMChangeChecker, len(checkers))
	for k, v := range checkers {
		if v == nil {
			continue
		}
		normalized[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return &CompositeChangeChecker{Checkers: normalized}
}

// CheckChangeState delegates to the registered checker for provider, returning ChangeStateUnknown if unconfigured.
func (c *CompositeChangeChecker) CheckChangeState(ctx context.Context, provider, project string, number int) (ChangeState, error) {
	if c == nil || len(c.Checkers) == 0 {
		return ChangeStateUnknown, nil
	}
	checker, ok := c.Checkers[strings.ToLower(strings.TrimSpace(provider))]
	if !ok || checker == nil {
		return ChangeStateUnknown, nil
	}
	return checker.CheckChangeState(ctx, provider, project, number)
}

// PostChangeComment delegates to the registered provider when it implements SCMCommentPoster.
func (c *CompositeChangeChecker) PostChangeComment(ctx context.Context, provider, project string, number int, dedupeMarker, body string) error {
	if c == nil || len(c.Checkers) == 0 {
		return ErrNoCommentPoster
	}
	checker, ok := c.Checkers[strings.ToLower(strings.TrimSpace(provider))]
	if !ok || checker == nil {
		return ErrNoCommentPoster
	}
	poster, ok := checker.(SCMCommentPoster)
	if !ok || poster == nil {
		return ErrNoCommentPoster
	}
	return poster.PostChangeComment(ctx, provider, project, number, dedupeMarker, body)
}
