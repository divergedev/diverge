package agentrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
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
	if err != nil || !isAllowedProgressSinkURL(parsed, r.Config.EgressURL) {
		r.logf("progress sink disabled: requires HTTPS, loopback HTTP, or same-origin EgressURL")
		return
	}

	body, err := json.Marshal(ev)
	if err != nil {
		r.logf("progress sink marshal failed for %s: %s", ev.EventType, redactSecret(err.Error(), token))
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, progressHTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, sinkURL, bytes.NewReader(body))
	if err != nil {
		r.logf("progress sink request build failed for %s: %s", ev.EventType, redactSecret(err.Error(), token))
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
		r.logf("progress sink post failed for %s: %s", ev.EventType, redactSecret(err.Error(), token))
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		r.logf("progress sink returned HTTP %d for %s", resp.StatusCode, ev.EventType)
	}
}

func isAllowedProgressSinkURL(parsed *url.URL, egressURL string) bool {
	if parsed == nil || parsed.Host == "" {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return true
	case "http":
		if isLoopbackHost(parsed.Hostname()) {
			return true
		}
		rawEgress := strings.TrimSpace(egressURL)
		if rawEgress == "" {
			return false
		}
		egressParsed, err := url.Parse(rawEgress)
		if err != nil || strings.ToLower(egressParsed.Scheme) != "http" || egressParsed.Host == "" {
			return false
		}
		return strings.EqualFold(parsed.Host, egressParsed.Host)
	default:
		return false
	}
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func redactSecret(msg, secret string) string {
	if secret == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[REDACTED]")
}

// classifyVerifyCommand maps a verification command string to a bounded safe enum class
// matching ^[a-zA-Z0-9._-]{1,64}$ by matching the leading command token (after env
// assignments and known runner wrappers), never arbitrary substrings in arguments.
func classifyVerifyCommand(cmd string) string {
	tokens := strings.Fields(strings.TrimSpace(cmd))
	tokens = skipCommandPrefixes(tokens)
	if len(tokens) == 0 {
		return "verify_cmd"
	}

	head := strings.ToLower(filepath.Base(tokens[0]))
	sub := ""
	sub2 := ""
	if len(tokens) > 1 {
		sub = strings.ToLower(tokens[1])
	}
	if len(tokens) > 2 {
		sub2 = strings.ToLower(tokens[2])
	}

	switch head {
	case "go":
		if sub == "test" {
			return "go_test"
		}
	case "golangci-lint":
		return "golangci_lint"
	case "tsc":
		return "typecheck"
	case "npm", "pnpm", "yarn":
		if sub == "test" || (sub == "run" && sub2 == "test") {
			return "npm_test"
		}
		if sub == "typecheck" || (sub == "run" && sub2 == "typecheck") {
			return "typecheck"
		}
	case "vitest", "jest":
		return "npm_test"
	case "pytest":
		return "pytest"
	case "make":
		if sub == "check" {
			return "make_check"
		}
	}
	return "verify_cmd"
}

func skipCommandPrefixes(tokens []string) []string {
	for len(tokens) > 0 {
		tok := tokens[0]
		if isEnvAssignment(tok) {
			tokens = tokens[1:]
			continue
		}
		lower := strings.ToLower(filepath.Base(tok))
		switch lower {
		case "env", "npx":
			tokens = tokens[1:]
			continue
		case "pnpm":
			if len(tokens) > 1 && strings.EqualFold(tokens[1], "exec") {
				tokens = tokens[2:]
				continue
			}
		case "uv":
			if len(tokens) > 1 && strings.EqualFold(tokens[1], "run") {
				tokens = tokens[2:]
				continue
			}
		case "nix":
			if len(tokens) > 2 && strings.EqualFold(tokens[1], "develop") {
				i := 2
				for i < len(tokens) {
					if tokens[i] == "-c" || tokens[i] == "--command" {
						tokens = tokens[i+1:]
						goto next
					}
					i++
				}
			}
		}
		break
	next:
	}
	return tokens
}

func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	key := tok[:eq]
	for i := 0; i < len(key); i++ {
		c := key[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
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
