package agentrunner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultTaskNamespace = "default"
	DefaultBaseBranch    = "main"
	DefaultMaxIterations = 5
	DefaultTokenFile     = "/etc/diverge/token/token"
	DefaultMCPURL        = "http://diverge-server.diverge-system.svc:8080/mcp"
	// DefaultToolshedMCPURL targets the cluster-internal IAP forwarder service;
	// this hop is protected by in-cluster mesh mTLS (matching DefaultMCPURL and DefaultMeterURL).
	DefaultToolshedMCPURL      = "http://factory-iap-forwarder.factory-system.svc.cluster.local:8080/toolshed/mcp"
	DefaultMeterURL            = "http://diverge-server.diverge-system.svc:8080/api/v1/agenttask/meter"
	DefaultPreviewHeaderKey    = "x-diverge-env"
	DefaultWorkspaceDir        = "/workspace"
	DefaultOutDir              = "/work/out"
	DefaultModel               = "claude-3-7-sonnet"
	DefaultTokensPerIteration  = int64(2500)
	DefaultCostPerIterationUSD = 0.05
	DefaultTerminationLog      = "/dev/termination-log"
	maxTerminationErrorBytes   = 512
	maxTarballBytes            = 256 << 20 // 256 MiB compressed tarball cap
	maxUnpackedFileBytes       = 64 << 20  // 64 MiB per unpacked file cap
	DefaultGitHubAPIURL        = "https://api.github.com"
	DefaultGitLabAPIURL        = "https://gitlab.com/api/v4"
)

var (
	// ErrBudgetExceeded is returned when the LLM metering endpoint reports that the task has exceeded its token or USD budget.
	ErrBudgetExceeded = errors.New("agent task budget exceeded")
	// ErrModelDisallowed is returned when the LLM metering endpoint rejects the requested model under the Macaroon token caveats.
	ErrModelDisallowed = errors.New("agent task model disallowed")
	// ErrMaxIterationsReached is returned when the agent loop exhausts MaxIterations without passing verification.
	ErrMaxIterationsReached = errors.New("max iterations reached without passing verification")
	// ErrInterrupted is returned when the runner catches SIGINT/SIGTERM and finishes graceful interrupt handling.
	ErrInterrupted = errors.New("agent task interrupted")
)

const (
	maxCheckpointPatchBytes = 10 << 20 // 10 MiB cap for wip.patch checkpoints
	checkpointGraceTimeout  = 20 * time.Second
)

// Config holds the runtime configuration for the autonomous agent runner.
type Config struct {
	TaskName            string
	TaskNamespace       string
	Objective           string
	RepoURL             string
	BaseBranch          string
	WorkingBranch       string
	DraftPR             bool
	OrchestrationMode   string
	PushMode            string
	TarballURL          string
	BaseSHA             string
	UploadPatchURL      string
	UploadMetaURL       string
	UploadCheckpointURL string
	OutDir              string
	SCMToken            string
	GitHubToken         string
	GitLabToken         string
	GitHubAPIURL        string
	GitLabAPIURL        string
	BudgetUSD           string
	MaxIterations       int
	TokenFile           string
	MCPURL              string
	MeterURL            string
	PreviewURL          string
	PreviewHeaderKey    string
	PreviewHeaderValue  string
	WorkspaceDir        string
	AgentCommand        string
	AgentDriver         string
	CodemodOnly         bool
	EgressURL           string
	EgressToken         string
	ToolshedToken       string
	ToolshedMCPURL      string
	ProgressSinkURL     string
	TerminationLog      string
	VerifyCommand       string
	Guidance            string
	Model               string
	RunID               string
	TokensPerIteration  int64
	CostPerIterationUSD float64
	// LogTranscript prints the driver's output of every iteration, not only of a
	// failed one, with the run's own credentials redacted.
	LogTranscript bool
}

// TerminationRecord is written as compact JSON to /dev/termination-log (or Config.TerminationLog)
// so controllers can extract artifact digests and failure reasons directly from container state.
type TerminationRecord struct {
	ExitCode         int    `json:"exitCode"`
	Interrupted      bool   `json:"interrupted,omitempty"`
	PatchSHA256      string `json:"patchSha256,omitempty"`
	MetaSHA256       string `json:"metaSha256,omitempty"`
	CheckpointSHA256 string `json:"checkpointSha256,omitempty"`
	DiffBytes        int    `json:"diffBytes,omitempty"`
	Error            string `json:"error,omitempty"`
}

// BuilderMeta captures deterministic execution metadata uploaded to UploadMetaURL in PushMode=none.
type BuilderMeta struct {
	TaskName     string        `json:"taskName"`
	RunID        string        `json:"runId,omitempty"`
	BaseSHA      string        `json:"baseSHA,omitempty"`
	Driver       string        `json:"driver,omitempty"`
	Model        string        `json:"model,omitempty"`
	CodemodOnly  bool          `json:"codemodOnly,omitempty"`
	ExitCode     int           `json:"exitCode"`
	VerifyPassed bool          `json:"verifyPassed"`
	Iterations   int           `json:"iterations"`
	DurationMS   int64         `json:"durationMs"`
	DiffBytes    int           `json:"diffBytes"`
	ChangedFiles []string      `json:"changedFiles,omitempty"`
	PatchSHA256  string        `json:"patchSha256,omitempty"`
	Usage        *UsageSummary `json:"usage,omitempty"`
	Error        string        `json:"error,omitempty"`
}

// LoadConfigFromEnv parses and validates the agent runner configuration from environment variables.
func LoadConfigFromEnv(getenv func(string) string) (*Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	defer func() { _ = os.Unsetenv("CONVERGE_TOOLSHED_TOKEN") }()

	taskName := firstNonEmpty(getenv("DIVERGE_TASK_NAME"), getenv("CONVERGE_RUN_ID"))
	if taskName == "" {
		return nil, errors.New("DIVERGE_TASK_NAME is required")
	}

	objective := firstNonEmpty(getenv("DIVERGE_OBJECTIVE"), getenv("CONVERGE_COMMAND"))
	if objective == "" {
		return nil, errors.New("DIVERGE_OBJECTIVE is required")
	}

	orchestrationMode := strings.TrimSpace(getenv("DIVERGE_ORCHESTRATION_MODE"))
	if orchestrationMode == "" {
		orchestrationMode = "internal"
	}
	if orchestrationMode != "internal" && orchestrationMode != "external" {
		return nil, fmt.Errorf("invalid DIVERGE_ORCHESTRATION_MODE %q: want internal or external", orchestrationMode)
	}

	pushMode := strings.TrimSpace(getenv("DIVERGE_PUSH_MODE"))
	if pushMode == "" {
		pushMode = "git"
	}
	if pushMode != "git" && pushMode != "none" {
		return nil, fmt.Errorf("invalid DIVERGE_PUSH_MODE %q: want git or none", pushMode)
	}

	secretsDir := strings.TrimSpace(getenv("DIVERGE_SECRETS_DIR"))
	tarballURL := resolveEnvOrSecretFile(getenv, secretsDir, "DIVERGE_TARBALL_URL", "tarball_url")
	baseSHA := firstNonEmpty(getenv("DIVERGE_BASE_SHA"), getenv("CONVERGE_BASE_SHA"))
	uploadPatchURL := resolveEnvOrSecretFile(getenv, secretsDir, "DIVERGE_UPLOAD_PATCH_URL", "upload_patch_url")
	uploadMetaURL := resolveEnvOrSecretFile(getenv, secretsDir, "DIVERGE_UPLOAD_META_URL", "upload_meta_url")
	uploadCheckpointURL := resolveEnvOrSecretFile(getenv, secretsDir, "DIVERGE_UPLOAD_CHECKPOINT_URL", "upload_checkpoint_url")
	outDir := strings.TrimSpace(getenv("DIVERGE_OUT_DIR"))
	if outDir == "" {
		outDir = DefaultOutDir
	}
	terminationLog := strings.TrimSpace(getenv("DIVERGE_TERMINATION_LOG"))
	if terminationLog == "" {
		terminationLog = DefaultTerminationLog
	}

	repoURL := strings.TrimSpace(getenv("DIVERGE_REPO_URL"))
	if pushMode == "none" {
		if tarballURL == "" {
			return nil, errors.New("DIVERGE_TARBALL_URL is required when DIVERGE_PUSH_MODE=none")
		}
		if uploadPatchURL == "" {
			return nil, errors.New("DIVERGE_UPLOAD_PATCH_URL is required when DIVERGE_PUSH_MODE=none")
		}
	} else if repoURL == "" {
		return nil, errors.New("DIVERGE_REPO_URL is required")
	}

	taskNamespace := strings.TrimSpace(getenv("DIVERGE_TASK_NAMESPACE"))
	if taskNamespace == "" {
		taskNamespace = DefaultTaskNamespace
	}

	baseBranch := strings.TrimSpace(getenv("DIVERGE_BASE_BRANCH"))
	if baseBranch == "" {
		baseBranch = DefaultBaseBranch
	}

	workingBranch := strings.TrimSpace(getenv("DIVERGE_WORKING_BRANCH"))
	if workingBranch == "" {
		workingBranch = fmt.Sprintf("agent/%s", taskName)
	}

	draftPR := true
	if rawDraft := strings.TrimSpace(getenv("DIVERGE_DRAFT_PR")); rawDraft != "" {
		parsed, err := strconv.ParseBool(rawDraft)
		if err != nil {
			return nil, fmt.Errorf("invalid DIVERGE_DRAFT_PR %q: %w", rawDraft, err)
		}
		draftPR = parsed
	}

	scmToken := strings.TrimSpace(getenv("DIVERGE_SCM_TOKEN"))
	githubToken := strings.TrimSpace(getenv("GITHUB_TOKEN"))
	gitlabToken := strings.TrimSpace(getenv("GITLAB_TOKEN"))
	if pushMode == "none" {
		// Never retain SCM tokens in PushMode=none sandboxes.
		scmToken = ""
		githubToken = ""
		gitlabToken = ""
	}

	githubAPIURL := strings.TrimSpace(getenv("DIVERGE_GITHUB_API_URL"))
	if githubAPIURL == "" {
		githubAPIURL = strings.TrimSpace(getenv("GITHUB_API_URL"))
	}
	if githubAPIURL == "" {
		githubAPIURL = DefaultGitHubAPIURL
	}

	gitlabAPIURL := strings.TrimSpace(getenv("DIVERGE_GITLAB_API_URL"))
	if gitlabAPIURL == "" {
		gitlabAPIURL = strings.TrimSpace(getenv("CI_API_V4_URL"))
	}
	if gitlabAPIURL == "" {
		gitlabAPIURL = DefaultGitLabAPIURL
	}

	maxIterations := DefaultMaxIterations
	if rawMax := strings.TrimSpace(getenv("DIVERGE_MAX_ITERATIONS")); rawMax != "" {
		parsed, err := strconv.Atoi(rawMax)
		if err != nil {
			return nil, fmt.Errorf("invalid DIVERGE_MAX_ITERATIONS %q: %w", rawMax, err)
		}
		if parsed > 0 {
			maxIterations = parsed
		}
	}

	tokenFile := strings.TrimSpace(getenv("DIVERGE_TOKEN_FILE"))
	if tokenFile == "" {
		tokenFile = DefaultTokenFile
	}

	mcpURL := strings.TrimSpace(getenv("DIVERGE_MCP_URL"))
	if mcpURL == "" {
		mcpURL = DefaultMCPURL
	}

	meterURL := strings.TrimSpace(getenv("DIVERGE_METER_URL"))
	if meterURL == "" {
		meterURL = DefaultMeterURL
	}

	previewHeaderKey := strings.TrimSpace(getenv("DIVERGE_PREVIEW_HEADER_KEY"))
	if previewHeaderKey == "" {
		previewHeaderKey = DefaultPreviewHeaderKey
	}

	workspaceDir := firstNonEmpty(getenv("DIVERGE_WORKSPACE_DIR"), getenv("DIVERGE_WORKSPACE"))
	if workspaceDir == "" {
		workspaceDir = DefaultWorkspaceDir
	}

	agentDriver := firstNonEmpty(getenv("DIVERGE_AGENT_DRIVER"), getenv("CONVERGE_DRIVER"))
	codemodRaw := strings.ToLower(firstNonEmpty(getenv("DIVERGE_CODEMOD_ONLY"), getenv("CONVERGE_CODEMOD_ONLY")))
	codemodOnly := codemodRaw == "true" || codemodRaw == "1" || codemodRaw == "yes"

	model := firstNonEmpty(getenv("DIVERGE_MODEL"), getenv("CONVERGE_MODEL"))
	if model == "" && agentDriver == "" {
		model = DefaultModel
	}

	egressURL := firstNonEmpty(getenv("DIVERGE_EGRESS_URL"), getenv("CONVERGE_EGRESS_URL"))
	egressToken := resolveEnvOrSecretFile(getenv, secretsDir, "DIVERGE_EGRESS_TOKEN", "egress_token")
	if egressToken == "" {
		egressToken = resolveEnvOrSecretFile(getenv, secretsDir, "CONVERGE_EGRESS_TOKEN", "CONVERGE_EGRESS_TOKEN")
	}
	toolshedToken := resolveEnvOrSecretFile(getenv, secretsDir, "CONVERGE_TOOLSHED_TOKEN", "CONVERGE_TOOLSHED_TOKEN")
	_ = os.Unsetenv("CONVERGE_TOOLSHED_TOKEN")
	progressSinkURL := firstNonEmpty(getenv("DIVERGE_PROGRESS_SINK_URL"), getenv("CONVERGE_PROGRESS_SINK_URL"))

	tokensPerIteration := DefaultTokensPerIteration
	if rawTokens := strings.TrimSpace(getenv("DIVERGE_TOKENS_PER_ITERATION")); rawTokens != "" {
		parsed, err := strconv.ParseInt(rawTokens, 10, 64)
		if err != nil || parsed < 0 {
			return nil, fmt.Errorf("invalid DIVERGE_TOKENS_PER_ITERATION %q", rawTokens)
		}
		tokensPerIteration = parsed
	}

	costPerIterationUSD := DefaultCostPerIterationUSD
	if rawCost := strings.TrimSpace(getenv("DIVERGE_COST_PER_ITERATION_USD")); rawCost != "" {
		parsed, err := strconv.ParseFloat(rawCost, 64)
		if err != nil || parsed < 0 {
			return nil, fmt.Errorf("invalid DIVERGE_COST_PER_ITERATION_USD %q", rawCost)
		}
		costPerIterationUSD = parsed
	}

	return &Config{
		TaskName:            taskName,
		TaskNamespace:       taskNamespace,
		Objective:           objective,
		RepoURL:             repoURL,
		BaseBranch:          baseBranch,
		WorkingBranch:       workingBranch,
		DraftPR:             draftPR,
		OrchestrationMode:   orchestrationMode,
		PushMode:            pushMode,
		TarballURL:          tarballURL,
		BaseSHA:             baseSHA,
		UploadPatchURL:      uploadPatchURL,
		UploadMetaURL:       uploadMetaURL,
		UploadCheckpointURL: uploadCheckpointURL,
		OutDir:              outDir,
		SCMToken:            scmToken,
		GitHubToken:         githubToken,
		GitLabToken:         gitlabToken,
		GitHubAPIURL:        githubAPIURL,
		GitLabAPIURL:        gitlabAPIURL,
		BudgetUSD:           strings.TrimSpace(getenv("DIVERGE_BUDGET_USD")),
		MaxIterations:       maxIterations,
		TokenFile:           tokenFile,
		MCPURL:              mcpURL,
		MeterURL:            meterURL,
		PreviewURL:          strings.TrimSpace(getenv("DIVERGE_PREVIEW_URL")),
		PreviewHeaderKey:    previewHeaderKey,
		PreviewHeaderValue:  strings.TrimSpace(getenv("DIVERGE_PREVIEW_HEADER_VALUE")),
		WorkspaceDir:        workspaceDir,
		AgentCommand:        firstNonEmpty(getenv("DIVERGE_AGENT_CMD"), getenv("CONVERGE_COMMAND")),
		AgentDriver:         agentDriver,
		CodemodOnly:         codemodOnly,
		EgressURL:           egressURL,
		EgressToken:         egressToken,
		ToolshedToken:       toolshedToken,
		ToolshedMCPURL:      DefaultToolshedMCPURL,
		ProgressSinkURL:     progressSinkURL,
		TerminationLog:      terminationLog,
		VerifyCommand:       strings.TrimSpace(getenv("DIVERGE_VERIFY_CMD")),
		Guidance:            strings.TrimSpace(getenv("DIVERGE_GUIDANCE")),
		Model:               model,
		RunID:               firstNonEmpty(getenv("DIVERGE_RUN_ID"), getenv("CONVERGE_RUN_ID")),
		TokensPerIteration:  tokensPerIteration,
		CostPerIterationUSD: costPerIterationUSD,
		LogTranscript:       strings.EqualFold(strings.TrimSpace(getenv("DIVERGE_LOG_TRANSCRIPT")), "true"),
	}, nil
}

// MeterRequest matches internal/server.LLMMeterRequest JSON schema for POST /api/v1/agenttask/meter.
type MeterRequest struct {
	RequestID  string  `json:"requestId,omitempty"`
	Iteration  int32   `json:"iteration,omitempty"`
	Model      string  `json:"model"`
	TokensUsed int64   `json:"tokensUsed"`
	CostUSD    float64 `json:"costUSD"`
	PRURL      string  `json:"prUrl,omitempty"`
}

// MeterResponse matches internal/server.LLMMeterResponse JSON schema returned by POST /api/v1/agenttask/meter.
type MeterResponse struct {
	Allowed         bool    `json:"allowed"`
	Suspended       bool    `json:"suspended"`
	Reason          string  `json:"reason,omitempty"`
	TotalTokensUsed int64   `json:"totalTokensUsed"`
	TotalCostUSD    float64 `json:"totalCostUSD"`
	Iteration       int32   `json:"iteration,omitempty"`
	MaxIterations   int32   `json:"maxIterations,omitempty"`
	Guidance        string  `json:"guidance,omitempty"`
	PreviewURL      string  `json:"previewUrl,omitempty"`
	PRURL           string  `json:"prUrl,omitempty"`
}

// CommandExecutor abstracts external command execution for testability.
type CommandExecutor interface {
	Run(ctx context.Context, dir string, env []string, name string, args ...string) (string, error)
}

// OSCommandExecutor runs commands on the host OS via os/exec.
type OSCommandExecutor struct{}

// Run executes a command with context, working directory, and additional environment variables.
func (e OSCommandExecutor) Run(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	configureCommandProcessGroup(cmd)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		cleanupCommandProcessGroup(cmd)
	}
	if err != nil {
		return string(out), fmt.Errorf("command %s %s failed: %w (output: %s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// RunResult summarizes the outcome of an autonomous agent runner execution.
type RunResult struct {
	Succeeded        bool
	Iterations       int
	Committed        bool
	WorkingBranch    string
	PRURL            string
	PatchSHA256      string
	MetaSHA256       string
	CheckpointSHA256 string
	Interrupted      bool
	TotalTokensUsed  int64
	TotalCostUSD     float64
}

// Runner orchestrates the autonomous agent loop inside a Diverge sandbox pod.
type Runner struct {
	Config      *Config
	Exec        CommandExecutor
	HTTPClient  *http.Client
	Logger      io.Writer
	runID       string
	baselineRef string
}

// NewRunner constructs a Runner with default OSCommandExecutor and HTTPClient.
func NewRunner(cfg *Config) *Runner {
	return &Runner{
		Config: cfg,
		Exec:   OSCommandExecutor{},
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		Logger: os.Stdout,
	}
}

// executor returns the configured CommandExecutor or falls back to OSCommandExecutor.
func (r *Runner) executor() CommandExecutor {
	if r.Exec != nil {
		return r.Exec
	}
	return OSCommandExecutor{}
}

// httpClient returns the configured HTTP client or falls back to a 30-second timeout client.
func (r *Runner) httpClient() *http.Client {
	if r.HTTPClient != nil {
		return r.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// logf formats and writes a line to the runner's logger when configured.
func (r *Runner) logf(format string, args ...any) {
	w := r.Logger
	if w == nil {
		w = io.Discard
	}
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}

// ResolveToken loads the Macaroon capability token from DIVERGE_MACAROON_TOKEN or Config.TokenFile.
func (r *Runner) ResolveToken() (string, error) {
	if envToken := strings.TrimSpace(os.Getenv("DIVERGE_MACAROON_TOKEN")); envToken != "" {
		return envToken, nil
	}
	if r.Config == nil || r.Config.TokenFile == "" {
		return "", errors.New("token file path not configured")
	}
	data, err := os.ReadFile(r.Config.TokenFile)
	if err != nil {
		return "", fmt.Errorf("read capability token from %s: %w", r.Config.TokenFile, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("capability token file %s is empty", r.Config.TokenFile)
	}
	return token, nil
}

// logTranscript writes a driver's output line by line, so that a log collector
// keeps each stream-json event as one entry.
func (r *Runner) logTranscript(out string, extraSecrets ...string) {
	if r == nil || r.Config == nil || !r.Config.LogTranscript {
		return
	}
	secrets := r.transcriptSecrets(extraSecrets...)
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		for _, secret := range secrets {
			line = redactSecret(line, secret)
		}
		r.logf("%s", line)
	}
}

// redactError replaces any configured credential values embedded in err.Error()
// before the error is persisted to failure records or returned to stderr.
func (r *Runner) redactError(err error, extraSecrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	redacted := msg
	for _, secret := range r.transcriptSecrets(extraSecrets...) {
		redacted = redactSecret(redacted, secret)
	}
	if redacted == msg {
		return err
	}
	return errors.New(redacted)
}

// transcriptSecrets returns the run's credentials as they can appear in a
// transcript: verbatim, and with the "&" of a signed URL escaped by one or two
// layers of JSON encoding. Results are sorted longest-first so shorter tokens
// cannot partially match inside a longer secret or signed URL.
func (r *Runner) transcriptSecrets(extraSecrets ...string) []string {
	seen := make(map[string]struct{})
	var secrets []string
	add := func(secret string) {
		if secret == "" {
			return
		}
		for _, candidate := range []string{
			secret,
			strings.ReplaceAll(secret, "&", `\u0026`),
			strings.ReplaceAll(secret, "&", `\\u0026`),
		} {
			if _, ok := seen[candidate]; ok {
				continue
			}
			seen[candidate] = struct{}{}
			secrets = append(secrets, candidate)
		}
	}

	taskToken, _ := r.ResolveToken() // A run without a task token has none to redact.
	add(taskToken)
	for _, secret := range extraSecrets {
		add(secret)
	}
	for _, secret := range []string{
		r.Config.EgressToken, r.Config.ToolshedToken, r.Config.SCMToken, r.Config.GitHubToken, r.Config.GitLabToken,
		r.Config.TarballURL, r.Config.UploadPatchURL, r.Config.UploadMetaURL, r.Config.UploadCheckpointURL,
	} {
		add(secret)
	}
	if r.Config.RepoURL != "" {
		if parsed, err := url.Parse(strings.TrimSpace(r.Config.RepoURL)); err == nil && parsed.User != nil {
			if pw, ok := parsed.User.Password(); ok && pw != "" {
				add(pw)
			} else {
				scheme := strings.ToLower(parsed.Scheme)
				user := parsed.User.Username()
				if (scheme == "http" || scheme == "https") && user != "" &&
					user != "git" && user != "oauth2" && user != "x-access-token" {
					add(user)
				}
			}
		}
	}
	for _, envKey := range []string{
		"ANTHROPIC_API_KEY",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"GOOGLE_GENERATIVE_AI_API_KEY",
	} {
		add(strings.TrimSpace(os.Getenv(envKey)))
	}
	slices.SortFunc(secrets, func(a, b string) int {
		return len(b) - len(a)
	})
	return secrets
}

// ReportUsage reports token and cost consumption for an iteration to the Diverge metering endpoint.
func (r *Runner) ReportUsage(ctx context.Context, token, model string, tokensUsed int64, costUSD float64) (*MeterResponse, error) {
	return r.ReportUsageForIteration(ctx, 0, token, model, tokensUsed, costUSD)
}

// ReportUsageForIteration reports token, cost, and iteration consumption with a deterministic idempotency RequestID.
func (r *Runner) ReportUsageForIteration(ctx context.Context, iter int, token, model string, tokensUsed int64, costUSD float64) (*MeterResponse, error) {
	var reqID string
	if iter > 0 && r.Config != nil && r.Config.TaskName != "" {
		runID, err := r.ensureRunID()
		if err != nil {
			return nil, err
		}
		reqID = fmt.Sprintf("%s-%s-iter-%d", r.Config.TaskName, runID, iter)
	}
	return r.postMeterRequest(ctx, token, MeterRequest{
		RequestID:  reqID,
		Iteration:  int32(iter),
		Model:      model,
		TokensUsed: tokensUsed,
		CostUSD:    costUSD,
	})
}

// ReportPullRequest reports a created Pull Request / Merge Request URL to the Diverge metering endpoint.
func (r *Runner) ReportPullRequest(ctx context.Context, iter int, token, prURL string) (*MeterResponse, error) {
	var reqID string
	if r.Config != nil && r.Config.TaskName != "" {
		runID, err := r.ensureRunID()
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(strings.TrimSpace(prURL)))
		reqID = fmt.Sprintf("%s-%s-pr-%s", r.Config.TaskName, runID, hex.EncodeToString(sum[:4]))
	}
	model := ""
	if r.Config != nil {
		model = r.Config.Model
	}
	return r.postMeterRequest(ctx, token, MeterRequest{
		RequestID: reqID,
		Iteration: int32(iter),
		Model:     model,
		PRURL:     prURL,
	})
}

// ensureRunID returns the active run ID or generates a cryptographically random 16-byte hex nonce.
func (r *Runner) ensureRunID() (string, error) {
	if r.runID != "" {
		return r.runID, nil
	}
	if r.Config != nil && r.Config.RunID != "" {
		r.runID = r.Config.RunID
		return r.runID, nil
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate run ID: %w", err)
	}
	r.runID = hex.EncodeToString(nonce)
	return r.runID, nil
}

// postMeterRequest serializes and sends a MeterRequest to the Diverge metering endpoint.
func (r *Runner) postMeterRequest(ctx context.Context, token string, payload MeterRequest) (*MeterResponse, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal meter request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Config.MeterURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create meter request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("post meter usage: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var meterResp MeterResponse
	if err := json.NewDecoder(resp.Body).Decode(&meterResp); err != nil {
		return nil, fmt.Errorf("decode meter response (status %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode == http.StatusForbidden {
		return &meterResp, fmt.Errorf("%w: %s", ErrModelDisallowed, meterResp.Reason)
	}

	if resp.StatusCode == http.StatusTooManyRequests || !meterResp.Allowed || meterResp.Suspended {
		return &meterResp, fmt.Errorf("%w: %s", ErrBudgetExceeded, meterResp.Reason)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &meterResp, fmt.Errorf("unexpected meter status %d: %s", resp.StatusCode, meterResp.Reason)
	}

	return &meterResp, nil
}

// firstLine extracts and trims the first line of s, capped at 120 bytes.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if len(s) > 120 {
		return s[:120]
	}
	return s
}

// parseRepositoryCoordinates extracts the SCM hostname and owner/repository path from an HTTPS or SSH Git URL.
func parseRepositoryCoordinates(rawURL string) (host string, repoPath string, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", "", errors.New("repository URL is empty")
	}

	// Handle SCP-like SSH syntax: git@github.com:owner/repo.git
	if !strings.Contains(trimmed, "://") && strings.Contains(trimmed, ":") {
		parts := strings.SplitN(trimmed, ":", 2)
		hostPart := parts[0]
		if at := strings.LastIndex(hostPart, "@"); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		pathPart := strings.Trim(parts[1], "/")
		pathPart = strings.TrimSuffix(pathPart, ".git")
		if hostPart == "" || !strings.Contains(pathPart, "/") {
			return "", "", fmt.Errorf("cannot extract repository path from %q", rawURL)
		}
		return hostPart, pathPart, nil
	}

	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Hostname() == "" {
		return "", "", fmt.Errorf("invalid repository URL %q", rawURL)
	}
	pathPart := strings.Trim(parsed.Path, "/")
	pathPart = strings.TrimSuffix(pathPart, ".git")
	if !strings.Contains(pathPart, "/") {
		return "", "", fmt.Errorf("cannot extract owner/repo from %q", rawURL)
	}
	return parsed.Hostname(), pathPart, nil
}

// isGitLabHost determines whether a repository hostname should route to the GitLab API.
// github.com always routes to GitHub even when custom GitLab API environment variables are present.
func (r *Runner) isGitLabHost(host string) bool {
	if strings.EqualFold(host, "github.com") {
		return false
	}
	if strings.Contains(strings.ToLower(host), "gitlab") {
		return true
	}
	if r.Config == nil {
		return false
	}
	gitlabAPI := strings.TrimRight(strings.TrimSpace(r.Config.GitLabAPIURL), "/")
	return gitlabAPI != "" && gitlabAPI != DefaultGitLabAPIURL
}

// resolveProviderSCMToken returns the SCM token matching the target provider (GitLab vs GitHub),
// preferring the explicit DIVERGE_SCM_TOKEN when set.
func (r *Runner) resolveProviderSCMToken(isGitLab bool) string {
	if r.Config == nil {
		return ""
	}
	if scm := strings.TrimSpace(r.Config.SCMToken); scm != "" {
		return scm
	}
	if isGitLab {
		return strings.TrimSpace(r.Config.GitLabToken)
	}
	return strings.TrimSpace(r.Config.GitHubToken)
}

// gitHTTPAuthEnv builds GIT_CONFIG_* environment variables for authenticating HTTPS git push operations
// using the configured provider SCM token without exposing credentials in URLs or command arguments.
func (r *Runner) gitHTTPAuthEnv() []string {
	if r.Config == nil {
		return nil
	}
	repoURL := strings.TrimSpace(r.Config.RepoURL)
	if !strings.HasPrefix(strings.ToLower(repoURL), "https://") {
		return nil
	}
	host, _, err := parseRepositoryCoordinates(repoURL)
	if err != nil {
		return nil
	}
	isGitLab := r.isGitLabHost(host)
	scmToken := r.resolveProviderSCMToken(isGitLab)
	if scmToken == "" {
		return nil
	}
	username := "x-access-token"
	if isGitLab {
		username = "oauth2"
	}
	basic := base64.StdEncoding.EncodeToString([]byte(username + ":" + scmToken))
	return []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + basic,
	}
}

// CreatePullRequest opens a Pull Request (GitHub) or Merge Request (GitLab) for WorkingBranch -> BaseBranch
// when an SCM token is configured for the target provider. If no token is configured, it returns ("", nil).
func (r *Runner) CreatePullRequest(ctx context.Context) (string, error) {
	if r.Config == nil {
		return "", errors.New("runner config is nil")
	}

	host, repoPath, err := parseRepositoryCoordinates(r.Config.RepoURL)
	if err != nil {
		// If no SCM token is configured at all, skip PR creation without failing.
		if strings.TrimSpace(r.Config.SCMToken) == "" && strings.TrimSpace(r.Config.GitHubToken) == "" && strings.TrimSpace(r.Config.GitLabToken) == "" {
			return "", nil
		}
		return "", err
	}

	isGitLab := r.isGitLabHost(host)
	scmToken := r.resolveProviderSCMToken(isGitLab)
	if scmToken == "" {
		return "", nil
	}

	baseBranch := strings.TrimSpace(r.Config.BaseBranch)
	if baseBranch == "" {
		baseBranch = DefaultBaseBranch
	}

	title := fmt.Sprintf("fix(%s): %s", r.Config.TaskName, firstLine(r.Config.Objective))
	body := fmt.Sprintf(
		"Automated pull request created by **Diverge Agent** for task `%s`.\n\n### Objective\n%s\n",
		r.Config.TaskName,
		strings.TrimSpace(r.Config.Objective),
	)

	if isGitLab {
		return r.createGitLabMergeRequest(ctx, scmToken, repoPath, baseBranch, title, body)
	}
	if !strings.EqualFold(host, "github.com") {
		apiBase := strings.TrimRight(strings.TrimSpace(r.Config.GitHubAPIURL), "/")
		if apiBase == "" || apiBase == DefaultGitHubAPIURL {
			return "", fmt.Errorf("repository host %q requires an explicit GitHub API URL; refusing to send SCM token to %s", host, DefaultGitHubAPIURL)
		}
	}
	return r.createGitHubPullRequest(ctx, scmToken, repoPath, baseBranch, title, body)
}

// createGitHubPullRequest creates a GitHub Pull Request or looks up an existing open PR on HTTP 422.
func (r *Runner) createGitHubPullRequest(ctx context.Context, scmToken, repoPath, baseBranch, title, body string) (string, error) {
	apiBase := strings.TrimRight(strings.TrimSpace(r.Config.GitHubAPIURL), "/")
	if apiBase == "" || apiBase == DefaultGitHubAPIURL {
		host, _, err := parseRepositoryCoordinates(r.Config.RepoURL)
		if err != nil {
			return "", err
		}
		if !strings.EqualFold(host, "github.com") {
			return "", fmt.Errorf("GitHub API URL must be set explicitly for host %q", host)
		}
		apiBase = DefaultGitHubAPIURL
	}

	payload := map[string]any{
		"title": title,
		"head":  r.Config.WorkingBranch,
		"base":  baseBranch,
		"body":  body,
		"draft": r.Config.DraftPR,
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal GitHub PR request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/repos/%s/pulls", apiBase, repoPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return "", fmt.Errorf("create GitHub PR request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+scmToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("post GitHub PR: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		var prResp struct {
			HTMLURL string `json:"html_url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&prResp); err != nil {
			return "", fmt.Errorf("decode GitHub PR response: %w", err)
		}
		return strings.TrimSpace(prResp.HTMLURL), nil
	}

	// If a PR already exists for this branch (422 Unprocessable Entity), look it up idempotently.
	if resp.StatusCode == http.StatusUnprocessableEntity {
		owner := strings.SplitN(repoPath, "/", 2)[0]
		q := url.Values{}
		q.Set("head", fmt.Sprintf("%s:%s", owner, r.Config.WorkingBranch))
		q.Set("base", baseBranch)
		q.Set("state", "open")
		listReq, listErr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+q.Encode(), nil)
		if listErr == nil {
			listReq.Header.Set("Authorization", "Bearer "+scmToken)
			listReq.Header.Set("Accept", "application/vnd.github+json")
			if listResp, doErr := r.httpClient().Do(listReq); doErr == nil {
				defer func() { _ = listResp.Body.Close() }()
				if listResp.StatusCode == http.StatusOK {
					var existing []struct {
						HTMLURL string `json:"html_url"`
					}
					if json.NewDecoder(listResp.Body).Decode(&existing) == nil && len(existing) > 0 && strings.TrimSpace(existing[0].HTMLURL) != "" {
						return strings.TrimSpace(existing[0].HTMLURL), nil
					}
				}
			}
		}
	}

	errData, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return "", fmt.Errorf("GitHub PR creation returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errData)))
}

// createGitLabMergeRequest creates a GitLab Merge Request or looks up an existing opened MR on HTTP 409/422.
func (r *Runner) createGitLabMergeRequest(ctx context.Context, scmToken, repoPath, baseBranch, title, body string) (string, error) {
	apiBase := strings.TrimRight(strings.TrimSpace(r.Config.GitLabAPIURL), "/")
	if apiBase == "" || apiBase == DefaultGitLabAPIURL {
		host, _, err := parseRepositoryCoordinates(r.Config.RepoURL)
		if err != nil {
			return "", err
		}
		if !strings.EqualFold(host, "gitlab.com") {
			return "", fmt.Errorf("GitLab API URL must be set explicitly for host %q", host)
		}
		apiBase = DefaultGitLabAPIURL
	}

	mrTitle := title
	if r.Config.DraftPR && !strings.HasPrefix(strings.ToLower(mrTitle), "draft:") {
		mrTitle = "Draft: " + mrTitle
	}
	if runes := []rune(mrTitle); len(runes) > 255 {
		mrTitle = string(runes[:255])
	}

	payload := map[string]any{
		"source_branch": r.Config.WorkingBranch,
		"target_branch": baseBranch,
		"title":         mrTitle,
		"description":   body,
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal GitLab MR request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests", apiBase, url.PathEscape(repoPath))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return "", fmt.Errorf("create GitLab MR request: %w", err)
	}
	req.Header.Set("PRIVATE-TOKEN", scmToken)
	req.Header.Set("Authorization", "Bearer "+scmToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("post GitLab MR: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		var mrResp struct {
			WebURL string `json:"web_url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&mrResp); err != nil {
			return "", fmt.Errorf("decode GitLab MR response: %w", err)
		}
		return strings.TrimSpace(mrResp.WebURL), nil
	}

	// If an open MR already exists for this source/target branch (409 Conflict or 422 Unprocessable Entity), look it up idempotently.
	if resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusUnprocessableEntity {
		q := url.Values{}
		q.Set("source_branch", r.Config.WorkingBranch)
		q.Set("target_branch", baseBranch)
		q.Set("state", "opened")
		listReq, listErr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+q.Encode(), nil)
		if listErr == nil {
			listReq.Header.Set("PRIVATE-TOKEN", scmToken)
			listReq.Header.Set("Authorization", "Bearer "+scmToken)
			if listResp, doErr := r.httpClient().Do(listReq); doErr == nil {
				defer func() { _ = listResp.Body.Close() }()
				if listResp.StatusCode == http.StatusOK {
					var existing []struct {
						WebURL string `json:"web_url"`
					}
					if json.NewDecoder(listResp.Body).Decode(&existing) == nil && len(existing) > 0 && strings.TrimSpace(existing[0].WebURL) != "" {
						return strings.TrimSpace(existing[0].WebURL), nil
					}
				}
			}
		}
	}

	errData, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return "", fmt.Errorf("GitLab MR creation returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errData)))
}

// ensureGitExcludeGuidance appends guidance file patterns to .git/info/exclude when a .git directory exists
// so live steering instructions are never staged by git add -A.
func ensureGitExcludeGuidance(workspaceDir string) {
	gitDir := filepath.Join(workspaceDir, ".git")
	info, err := os.Stat(gitDir)
	if err != nil || !info.IsDir() {
		return
	}
	infoDir := filepath.Join(gitDir, "info")
	_ = os.MkdirAll(infoDir, 0755)
	excludePath := filepath.Join(infoDir, "exclude")
	existing, _ := os.ReadFile(excludePath)
	content := string(existing)
	if !strings.Contains(content, ".diverge-guidance.md") {
		if len(content) > 0 && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		content += ".diverge-guidance.md\n.diverge/guidance.md\n"
		_ = os.WriteFile(excludePath, []byte(content), 0600)
	}
}

// CheckPreviewHealth probes the ephemeral preview URL (if configured) with the Diverge isolation header.
func (r *Runner) CheckPreviewHealth(ctx context.Context) error {
	if r.Config == nil || r.Config.PreviewURL == "" {
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Config.PreviewURL, nil)
	if err != nil {
		return fmt.Errorf("create preview health request: %w", err)
	}
	req.Header.Set("Accept", "application/json, text/html")
	if r.Config.PreviewHeaderKey != "" && r.Config.PreviewHeaderValue != "" {
		req.Header.Set(r.Config.PreviewHeaderKey, r.Config.PreviewHeaderValue)
	}

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("preview health request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return nil
	}
	return fmt.Errorf("preview health check returned HTTP %d", resp.StatusCode)
}

// Run executes the end-to-end autonomous agent workflow: token resolution (in internal mode),
// repository fetch (git clone or signed tarball), iterative execution + verification, and
// either git commit/push or signed URL patch.diff + builder_meta.json upload.
func (r *Runner) Run(ctx context.Context) (*RunResult, error) {
	if r.Config == nil {
		return nil, errors.New("runner config is nil")
	}
	// Defensively scrub CONVERGE_TOOLSHED_TOKEN from process env even if Config was not loaded via LoadConfigFromEnv.
	_ = os.Unsetenv("CONVERGE_TOOLSHED_TOKEN")
	r.runID = ""
	r.baselineRef = ""
	startTime := time.Now()
	isExternal := r.Config.OrchestrationMode == "external"
	pushNone := r.Config.PushMode == "none"

	var token string
	if !isExternal {
		var err error
		token, err = r.ResolveToken()
		if err != nil {
			return nil, err
		}
	}

	exec := r.executor()

	if pushNone {
		r.logf("downloading baseline tarball from signed URL into %s", r.Config.WorkspaceDir)
		if err := r.prepareTarballWorkspace(ctx, exec); err != nil {
			prepErr := fmt.Errorf("prepare tarball workspace: %w", err)
			r.recordPushNoneFailure(ctx, 0, startTime, UsageSummary{}, prepErr)
			return nil, prepErr
		}
	} else {
		r.logf("cloning repository %s (branch %s) into %s", r.Config.RepoURL, r.Config.BaseBranch, r.Config.WorkspaceDir)
		if _, err := exec.Run(ctx, "", nil, "git", "clone", "--depth=50", "--branch", r.Config.BaseBranch, r.Config.RepoURL, r.Config.WorkspaceDir); err != nil {
			return nil, fmt.Errorf("git clone: %w", err)
		}

		r.logf("checking out working branch %s", r.Config.WorkingBranch)
		if _, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "checkout", "-B", r.Config.WorkingBranch); err != nil {
			return nil, fmt.Errorf("git checkout working branch: %w", err)
		}
	}

	var (
		lastTokens  int64
		lastCost    float64
		lastFailure string
		totalUsage  UsageSummary
	)

	maxIter := r.Config.MaxIterations
	if maxIter <= 0 {
		maxIter = 1
	}

	for iter := 1; iter <= maxIter; iter++ {
		if ctx.Err() != nil {
			return r.handleInterrupt(exec, iter-1)
		}
		r.logf("starting iteration %d/%d", iter, maxIter)
		r.emitProgress(ctx, progressEvent{
			EventType: "turn_started",
			Turn:      iter,
		})

		failedResult := func() *RunResult {
			return &RunResult{
				Succeeded:       false,
				Iterations:      iter,
				WorkingBranch:   r.Config.WorkingBranch,
				TotalTokensUsed: lastTokens,
				TotalCostUSD:    lastCost,
			}
		}

		if !isExternal {
			if latestToken, tokErr := r.ResolveToken(); tokErr == nil && latestToken != "" {
				token = latestToken
			}

			meterResp, err := r.ReportUsageForIteration(ctx, iter, token, r.Config.Model, r.Config.TokensPerIteration, r.Config.CostPerIterationUSD)
			if meterResp != nil {
				lastTokens = meterResp.TotalTokensUsed
				lastCost = meterResp.TotalCostUSD
				if meterResp.MaxIterations > 0 {
					r.Config.MaxIterations = int(meterResp.MaxIterations)
					maxIter = r.Config.MaxIterations
				}
				if strings.TrimSpace(meterResp.PreviewURL) != "" {
					r.Config.PreviewURL = strings.TrimSpace(meterResp.PreviewURL)
				}
				if liveGuidance := strings.TrimSpace(meterResp.Guidance); liveGuidance != "" {
					r.Config.Guidance = liveGuidance
					if r.Config.WorkspaceDir != "" {
						ensureGitExcludeGuidance(r.Config.WorkspaceDir)
						_ = os.WriteFile(filepath.Join(r.Config.WorkspaceDir, ".diverge-guidance.md"), []byte(liveGuidance+"\n"), 0600)
						divergeDir := filepath.Join(r.Config.WorkspaceDir, ".diverge")
						if mkErr := os.MkdirAll(divergeDir, 0755); mkErr == nil {
							_ = os.WriteFile(filepath.Join(divergeDir, "guidance.md"), []byte(liveGuidance+"\n"), 0600)
						}
					}
				}
			}
			if err != nil {
				if ctx.Err() != nil {
					return r.handleInterrupt(exec, iter-1)
				}
				if pushNone {
					r.recordPushNoneFailure(ctx, iter, startTime, totalUsage, err)
				}
				return failedResult(), err
			}
		}

		useDriver := r.Config.AgentDriver != "" && !r.Config.CodemodOnly
		if useDriver || r.Config.AgentCommand != "" {
			agentEnv := []string{
				fmt.Sprintf("DIVERGE_ITERATION=%d", iter),
				fmt.Sprintf("DIVERGE_OBJECTIVE=%s", r.Config.Objective),
				fmt.Sprintf("DIVERGE_PREVIEW_URL=%s", r.Config.PreviewURL),
				fmt.Sprintf("DIVERGE_PREVIEW_HEADER_KEY=%s", r.Config.PreviewHeaderKey),
				fmt.Sprintf("DIVERGE_PREVIEW_HEADER_VALUE=%s", r.Config.PreviewHeaderValue),
			}
			if !isExternal {
				agentEnv = append(agentEnv, fmt.Sprintf("DIVERGE_MCP_URL=%s", r.Config.MCPURL))
			}
			if pushNone {
				// Shadow any ambient SCM credentials, URLs, or Git config overrides in subprocess environment.
				agentEnv = append(agentEnv, noPushSanitizedEnv()...)
				if !r.Config.CodemodOnly {
					agentEnv = append(agentEnv, driverEgressEnv(r.Config)...)
				}
			} else {
				agentEnv = append(agentEnv, "CONVERGE_TOOLSHED_TOKEN=")
			}
			_ = os.Unsetenv("CONVERGE_TOOLSHED_TOKEN")
			if isExternal {
				agentEnv = append(agentEnv, "DIVERGE_MACAROON_TOKEN=")
			}
			if lastFailure != "" {
				agentEnv = append(agentEnv, fmt.Sprintf("DIVERGE_LAST_FAILURE=%s", lastFailure))
			}
			if r.Config.Guidance != "" {
				agentEnv = append(agentEnv, fmt.Sprintf("DIVERGE_GUIDANCE=%s", r.Config.Guidance))
			}

			if !r.Config.CodemodOnly {
				drv := strings.ToLower(strings.TrimSpace(r.Config.AgentDriver))
				if drv == "" || drv == "agy" {
					if stageErr := r.stageToolshedMCPConfig(); stageErr != nil {
						if pushNone {
							r.recordPushNoneFailure(ctx, iter, startTime, totalUsage, stageErr)
						}
						return failedResult(), stageErr
					}
				}
			}

			if useDriver {
				prompt := buildDriverPrompt(r.Config.AgentCommand, r.Config.Objective, r.Config.Guidance, lastFailure)
				argv, drvErr := BuildDriverInvocation(r.Config.AgentDriver, r.Config.Model, prompt)
				if drvErr != nil {
					if pushNone {
						r.recordPushNoneFailure(ctx, iter, startTime, totalUsage, drvErr)
					}
					return failedResult(), drvErr
				}
				out, err := exec.Run(ctx, r.Config.WorkspaceDir, agentEnv, argv[0], argv[1:]...)
				if u, parseErr := ParseStreamJSONUsage(strings.NewReader(out)); parseErr == nil {
					totalUsage.Add(u)
					if u.InputTokens > 0 || u.OutputTokens > 0 {
						r.emitProgress(ctx, progressEvent{
							EventType:      "budget_update",
							Turn:           iter,
							InputTokens:    u.InputTokens,
							OutputTokens:   u.OutputTokens,
							CacheReadRatio: computeCacheReadRatio(u),
						})
					}
				}
				// A failure already carries the output in its error.
				if err == nil || ctx.Err() != nil {
					r.logTranscript(out, token)
				}
				if err != nil {
					if ctx.Err() != nil {
						return r.handleInterrupt(exec, iter)
					}
					err = r.redactError(err, token)
					runErr := fmt.Errorf("agent driver %s failed on iteration %d: %w", r.Config.AgentDriver, iter, err)
					if pushNone {
						r.recordPushNoneFailure(ctx, iter, startTime, totalUsage, runErr)
					}
					return failedResult(), runErr
				}
			} else {
				if _, err := exec.Run(ctx, r.Config.WorkspaceDir, agentEnv, "sh", "-c", r.Config.AgentCommand); err != nil {
					if ctx.Err() != nil {
						return r.handleInterrupt(exec, iter)
					}
					err = r.redactError(err, token)
					runErr := fmt.Errorf("agent command failed on iteration %d: %w", iter, err)
					if pushNone {
						r.recordPushNoneFailure(ctx, iter, startTime, totalUsage, runErr)
					}
					return failedResult(), runErr
				}
			}
		}

		if r.Config.ProgressSinkURL != "" && r.Config.EgressToken != "" {
			statusCtx, statusCancel := context.WithTimeout(ctx, progressHTTPTimeout)
			statusOut, statusErr := exec.Run(statusCtx, r.Config.WorkspaceDir, nil, "git", "status", "--porcelain")
			statusCancel()
			if statusErr == nil {
				r.emitProgress(ctx, progressEvent{
					EventType:         "files_touched",
					Turn:              iter,
					FilesTouchedCount: countPorcelainLines(statusOut),
				})
			}
		}

		if err := r.CheckPreviewHealth(ctx); err != nil {
			if ctx.Err() != nil {
				return r.handleInterrupt(exec, iter)
			}
			lastFailure = err.Error()
			r.logf("iteration %d preview health check failed: %v", iter, err)
			continue
		}

		if r.Config.VerifyCommand != "" {
			verifyEnv := []string{
				fmt.Sprintf("DIVERGE_PREVIEW_URL=%s", r.Config.PreviewURL),
				fmt.Sprintf("DIVERGE_PREVIEW_HEADER_KEY=%s", r.Config.PreviewHeaderKey),
				fmt.Sprintf("DIVERGE_PREVIEW_HEADER_VALUE=%s", r.Config.PreviewHeaderValue),
			}
			if pushNone {
				verifyEnv = append(verifyEnv, noPushSanitizedEnv()...)
			}
			verifyOut, err := exec.Run(ctx, r.Config.WorkspaceDir, verifyEnv, "sh", "-c", r.Config.VerifyCommand)
			if err != nil && ctx.Err() != nil {
				return r.handleInterrupt(exec, iter)
			}
			exitCode := extractExitCode(err)
			r.emitProgress(ctx, progressEvent{
				EventType:    "test_completed",
				Turn:         iter,
				CommandClass: classifyVerifyCommand(r.Config.VerifyCommand),
				ExitCode:     &exitCode,
			})
			if err != nil {
				lastFailure = strings.TrimSpace(verifyOut)
				if lastFailure == "" {
					lastFailure = err.Error()
				}
				r.logf("iteration %d verification failed: %v", iter, err)
				continue
			}
		}

		if pushNone {
			committed, patchSHA, metaSHA, err := r.publishPatchArtifacts(ctx, exec, iter, startTime, totalUsage)
			if err != nil {
				if ctx.Err() != nil {
					return r.handleInterrupt(exec, iter)
				}
				r.writeTerminationRecord(TerminationRecord{
					ExitCode:    1,
					PatchSHA256: patchSHA,
					MetaSHA256:  metaSHA,
					Error:       err.Error(),
				})
				return failedResult(), err
			}
			r.writeTerminationRecord(TerminationRecord{
				ExitCode:    0,
				PatchSHA256: patchSHA,
				MetaSHA256:  metaSHA,
			})
			return &RunResult{
				Succeeded:       true,
				Iterations:      iter,
				Committed:       committed,
				WorkingBranch:   r.Config.WorkingBranch,
				PatchSHA256:     patchSHA,
				MetaSHA256:      metaSHA,
				TotalTokensUsed: lastTokens,
				TotalCostUSD:    lastCost,
			}, nil
		}

		statusRaw, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "status", "--porcelain")
		if err != nil {
			return failedResult(), fmt.Errorf("git status: %w", err)
		}

		statusOut := strings.TrimSpace(statusRaw)
		var prURL string
		if statusOut != "" {
			if _, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "add", "-A"); err != nil {
				return failedResult(), fmt.Errorf("git add: %w", err)
			}
			commitMsg := fmt.Sprintf("fix(%s): %s", r.Config.TaskName, r.Config.Objective)
			if _, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "commit", "-m", commitMsg); err != nil {
				return failedResult(), fmt.Errorf("git commit: %w", err)
			}
			if _, err := exec.Run(ctx, r.Config.WorkspaceDir, r.gitHTTPAuthEnv(), "git", "push", "-u", "origin", r.Config.WorkingBranch); err != nil {
				return failedResult(), fmt.Errorf("git push: %w", err)
			}

			createdPRURL, prErr := r.CreatePullRequest(ctx)
			if prErr != nil {
				r.logf("warning: failed to create pull request: %v", prErr)
			} else if createdPRURL != "" {
				prURL = createdPRURL
				r.logf("created pull request: %s", prURL)
				reportToken := token
				if !isExternal {
					if latestToken, tokErr := r.ResolveToken(); tokErr == nil && latestToken != "" {
						reportToken = latestToken
					}
					var reportErr error
					for attempt := 1; attempt <= 3; attempt++ {
						if attempt > 1 {
							if latestToken, tokErr := r.ResolveToken(); tokErr == nil && latestToken != "" {
								reportToken = latestToken
							}
						}
						if _, reportErr = r.ReportPullRequest(ctx, iter, reportToken, prURL); reportErr == nil {
							break
						}
					}
					if reportErr != nil {
						r.logf("warning: failed to report pull request URL to metering server: %v", reportErr)
					}
				}
			}
		}

		return &RunResult{
			Succeeded:       true,
			Iterations:      iter,
			Committed:       statusOut != "",
			WorkingBranch:   r.Config.WorkingBranch,
			PRURL:           prURL,
			TotalTokensUsed: lastTokens,
			TotalCostUSD:    lastCost,
		}, nil
	}

	if pushNone {
		failMsg := firstNonEmpty(lastFailure, ErrMaxIterationsReached.Error())
		r.recordPushNoneFailure(ctx, maxIter, startTime, totalUsage, errors.New(failMsg))
	}

	return &RunResult{
		Succeeded:       false,
		Iterations:      maxIter,
		WorkingBranch:   r.Config.WorkingBranch,
		TotalTokensUsed: lastTokens,
		TotalCostUSD:    lastCost,
	}, ErrMaxIterationsReached
}

func (r *Runner) prepareTarballWorkspace(ctx context.Context, exec CommandExecutor) error {
	if r.Config.WorkspaceDir == "" {
		return errors.New("workspace dir is required")
	}
	if err := os.MkdirAll(r.Config.WorkspaceDir, 0755); err != nil {
		return fmt.Errorf("create workspace dir: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Config.TarballURL, nil)
	if err != nil {
		return fmt.Errorf("build tarball request: %w", err)
	}
	resp, err := r.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("download tarball: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("tarball download returned HTTP %d", resp.StatusCode)
	}
	if err := unpackTarGzSafely(io.LimitReader(resp.Body, maxTarballBytes+1), r.Config.WorkspaceDir); err != nil {
		return err
	}

	if _, err := os.Stat(filepath.Join(r.Config.WorkspaceDir, ".git")); os.IsNotExist(err) {
		if _, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "init"); err != nil {
			return fmt.Errorf("git init baseline: %w", err)
		}
		if _, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "add", "-A"); err != nil {
			return fmt.Errorf("git add baseline: %w", err)
		}
		baselineEnv := []string{
			"GIT_AUTHOR_NAME=Diverge Baseline",
			"GIT_AUTHOR_EMAIL=baseline@divergedev.com",
			"GIT_COMMITTER_NAME=Diverge Baseline",
			"GIT_COMMITTER_EMAIL=baseline@divergedev.com",
		}
		if _, err := exec.Run(ctx, r.Config.WorkspaceDir, baselineEnv, "git", "commit", "--allow-empty", "-m", "baseline"); err != nil {
			return fmt.Errorf("git commit baseline: %w", err)
		}
	}
	if _, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "update-ref", "refs/diverge/baseline", "HEAD"); err != nil {
		return fmt.Errorf("record baseline ref: %w", err)
	}
	r.baselineRef = "refs/diverge/baseline"
	return nil
}

func noPushSanitizedEnv() []string {
	env := []string{
		"DIVERGE_SCM_TOKEN=",
		"DIVERGE_TARBALL_URL=",
		"DIVERGE_UPLOAD_PATCH_URL=",
		"DIVERGE_UPLOAD_META_URL=",
		"DIVERGE_UPLOAD_CHECKPOINT_URL=",
		"DIVERGE_SECRETS_DIR=",
		"DIVERGE_EGRESS_TOKEN=",
		"CONVERGE_EGRESS_TOKEN=",
		"CONVERGE_TOOLSHED_TOKEN=",
		"GITHUB_TOKEN=",
		"GITLAB_TOKEN=",
		"OPENAI_API_KEY=",
		"ANTHROPIC_API_KEY=",
		"GEMINI_API_KEY=",
		"GOOGLE_API_KEY=",
		"HTTP_PROXY=",
		"HTTPS_PROXY=",
		"http_proxy=",
		"https_proxy=",
		"GIT_CONFIG_COUNT=0",
		"GIT_CONFIG_PARAMETERS=",
		"GIT_ASKPASS=",
		"GIT_SSH_COMMAND=",
		"GIT_TERMINAL_PROMPT=0",
	}
	blockedPrefixes := []string{
		"GIT_CONFIG_KEY_",
		"GIT_CONFIG_VALUE_",
		"AWS_",
		"GOOGLE_",
		"GCP_",
		"GITLAB_",
		"GITHUB_",
	}
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		for _, pref := range blockedPrefixes {
			if strings.HasPrefix(upper, pref) {
				env = append(env, key+"=")
				break
			}
		}
	}
	return env
}

func egressProxyEndpoint(base, suffix string) string {
	if base == "" {
		return ""
	}
	if strings.HasSuffix(base, suffix) {
		return base
	}
	return base + suffix
}

func driverEgressEnv(cfg *Config) []string {
	if cfg == nil || cfg.CodemodOnly {
		return nil
	}
	var env []string
	egressBase := strings.TrimRight(strings.TrimSpace(cfg.EgressURL), "/")
	if egressBase != "" {
		env = append(env, "CONVERGE_EGRESS_URL="+egressBase)
	}
	if cfg.EgressToken != "" {
		env = append(env, "CONVERGE_EGRESS_TOKEN="+cfg.EgressToken)
	}
	switch strings.ToLower(strings.TrimSpace(cfg.AgentDriver)) {
	case "", "agy":
		if u := egressProxyEndpoint(egressBase, "/proxy/google"); u != "" {
			env = append(env, "GOOGLE_GEMINI_BASE_URL="+u)
		}
		if cfg.EgressToken != "" {
			env = append(env, "GEMINI_API_KEY="+cfg.EgressToken)
		}
	case "claude":
		if u := egressProxyEndpoint(egressBase, "/proxy/anthropic"); u != "" {
			env = append(env, "ANTHROPIC_BASE_URL="+u)
		}
		if cfg.EgressToken != "" {
			env = append(env, "ANTHROPIC_API_KEY="+cfg.EgressToken)
		}
	case "opencode":
		m := strings.ToLower(strings.TrimSpace(cfg.Model))
		switch {
		case strings.HasPrefix(m, "anthropic/") || strings.Contains(m, "claude"):
			if u := egressProxyEndpoint(egressBase, "/proxy/anthropic"); u != "" {
				env = append(env, "ANTHROPIC_BASE_URL="+u)
			}
			if cfg.EgressToken != "" {
				env = append(env, "ANTHROPIC_API_KEY="+cfg.EgressToken)
			}
		case strings.HasPrefix(m, "google/") || strings.Contains(m, "gemini"):
			if u := egressProxyEndpoint(egressBase, "/proxy/google"); u != "" {
				env = append(env, "GOOGLE_GEMINI_BASE_URL="+u)
			}
			if cfg.EgressToken != "" {
				env = append(env,
					"GEMINI_API_KEY="+cfg.EgressToken,
					"GOOGLE_GENERATIVE_AI_API_KEY="+cfg.EgressToken,
				)
			}
		default:
			if u := egressProxyEndpoint(egressBase, "/proxy/openai"); u != "" {
				env = append(env, "OPENAI_BASE_URL="+u)
			}
			if cfg.EgressToken != "" {
				env = append(env, "OPENAI_API_KEY="+cfg.EgressToken)
			}
		}
	}
	return env
}

func buildDriverPrompt(agentCmd, objective, guidance, lastFailure string) string {
	var b strings.Builder
	b.WriteString(firstNonEmpty(agentCmd, objective))
	if g := strings.TrimSpace(guidance); g != "" {
		b.WriteString("\n\nGuidance:\n")
		b.WriteString(g)
	}
	if lf := strings.TrimSpace(lastFailure); lf != "" {
		b.WriteString("\n\nPrevious verification failure:\n")
		b.WriteString(lf)
	}
	return b.String()
}

func unpackTarGzSafely(r io.Reader, destDir string) error {
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	cleanDest, err := filepath.Abs(destDir)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		cleanName := filepath.Clean(hdr.Name)
		if cleanName == "." || cleanName == "" {
			continue
		}
		if !filepath.IsLocal(cleanName) {
			return fmt.Errorf("tar entry %q escapes destination", hdr.Name)
		}
		target := filepath.Join(cleanDest, cleanName)
		if target != cleanDest && !strings.HasPrefix(target, cleanDest+string(filepath.Separator)) {
			return fmt.Errorf("tar entry %q resolved outside workspace", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return fmt.Errorf("mkdir %q: %w", cleanName, err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return fmt.Errorf("mkdir parent for %q: %w", cleanName, err)
			}
			mode := os.FileMode(hdr.Mode) & os.ModePerm
			if mode == 0 {
				mode = 0644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return fmt.Errorf("open unpacked file %q: %w", cleanName, err)
			}
			n, copyErr := io.Copy(f, io.LimitReader(tr, maxUnpackedFileBytes+1))
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("write unpacked file %q: %w", cleanName, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close unpacked file %q: %w", cleanName, closeErr)
			}
			if n > maxUnpackedFileBytes {
				return fmt.Errorf("unpacked file %q exceeds %d bytes", cleanName, maxUnpackedFileBytes)
			}
		case tar.TypeXHeader, tar.TypeXGlobalHeader:
			continue
		default:
			return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}
	return nil
}

func (r *Runner) publishPatchArtifacts(ctx context.Context, exec CommandExecutor, iter int, startTime time.Time, totalUsage UsageSummary) (bool, string, string, error) {
	if _, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "add", "-N", "."); err != nil {
		return false, "", "", fmt.Errorf("git add -N: %w", err)
	}
	baseRef := r.baselineRef
	if baseRef == "" {
		baseRef = "HEAD"
	}
	patchOut, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "diff", "--binary", baseRef)
	if err != nil {
		return false, "", "", fmt.Errorf("git diff: %w", err)
	}
	changedRaw, err := exec.Run(ctx, r.Config.WorkspaceDir, nil, "git", "diff", "--name-only", "-z", baseRef)
	if err != nil {
		return false, "", "", fmt.Errorf("git diff --name-only: %w", err)
	}
	var changedFiles []string
	for _, entry := range strings.Split(changedRaw, "\x00") {
		if entry != "" {
			changedFiles = append(changedFiles, entry)
		}
	}

	patchBytes := []byte(patchOut)
	sum := sha256.Sum256(patchBytes)
	patchSHA := hex.EncodeToString(sum[:])

	outDir := r.Config.OutDir
	if outDir == "" {
		outDir = DefaultOutDir
	}
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return false, patchSHA, "", fmt.Errorf("create output dir %q: %w", outDir, err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "patch.diff"), patchBytes, 0600); err != nil {
		return false, patchSHA, "", fmt.Errorf("write patch.diff: %w", err)
	}
	if err := r.putSignedURL(ctx, r.Config.UploadPatchURL, "text/x-diff", patchBytes); err != nil {
		return false, patchSHA, "", fmt.Errorf("upload patch.diff: %w", err)
	}

	var usagePtr *UsageSummary
	if !totalUsage.IsZero() {
		uCopy := totalUsage
		usagePtr = &uCopy
	}
	meta := BuilderMeta{
		TaskName:     r.Config.TaskName,
		RunID:        r.Config.RunID,
		BaseSHA:      r.Config.BaseSHA,
		Driver:       r.Config.AgentDriver,
		Model:        r.Config.Model,
		CodemodOnly:  r.Config.CodemodOnly,
		ExitCode:     0,
		VerifyPassed: true,
		Iterations:   iter,
		DurationMS:   time.Since(startTime).Milliseconds(),
		DiffBytes:    len(patchBytes),
		ChangedFiles: changedFiles,
		PatchSHA256:  patchSHA,
		Usage:        usagePtr,
	}
	metaSHA, err := r.uploadBuilderMeta(ctx, meta)
	if err != nil {
		return len(patchBytes) > 0, patchSHA, metaSHA, err
	}
	return len(patchBytes) > 0, patchSHA, metaSHA, nil
}

func (r *Runner) recordPushNoneFailure(ctx context.Context, iter int, startTime time.Time, totalUsage UsageSummary, err error) {
	if r == nil || r.Config == nil || err == nil {
		return
	}
	var usagePtr *UsageSummary
	if !totalUsage.IsZero() {
		uCopy := totalUsage
		usagePtr = &uCopy
	}
	metaSHA, _ := r.uploadBuilderMeta(ctx, BuilderMeta{
		TaskName:    r.Config.TaskName,
		RunID:       r.Config.RunID,
		BaseSHA:     r.Config.BaseSHA,
		Driver:      r.Config.AgentDriver,
		Model:       r.Config.Model,
		CodemodOnly: r.Config.CodemodOnly,
		ExitCode:    1,
		Iterations:  iter,
		DurationMS:  time.Since(startTime).Milliseconds(),
		Usage:       usagePtr,
		Error:       err.Error(),
	})
	r.writeTerminationRecord(TerminationRecord{
		ExitCode:   1,
		MetaSHA256: metaSHA,
		Error:      err.Error(),
	})
}

func (r *Runner) uploadBuilderMeta(ctx context.Context, meta BuilderMeta) (string, error) {
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal builder_meta.json: %w", err)
	}
	sum := sha256.Sum256(metaBytes)
	metaSHA := hex.EncodeToString(sum[:])
	outDir := r.Config.OutDir
	if outDir == "" {
		outDir = DefaultOutDir
	}
	if mkErr := os.MkdirAll(outDir, 0755); mkErr == nil {
		_ = os.WriteFile(filepath.Join(outDir, "builder_meta.json"), metaBytes, 0600)
	}
	if strings.TrimSpace(r.Config.UploadMetaURL) == "" {
		return metaSHA, nil
	}
	if err := r.putSignedURL(ctx, r.Config.UploadMetaURL, "application/json", metaBytes); err != nil {
		return metaSHA, fmt.Errorf("upload builder_meta.json: %w", err)
	}
	return metaSHA, nil
}

func (r *Runner) handleInterrupt(exec CommandExecutor, iter int) (*RunResult, error) {
	chkCtx, cancel := context.WithTimeout(context.Background(), checkpointGraceTimeout)
	defer cancel()

	var (
		checkpointSHA string
		diffBytes     int
		chkErrMsg     string
	)
	pushNone := r.Config != nil && r.Config.PushMode == "none"
	chkURL := ""
	if r.Config != nil {
		chkURL = strings.TrimSpace(r.Config.UploadCheckpointURL)
	}

	if pushNone && chkURL != "" && r.Config.WorkspaceDir != "" {
		if info, statErr := os.Stat(filepath.Join(r.Config.WorkspaceDir, ".git")); statErr == nil && info.IsDir() {
			if _, err := exec.Run(chkCtx, r.Config.WorkspaceDir, nil, "git", "add", "-N", "."); err != nil {
				chkErrMsg = fmt.Sprintf("checkpoint git add -N: %v", err)
			} else {
				baseRef := r.baselineRef
				if baseRef == "" {
					baseRef = "HEAD"
				}
				patchBytes, overflow, err := captureBoundedCheckpointDiff(chkCtx, exec, r.Config.WorkspaceDir, baseRef, maxCheckpointPatchBytes)
				if err != nil {
					chkErrMsg = fmt.Sprintf("checkpoint git diff: %v", err)
				} else if overflow {
					chkErrMsg = fmt.Sprintf("checkpoint patch exceeds %d bytes", maxCheckpointPatchBytes)
				} else {
					diffBytes = len(patchBytes)
					sum := sha256.Sum256(patchBytes)
					sha := hex.EncodeToString(sum[:])

					outDir := r.Config.OutDir
					if outDir == "" {
						outDir = DefaultOutDir
					}
					if mkErr := os.MkdirAll(outDir, 0755); mkErr == nil {
						_ = os.WriteFile(filepath.Join(outDir, "wip.patch"), patchBytes, 0600)
					}
					if putErr := r.putSignedURL(chkCtx, chkURL, "text/x-diff", patchBytes); putErr != nil {
						chkErrMsg = fmt.Sprintf("upload wip.patch: %v", putErr)
					} else {
						checkpointSHA = sha
						r.emitProgress(chkCtx, progressEvent{
							EventType: "checkpoint_uploaded",
							Turn:      iter,
						})
					}
				}
			}
		}
	}

	r.writeTerminationRecord(TerminationRecord{
		ExitCode:         143,
		Interrupted:      true,
		CheckpointSHA256: checkpointSHA,
		DiffBytes:        diffBytes,
		Error:            chkErrMsg,
	})
	return &RunResult{
		Succeeded:        false,
		Interrupted:      true,
		CheckpointSHA256: checkpointSHA,
		Iterations:       iter,
		WorkingBranch:    r.Config.WorkingBranch,
	}, ErrInterrupted
}

type boundedDiscardBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedDiscardBuffer) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) <= rem {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func captureBoundedCheckpointDiff(ctx context.Context, cmdExec CommandExecutor, dir, baseRef string, maxBytes int) ([]byte, bool, error) {
	if _, isOS := cmdExec.(OSCommandExecutor); !isOS {
		out, err := cmdExec.Run(ctx, dir, nil, "git", "diff", "--binary", baseRef)
		if err != nil {
			return nil, false, err
		}
		if len(out) > maxBytes {
			return nil, true, nil
		}
		return []byte(out), false, nil
	}

	diffCtx, diffCancel := context.WithCancel(ctx)
	defer diffCancel()

	cmd := exec.CommandContext(diffCtx, "git", "diff", "--binary", baseRef)
	configureCommandProcessGroup(cmd)
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr := &boundedDiscardBuffer{max: 64 * 1024}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return nil, false, fmt.Errorf("start git diff: %w", err)
	}

	readDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-diffCtx.Done():
			_ = stdout.Close()
			cleanupCommandProcessGroup(cmd)
		case <-readDone:
		}
	}()

	patchBytes, readErr := io.ReadAll(io.LimitReader(stdout, int64(maxBytes)+1))
	close(readDone)
	<-watchDone

	overflow := len(patchBytes) > maxBytes
	if overflow {
		diffCancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		cleanupCommandProcessGroup(cmd)
		return nil, true, nil
	}

	waitErr := cmd.Wait()
	if diffCtx.Err() != nil {
		cleanupCommandProcessGroup(cmd)
		return nil, false, fmt.Errorf("git diff canceled: %w", diffCtx.Err())
	}
	if readErr != nil {
		return nil, false, fmt.Errorf("read git diff: %w", readErr)
	}
	if waitErr != nil {
		return nil, false, fmt.Errorf("git diff failed: %w (stderr: %s)", waitErr, strings.TrimSpace(stderr.buf.String()))
	}
	return patchBytes, false, nil
}

func (r *Runner) writeTerminationRecord(rec TerminationRecord) {
	if r == nil || r.Config == nil {
		return
	}
	termPath := strings.TrimSpace(r.Config.TerminationLog)
	if termPath == "" {
		return
	}
	if len(rec.Error) > maxTerminationErrorBytes {
		rec.Error = strings.TrimSpace(rec.Error[:maxTerminationErrorBytes-3]) + "..."
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = os.WriteFile(termPath, raw, 0600)
}

func (r *Runner) putSignedURL(ctx context.Context, signedURL, contentType string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, signedURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("create PUT request: %w", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.ContentLength = int64(len(data))
	resp, err := r.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("PUT returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

type toolshedMCPServer struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

func resolveHomeDir() (string, error) {
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("resolve home directory for toolshed mcp config")
	}
	return strings.TrimSpace(home), nil
}

// stageToolshedMCPConfig writes $HOME/.gemini/config/mcp_config.json atomically (mode 0600,
// parent directory 0700) when ToolshedToken is configured. It never logs the token or file contents.
func (r *Runner) stageToolshedMCPConfig() error {
	if r == nil || r.Config == nil {
		return nil
	}
	token := strings.TrimSpace(r.Config.ToolshedToken)
	if token == "" {
		return nil
	}
	mcpURL := strings.TrimSpace(r.Config.ToolshedMCPURL)
	if mcpURL == "" {
		mcpURL = DefaultToolshedMCPURL
	}
	homeDir, err := resolveHomeDir()
	if err != nil {
		return err
	}

	configDir := filepath.Join(homeDir, ".gemini", "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create gemini config dir: %w", err)
	}
	if err := os.Chmod(configDir, 0o700); err != nil {
		return fmt.Errorf("chmod gemini config dir: %w", err)
	}

	targetPath := filepath.Join(configDir, "mcp_config.json")
	doc := map[string]any{}
	if existing, err := os.ReadFile(targetPath); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read existing toolshed mcp config: %w", err)
		}
	} else if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return fmt.Errorf("parse existing toolshed mcp config: %w", err)
		}
		if doc == nil {
			return errors.New("existing toolshed mcp config must be a JSON object")
		}
	}

	var servers map[string]any
	if rawServers, exists := doc["mcpServers"]; !exists || rawServers == nil {
		servers = map[string]any{}
	} else {
		parsed, ok := rawServers.(map[string]any)
		if !ok {
			return errors.New("existing toolshed mcp config mcpServers must be a JSON object")
		}
		servers = parsed
	}
	servers["toolshed"] = toolshedMCPServer{
		URL: mcpURL,
		Headers: map[string]string{
			"Authorization": "Bearer " + token,
		},
	}
	doc["mcpServers"] = servers

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("encode toolshed mcp config: %w", err)
	}

	tmpFile, err := os.CreateTemp(configDir, ".mcp_config.json.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp toolshed mcp config: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod toolshed mcp config: %w", err)
	}
	if _, err := tmpFile.Write(buf.Bytes()); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write toolshed mcp config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close toolshed mcp config: %w", err)
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("install toolshed mcp config: %w", err)
	}
	cleanup = false
	return nil
}

func resolveEnvOrSecretFile(getenv func(string) string, secretsDir, envKey, fileName string) string {
	if v := strings.TrimSpace(getenv(envKey)); v != "" {
		return v
	}
	if secretsDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(secretsDir, fileName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
