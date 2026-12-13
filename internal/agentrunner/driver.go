package agentrunner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// UsageSummary aggregates token and prompt-cache telemetry parsed from stream-json agent output.
type UsageSummary struct {
	Turns           int   `json:"turns"`
	InputTokens     int64 `json:"inputTokens"`
	OutputTokens    int64 `json:"outputTokens"`
	ThinkingTokens  int64 `json:"thinkingTokens"`
	CacheReadTokens int64 `json:"cacheReadTokens"`
	TotalTokens     int64 `json:"totalTokens"`
}

// Add accumulates metrics from another UsageSummary into u.
func (u *UsageSummary) Add(other UsageSummary) {
	if u == nil {
		return
	}
	u.Turns += other.Turns
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.ThinkingTokens += other.ThinkingTokens
	u.CacheReadTokens += other.CacheReadTokens
	u.TotalTokens += other.TotalTokens
}

// IsZero reports whether all counters in u are zero.
func (u UsageSummary) IsZero() bool {
	return u.Turns == 0 &&
		u.InputTokens == 0 &&
		u.OutputTokens == 0 &&
		u.ThinkingTokens == 0 &&
		u.CacheReadTokens == 0 &&
		u.TotalTokens == 0
}

type streamUsagePayload struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

type streamJSONEnvelope struct {
	Type   string              `json:"type"`
	Usage  *streamUsagePayload `json:"usage"`
	Result json.RawMessage     `json:"result"`
}

// ParseStreamJSONUsage scans stream-json NDJSON lines and aggregates all emitted usage blocks.
func ParseStreamJSONUsage(r io.Reader) (UsageSummary, error) {
	var sum UsageSummary
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var env streamJSONEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}
		u := env.Usage
		if u == nil {
			rawRes := bytes.TrimSpace(env.Result)
			if bytes.HasPrefix(rawRes, []byte("{")) {
				var nested struct {
					Usage *streamUsagePayload `json:"usage"`
				}
				if err := json.Unmarshal(rawRes, &nested); err == nil {
					u = nested.Usage
				}
			}
		}
		if u == nil {
			continue
		}
		sum.Turns++
		sum.InputTokens += u.InputTokens
		sum.OutputTokens += u.OutputTokens
		sum.ThinkingTokens += u.ThinkingTokens
		sum.CacheReadTokens += u.CacheReadTokens
		sum.TotalTokens += u.TotalTokens
	}
	if err := scanner.Err(); err != nil {
		return sum, fmt.Errorf("scan stream-json: %w", err)
	}
	return sum, nil
}

// BuildDriverInvocation validates model/prompt and constructs the non-interactive CLI invocation
// for the requested agent driver (agy, claude, or opencode).
func BuildDriverInvocation(driverName, model, prompt string) ([]string, error) {
	drv := strings.ToLower(strings.TrimSpace(driverName))
	m := strings.TrimSpace(model)
	if m == "" {
		return nil, fmt.Errorf("%s driver requires an explicit model (refusing implicit default)", drv)
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("%s driver requires a non-empty prompt", drv)
	}

	switch drv {
	case "agy":
		return []string{
			"agy",
			"--settings", `{"modelProvider":"gemini"}`,
			"--model", m,
			"--output-format", "stream-json",
			"--dangerously-skip-permissions",
			"--disable-slash-commands",
			"-p=" + prompt,
		}, nil
	case "claude":
		return []string{
			"claude",
			"-p",
			"--verbose",
			"--model", m,
			"--output-format", "stream-json",
			"--dangerously-skip-permissions",
			prompt,
		}, nil
	case "opencode":
		return []string{
			"opencode",
			"run",
			"--model", m,
			"--format", "json",
			prompt,
		}, nil
	case "":
		return nil, errors.New("agent driver name is empty")
	default:
		return nil, fmt.Errorf("unknown agent driver %q", driverName)
	}
}
