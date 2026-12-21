package agentrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

const progressHTTPTimeout = 3 * time.Second

// progressEvent is the strict metadata-only telemetry payload posted to ProgressSinkURL.
// It intentionally excludes prompts, diffs, code snippets, filenames, and stdout/stderr
// so downstream sinks enforcing strict schema validation (DisallowUnknownFields) accept it.
type progressEvent struct {
	EventType         string   `json:"event_type"`
	Turn              int      `json:"turn,omitempty"`
	FilesTouchedCount int      `json:"files_touched_count,omitempty"`
	CommandClass      string   `json:"command_class,omitempty"`
	ExitCode          *int     `json:"exit_code,omitempty"`
	InputTokens       int64    `json:"input_tokens,omitempty"`
	OutputTokens      int64    `json:"output_tokens,omitempty"`
	CacheReadRatio    *float64 `json:"cache_read_ratio,omitempty"`
}

// emitProgress posts a single metadata-only telemetry event to ProgressSinkURL authenticated
// with EgressToken. Emission is strictly best-effort and never fails the agent task.
func (r *Runner) emitProgress(ctx context.Context, ev progressEvent) {
	if r == nil || r.Config == nil {
		return
	}
	sinkURL := strings.TrimSpace(r.Config.ProgressSinkURL)
	token := strings.TrimSpace(r.Config.EgressToken)
	if sinkURL == "" || token == "" {
		return
	}
	parsed, err := url.Parse(sinkURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		r.logf("progress sink disabled: invalid URL scheme or host")
		return
	}

	body, err := json.Marshal(ev)
	if err != nil {
		r.logf("progress sink marshal failed for %s: %v", ev.EventType, err)
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, progressHTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, sinkURL, bytes.NewReader(body))
	if err != nil {
		r.logf("progress sink request build failed for %s: %v", ev.EventType, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	baseClient := r.httpClient()
	client := *baseClient
	client.Timeout = progressHTTPTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	resp, err := client.Do(req)
	if err != nil {
		r.logf("progress sink post failed for %s: %v", ev.EventType, err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		r.logf("progress sink returned HTTP %d for %s", resp.StatusCode, ev.EventType)
	}
}

// classifyVerifyCommand maps a verification command string to a bounded safe enum class
// matching ^[a-zA-Z0-9._-]{1,64}$ without leaking command arguments or paths.
func classifyVerifyCommand(cmd string) string {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	switch {
	case strings.Contains(lower, "go test"):
		return "go_test"
	case strings.Contains(lower, "golangci-lint"):
		return "golangci_lint"
	case strings.Contains(lower, "tsc") || strings.Contains(lower, "typecheck"):
		return "typecheck"
	case strings.Contains(lower, "npm test") || strings.Contains(lower, "pnpm test") || strings.Contains(lower, "vitest") || strings.Contains(lower, "jest"):
		return "npm_test"
	case strings.Contains(lower, "pytest"):
		return "pytest"
	case strings.Contains(lower, "make check"):
		return "make_check"
	default:
		return "verify_cmd"
	}
}

func countPorcelainLines(out string) int {
	count := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

func extractExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		return exitErr.ExitCode()
	}
	return 1
}

func computeCacheReadRatio(u UsageSummary) *float64 {
	if u.InputTokens <= 0 || u.CacheReadTokens < 0 {
		return nil
	}
	ratio := float64(u.CacheReadTokens) / float64(u.InputTokens)
	if ratio < 0 {
		ratio = 0
	} else if ratio > 1 {
		ratio = 1
	}
	return &ratio
}
