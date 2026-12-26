package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// WakePathPrefix is the cluster-internal HTTP path prefix on diverge-server for waking hibernated environments.
	WakePathPrefix = "/internal/v1/wake/"
	// DefaultWakeTimeout bounds HTTP requests from diverge-proxy to diverge-server's wake endpoint.
	DefaultWakeTimeout = 5 * time.Second
	// maxWakeResponseBytes caps how much response body HTTPWakeTrigger reads.
	maxWakeResponseBytes = 8192
)

// WakeResult summarizes the outcome of a wake call to diverge-server.
type WakeResult struct {
	Status       string
	Deduplicated bool
}

// WakeTrigger initiates a wake transition for a hibernated preview environment.
type WakeTrigger interface {
	Wake(ctx context.Context, namespace, name string) (WakeResult, error)
}

type wakeAPIResponse struct {
	Environment  string `json:"environment"`
	Namespace    string `json:"namespace"`
	Status       string `json:"status"`
	Deduplicated bool   `json:"deduplicated"`
}

// HTTPWakeTrigger calls POST <baseURL>/internal/v1/wake/<env>[?namespace=<ns>]
// authenticated with X-Diverge-Proxy-Token.
type HTTPWakeTrigger struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewHTTPWakeTrigger constructs a fail-closed HTTPWakeTrigger.
// It rejects empty URLs/tokens, non-http(s) schemes, and URLs containing userinfo.
// Redirects are always disabled and requests are bounded by DefaultWakeTimeout unless
// the provided client sets a shorter timeout.
func NewHTTPWakeTrigger(baseURL, token string, client *http.Client) (*HTTPWakeTrigger, error) {
	trimmedURL := strings.TrimSpace(baseURL)
	trimmedToken := strings.TrimSpace(token)
	if trimmedURL == "" {
		return nil, errors.New("wake URL is required")
	}
	if trimmedToken == "" {
		return nil, errors.New("wake auth token is required")
	}

	parsed, err := url.Parse(trimmedURL)
	if err != nil {
		return nil, fmt.Errorf("invalid wake URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("unsupported wake URL scheme %q (must be http or https)", parsed.Scheme)
	}
	if parsed.Host == "" {
		return nil, errors.New("wake URL must include a host")
	}
	if parsed.User != nil {
		return nil, errors.New("wake URL must not contain userinfo")
	}

	httpClient := &http.Client{
		Timeout: DefaultWakeTimeout,
	}
	if client != nil {
		cloned := *client
		if cloned.Timeout <= 0 || cloned.Timeout > DefaultWakeTimeout {
			cloned.Timeout = DefaultWakeTimeout
		}
		httpClient = &cloned
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are disabled on wake requests")
	}

	return &HTTPWakeTrigger{
		baseURL: strings.TrimRight(parsed.String(), "/"),
		token:   trimmedToken,
		client:  httpClient,
	}, nil
}

// Wake sends a rate-limited POST wake request for the given environment.
// Returned errors never contain the configured auth token.
func (t *HTTPWakeTrigger) Wake(ctx context.Context, namespace, name string) (WakeResult, error) {
	if t == nil || t.client == nil || t.baseURL == "" || t.token == "" {
		return WakeResult{}, errors.New("wake trigger is not configured")
	}
	envName := strings.TrimSpace(name)
	if !isValidPreviewEnvName(envName) {
		return WakeResult{}, errors.New("invalid environment name")
	}
	ns := strings.TrimSpace(namespace)
	if ns != "" && !isValidPreviewEnvName(ns) {
		return WakeResult{}, errors.New("invalid environment namespace")
	}

	target := t.baseURL + WakePathPrefix + url.PathEscape(envName)
	if ns != "" {
		target += "?namespace=" + url.QueryEscape(ns)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	if err != nil {
		return WakeResult{}, errors.New("failed to build wake request")
	}
	req.Header.Set("X-Diverge-Proxy-Token", t.token)
	req.Header.Set("Accept", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return WakeResult{}, fmt.Errorf("wake request failed: %s", sanitizeWakeError(err, t.token))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWakeResponseBytes))
	if err != nil {
		return WakeResult{}, fmt.Errorf("failed to read wake response: %s", sanitizeWakeError(err, t.token))
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return WakeResult{}, fmt.Errorf("wake endpoint returned HTTP %d", resp.StatusCode)
	}

	var parsed wakeAPIResponse
	if len(body) > 0 {
		if err := json.Unmarshal(body, &parsed); err != nil {
			return WakeResult{}, errors.New("wake endpoint returned invalid JSON")
		}
	}
	status := parsed.Status
	if status == "" {
		status = "waking"
	}
	return WakeResult{
		Status:       status,
		Deduplicated: parsed.Deduplicated,
	}, nil
}

func sanitizeWakeError(err error, token string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
	}
	return msg
}
