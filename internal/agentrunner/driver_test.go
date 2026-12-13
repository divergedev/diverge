package agentrunner

import (
	"slices"
	"strings"
	"testing"
)

func TestUsageSummary_AddAndIsZero(t *testing.T) {
	var u UsageSummary
	if !u.IsZero() {
		t.Fatal("expected zero UsageSummary to report IsZero() = true")
	}

	u.Add(UsageSummary{
		Turns:           1,
		InputTokens:     100,
		OutputTokens:    20,
		ThinkingTokens:  5,
		CacheReadTokens: 60,
		TotalTokens:     125,
	})
	u.Add(UsageSummary{
		Turns:        2,
		InputTokens:  50,
		OutputTokens: 10,
		TotalTokens:  60,
	})
	if u.IsZero() {
		t.Fatal("expected accumulated UsageSummary to report IsZero() = false")
	}
	if u.Turns != 3 || u.InputTokens != 150 || u.OutputTokens != 30 || u.ThinkingTokens != 5 || u.CacheReadTokens != 60 || u.TotalTokens != 185 {
		t.Fatalf("unexpected accumulated UsageSummary: %+v", u)
	}
}

func TestParseStreamJSONUsage(t *testing.T) {
	input := strings.Join([]string{
		"non-json log line",
		"{malformed json",
		`{"type":"assistant","usage":{"input_tokens":40,"output_tokens":10,"cache_read_tokens":20,"total_tokens":50}}`,
		`{"type":"ping"}`,
		`{"type":"result","result":"done","usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}`,
		`{"type":"result","result":{"usage":{"input_tokens":10,"output_tokens":5,"thinking_tokens":2,"total_tokens":17}}}`,
	}, "\n")

	sum, err := ParseStreamJSONUsage(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseStreamJSONUsage() error = %v", err)
	}
	if sum.Turns != 3 || sum.InputTokens != 55 || sum.OutputTokens != 18 || sum.ThinkingTokens != 2 || sum.CacheReadTokens != 20 || sum.TotalTokens != 75 {
		t.Fatalf("unexpected ParseStreamJSONUsage sum: %+v", sum)
	}
}

func TestBuildDriverInvocation_ArgsAndValidation(t *testing.T) {
	agyArgs, err := BuildDriverInvocation("AGY", "gemini-2.5-pro", "fix test")
	if err != nil {
		t.Fatalf("BuildDriverInvocation(agy) error = %v", err)
	}
	wantAgy := []string{
		"agy",
		"--settings", `{"modelProvider":"gemini"}`,
		"--model", "gemini-2.5-pro",
		"--output-format", "stream-json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
		"-p=fix test",
	}
	if !slices.Equal(agyArgs, wantAgy) {
		t.Fatalf("agyArgs = %v, want %v", agyArgs, wantAgy)
	}

	agyDashArgs, err := BuildDriverInvocation("agy", "gemini-2.5-pro", "-leading-dash --flag")
	if err != nil {
		t.Fatalf("BuildDriverInvocation(agy leading dash) error = %v", err)
	}
	wantAgyDash := []string{
		"agy",
		"--settings", `{"modelProvider":"gemini"}`,
		"--model", "gemini-2.5-pro",
		"--output-format", "stream-json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
		"-p=-leading-dash --flag",
	}
	if !slices.Equal(agyDashArgs, wantAgyDash) {
		t.Fatalf("agyDashArgs = %v, want %v", agyDashArgs, wantAgyDash)
	}

	claudeArgs, err := BuildDriverInvocation("claude", "claude-sonnet-4", "fix test")
	if err != nil {
		t.Fatalf("BuildDriverInvocation(claude) error = %v", err)
	}
	wantClaude := []string{"claude", "-p", "--verbose", "--model", "claude-sonnet-4", "--output-format", "stream-json", "--dangerously-skip-permissions", "fix test"}
	if !slices.Equal(claudeArgs, wantClaude) {
		t.Fatalf("claudeArgs = %v, want %v", claudeArgs, wantClaude)
	}

	ocArgs, err := BuildDriverInvocation("opencode", "o3", "fix test")
	if err != nil {
		t.Fatalf("BuildDriverInvocation(opencode) error = %v", err)
	}
	wantOC := []string{"opencode", "run", "--model", "o3", "--format", "json", "fix test"}
	if !slices.Equal(ocArgs, wantOC) {
		t.Fatalf("ocArgs = %v, want %v", ocArgs, wantOC)
	}

	for _, tc := range []struct {
		drv, model, prompt string
	}{
		{"", "m", "p"},
		{"agy", "", "p"},
		{"claude", "m", "   "},
		{"unknown", "m", "p"},
	} {
		if _, err := BuildDriverInvocation(tc.drv, tc.model, tc.prompt); err == nil {
			t.Fatalf("expected error for (%q, %q, %q)", tc.drv, tc.model, tc.prompt)
		}
	}
}
