package verification

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/divergedev/diverge/internal/dlp"
)

// ProbeKind identifies an allowlisted verification probe.
// Arbitrary shell or exec kinds are rejected fail-closed.
type ProbeKind string

const (
	// ProbeKindHeisensim evaluates reliability/SLO simulation configs.
	ProbeKindHeisensim ProbeKind = "heisensim"
	// ProbeKindPlaywrightE2E runs browser end-to-end verification suites.
	ProbeKindPlaywrightE2E ProbeKind = "playwright-e2e"
	// ProbeKindHTTPProbe executes bounded HTTP/HTTPS availability and latency probes.
	ProbeKindHTTPProbe ProbeKind = "http-probe"
	// ProbeKindHookRetry retries failed migration or post-deploy hooks.
	ProbeKindHookRetry ProbeKind = "hook-retry"
)

const (
	// DefaultHTTPProbeRequests is the request count used when HTTPProbeConfig.Requests is 0.
	DefaultHTTPProbeRequests = 1
	// MaxHTTPProbeRequests is the maximum allowed request count per RunHTTPProbe invocation.
	MaxHTTPProbeRequests = 100
	// DefaultHTTPProbeTimeout is the per-request timeout used when HTTPProbeConfig.Timeout is 0.
	DefaultHTTPProbeTimeout = 5 * time.Second
	// MaxHTTPProbeTimeout is the maximum allowed per-request timeout.
	MaxHTTPProbeTimeout = 30 * time.Second
	// MaxAllowedRedirects is the maximum allowed redirect hops when explicitly configured.
	MaxAllowedRedirects = 5
	// DefaultMaxWakeRetries is the retry count used for waking interstitials when HTTPProbeConfig.MaxWakeRetries is 0.
	DefaultMaxWakeRetries = 5
	// MaxAllowedWakeRetries caps the retry count for waking interstitials.
	MaxAllowedWakeRetries = 10
	// DefaultWakeRetryAfter is the sleep duration used when Retry-After is absent or unparseable.
	DefaultWakeRetryAfter = 3 * time.Second
	// MinWakeRetryAfter is the minimum clamped sleep duration between waking retries.
	MinWakeRetryAfter = 1 * time.Second
	// MaxWakeRetryAfter is the maximum clamped sleep duration between waking retries.
	MaxWakeRetryAfter = 15 * time.Second
	// MaxFailureSummaryBytes caps DLP-redacted FailureSummary output to 1 KiB.
	MaxFailureSummaryBytes = 1024

	maxHeisensimConfigBytes = 64 * 1024
	maxHeisensimP99Ms       = 600_000 // 10 minutes
	maxHeisensimConsecErrs  = 100
	maxErrorBodyReadBytes   = 4096
)

var allowedProbeKinds = []ProbeKind{
	ProbeKindHeisensim,
	ProbeKindPlaywrightE2E,
	ProbeKindHTTPProbe,
	ProbeKindHookRetry,
}

// IsValid reports whether k is in the closed allowlist of verification probe kinds.
func (k ProbeKind) IsValid() bool {
	switch k {
	case ProbeKindHeisensim, ProbeKindPlaywrightE2E, ProbeKindHTTPProbe, ProbeKindHookRetry:
		return true
	default:
		return false
	}
}

// AllowedProbeKinds returns a copy of the closed allowlist of probe kinds.
func AllowedProbeKinds() []ProbeKind {
	return slices.Clone(allowedProbeKinds)
}

// ParseProbeKind normalizes raw and validates it against the closed probe allowlist.
func ParseProbeKind(raw string) (ProbeKind, error) {
	k := ProbeKind(strings.ToLower(strings.TrimSpace(raw)))
	if !k.IsValid() {
		return "", fmt.Errorf("disallowed probe kind %q (allowed: %s, %s, %s, %s)",
			raw, ProbeKindHeisensim, ProbeKindPlaywrightE2E, ProbeKindHTTPProbe, ProbeKindHookRetry)
	}
	return k, nil
}

// HeisensimSLO defines availability, p99 latency, and consecutive error thresholds
// for verification probes.
type HeisensimSLO struct {
	MinAvailabilityPct   float64 `json:"minAvailabilityPct"`
	MaxP99Ms             int64   `json:"maxP99Ms"`
	MaxConsecutiveErrors int     `json:"maxConsecutiveErrors"`
	ConfigSHA256         string  `json:"configSha256,omitempty"`
}

// ProbeSample captures the outcome and latency of a single probe execution.
type ProbeSample struct {
	Success    bool   `json:"success"`
	StatusCode int    `json:"statusCode,omitempty"`
	LatencyMs  int64  `json:"latencyMs"`
	Error      string `json:"error,omitempty"`
}

// VerificationProof summarizes the outcome of a verification probe evaluation.
type VerificationProof struct {
	ProbeKind         ProbeKind `json:"probeKind"`
	Passed            bool      `json:"passed"`
	ConfigSHA256      string    `json:"configSha256,omitempty"`
	TotalRequests     int       `json:"totalRequests"`
	SuccessCount      int       `json:"successCount"`
	FailureCount      int       `json:"failureCount"`
	AvailabilityPct   float64   `json:"availabilityPct"`
	P99Ms             int64     `json:"p99Ms"`
	ConsecutiveErrors int       `json:"consecutiveErrors"`
	FailureSummary    string    `json:"failureSummary,omitempty"`
	StartedAt         time.Time `json:"startedAt,omitempty"`
	CompletedAt       time.Time `json:"completedAt,omitempty"`
}

// HTTPProbeConfig configures a bounded RunHTTPProbe execution.
type HTTPProbeConfig struct {
	URL            string                                     `json:"url"`
	Method         string                                     `json:"method,omitempty"`
	Headers        map[string]string                          `json:"headers,omitempty"`
	Requests       int                                        `json:"requests,omitempty"`
	Timeout        time.Duration                              `json:"timeout,omitempty"`
	MaxRedirects   int                                        `json:"maxRedirects,omitempty"`
	MaxWakeRetries int                                        `json:"maxWakeRetries,omitempty"`
	WakeSleep      func(context.Context, time.Duration) error `json:"-"`
	SLO            HeisensimSLO                               `json:"slo"`
}

// ParseHeisensimConfig parses a minimal TOML or key-value heisensim SLO config,
// enforces strict numeric bounds, and attaches the deterministic SHA-256 digest of raw.
func ParseHeisensimConfig(raw []byte) (HeisensimSLO, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return HeisensimSLO{}, errors.New("heisensim config is empty")
	}
	if len(raw) > maxHeisensimConfigBytes {
		return HeisensimSLO{}, fmt.Errorf("heisensim config exceeds maximum size of %d bytes", maxHeisensimConfigBytes)
	}

	sum := sha256.Sum256(raw)
	slo := HeisensimSLO{
		ConfigSHA256: hex.EncodeToString(sum[:]),
	}

	seen := make(map[string]bool)
	lines := strings.Split(string(raw), "\n")
	for i, rawLine := range lines {
		lineNum := i + 1
		line := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(rawLine, "\r")))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return HeisensimSLO{}, fmt.Errorf("line %d: malformed section header %q", lineNum, line)
			}
			section := strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			switch section {
			case "slo", "heisensim", "heisensim.slo", "verification":
				continue
			default:
				return HeisensimSLO{}, fmt.Errorf("line %d: unsupported section %q", lineNum, section)
			}
		}

		eqIdx := strings.IndexByte(line, '=')
		if eqIdx <= 0 {
			return HeisensimSLO{}, fmt.Errorf("line %d: expected key = value", lineNum)
		}
		key := strings.ToLower(strings.TrimSpace(line[:eqIdx]))
		val := strings.TrimSpace(line[eqIdx+1:])
		if val == "" {
			return HeisensimSLO{}, fmt.Errorf("line %d: empty value for key %q", lineNum, key)
		}
		val, err := unquoteTOMLValue(val)
		if err != nil {
			return HeisensimSLO{}, fmt.Errorf("line %d: %w", lineNum, err)
		}

		canonKey := canonicalSLOKey(key)
		if canonKey == "" {
			return HeisensimSLO{}, fmt.Errorf("line %d: unknown config key %q", lineNum, key)
		}
		if seen[canonKey] {
			return HeisensimSLO{}, fmt.Errorf("line %d: duplicate config key %q", lineNum, key)
		}
		seen[canonKey] = true

		switch canonKey {
		case "min_availability_pct":
			v, parseErr := strconv.ParseFloat(val, 64)
			if parseErr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return HeisensimSLO{}, fmt.Errorf("line %d: invalid min_availability_pct %q", lineNum, val)
			}
			if v <= 0 || v > 100 {
				return HeisensimSLO{}, fmt.Errorf("line %d: min_availability_pct must be in (0, 100], got %v", lineNum, v)
			}
			slo.MinAvailabilityPct = v
		case "max_p99_ms":
			v, parseErr := strconv.ParseInt(val, 10, 64)
			if parseErr != nil {
				return HeisensimSLO{}, fmt.Errorf("line %d: invalid max_p99_ms %q", lineNum, val)
			}
			if v <= 0 || v > maxHeisensimP99Ms {
				return HeisensimSLO{}, fmt.Errorf("line %d: max_p99_ms must be in [1, %d], got %d", lineNum, maxHeisensimP99Ms, v)
			}
			slo.MaxP99Ms = v
		case "max_consecutive_errors":
			v, parseErr := strconv.ParseInt(val, 10, 64)
			if parseErr != nil {
				return HeisensimSLO{}, fmt.Errorf("line %d: invalid max_consecutive_errors %q", lineNum, val)
			}
			if v < 0 || v > maxHeisensimConsecErrs {
				return HeisensimSLO{}, fmt.Errorf("line %d: max_consecutive_errors must be in [0, %d], got %d", lineNum, maxHeisensimConsecErrs, v)
			}
			slo.MaxConsecutiveErrors = int(v)
		}
	}

	if len(seen) == 0 {
		return HeisensimSLO{}, errors.New("heisensim config must specify at least one SLO field")
	}

	return slo, nil
}

func canonicalSLOKey(key string) string {
	switch key {
	case "min_availability_pct", "minavailabilitypct":
		return "min_availability_pct"
	case "max_p99_ms", "maxp99ms":
		return "max_p99_ms"
	case "max_consecutive_errors", "maxconsecutiveerrors":
		return "max_consecutive_errors"
	default:
		return ""
	}
}

func stripTOMLComment(line string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if quote == '"' && ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '#':
			return line[:i]
		}
	}
	return line
}

func unquoteTOMLValue(val string) (string, error) {
	if len(val) == 0 {
		return "", nil
	}
	first := val[0]
	if first != '"' && first != '\'' {
		return val, nil
	}
	if len(val) < 2 || val[len(val)-1] != first {
		return "", fmt.Errorf("unterminated quoted value %q", val)
	}
	if first == '\'' {
		return val[1 : len(val)-1], nil
	}
	return strconv.Unquote(val)
}

// EvaluateHeisensimSLO aggregates samples and evaluates them against slo fail-closed.
func EvaluateHeisensimSLO(slo HeisensimSLO, samples []ProbeSample) VerificationProof {
	proof := VerificationProof{
		ProbeKind:     ProbeKindHeisensim,
		ConfigSHA256:  slo.ConfigSHA256,
		TotalRequests: len(samples),
	}

	if math.IsNaN(slo.MinAvailabilityPct) || math.IsInf(slo.MinAvailabilityPct, 0) || slo.MinAvailabilityPct < 0 || slo.MinAvailabilityPct > 100 {
		proof.FailureSummary = sanitizeFailureSummary(fmt.Sprintf("invalid SLO minAvailabilityPct: %v", slo.MinAvailabilityPct))
		return proof
	}
	if slo.MaxP99Ms < 0 {
		proof.FailureSummary = sanitizeFailureSummary(fmt.Sprintf("invalid SLO maxP99Ms: %d", slo.MaxP99Ms))
		return proof
	}
	if slo.MaxConsecutiveErrors < 0 {
		proof.FailureSummary = sanitizeFailureSummary(fmt.Sprintf("invalid SLO maxConsecutiveErrors: %d", slo.MaxConsecutiveErrors))
		return proof
	}

	if len(samples) == 0 {
		proof.FailureSummary = sanitizeFailureSummary("no probe samples recorded")
		return proof
	}

	latencies := make([]int64, len(samples))
	currentConsec := 0
	maxConsec := 0
	var firstErrDetail string

	for i, s := range samples {
		lat := s.LatencyMs
		if lat < 0 {
			lat = 0
		}
		latencies[i] = lat
		if s.Success {
			proof.SuccessCount++
			currentConsec = 0
		} else {
			proof.FailureCount++
			currentConsec++
			if currentConsec > maxConsec {
				maxConsec = currentConsec
			}
			if firstErrDetail == "" && strings.TrimSpace(s.Error) != "" {
				firstErrDetail = strings.TrimSpace(s.Error)
			}
		}
	}

	proof.AvailabilityPct = (float64(proof.SuccessCount) * 100.0) / float64(proof.TotalRequests)
	proof.P99Ms = percentile99Ms(latencies)
	proof.ConsecutiveErrors = maxConsec

	var reasons []string
	if slo.MinAvailabilityPct > 0 && proof.AvailabilityPct < slo.MinAvailabilityPct {
		reasons = append(reasons, fmt.Sprintf("availability %.2f%% below minimum %.2f%%", proof.AvailabilityPct, slo.MinAvailabilityPct))
	}
	if slo.MaxP99Ms > 0 && proof.P99Ms > slo.MaxP99Ms {
		reasons = append(reasons, fmt.Sprintf("p99 latency %dms exceeds maximum %dms", proof.P99Ms, slo.MaxP99Ms))
	}
	if maxConsec > slo.MaxConsecutiveErrors {
		reasons = append(reasons, fmt.Sprintf("consecutive errors %d exceeds maximum %d", maxConsec, slo.MaxConsecutiveErrors))
	}

	if len(reasons) == 0 {
		proof.Passed = true
		return proof
	}

	summary := strings.Join(reasons, "; ")
	if firstErrDetail != "" {
		summary += " (sample error: " + firstErrDetail + ")"
	}
	proof.FailureSummary = sanitizeFailureSummary(summary)
	return proof
}

func percentile99Ms(latencies []int64) int64 {
	if len(latencies) == 0 {
		return 0
	}
	sorted := slices.Clone(latencies)
	slices.Sort(sorted)
	idx := int(math.Ceil(0.99*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// RunHTTPProbe executes a bounded HTTP/HTTPS probe and evaluates the resulting samples
// against cfg.SLO (defaulting to 100% availability and 0 consecutive errors when zero).
func RunHTTPProbe(ctx context.Context, cfg HTTPProbeConfig) (VerificationProof, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	targetURL, err := validateProbeURL(cfg.URL)
	if err != nil {
		return VerificationProof{ProbeKind: ProbeKindHTTPProbe}, err
	}

	method := strings.ToUpper(strings.TrimSpace(cfg.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		return VerificationProof{ProbeKind: ProbeKindHTTPProbe}, fmt.Errorf("unsupported HTTP probe method %q", cfg.Method)
	}

	requests := cfg.Requests
	if requests == 0 {
		requests = DefaultHTTPProbeRequests
	}
	if requests < 0 || requests > MaxHTTPProbeRequests {
		return VerificationProof{ProbeKind: ProbeKindHTTPProbe}, fmt.Errorf("requests must be in [1, %d], got %d", MaxHTTPProbeRequests, cfg.Requests)
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultHTTPProbeTimeout
	}
	if timeout < 0 || timeout > MaxHTTPProbeTimeout {
		return VerificationProof{ProbeKind: ProbeKindHTTPProbe}, fmt.Errorf("timeout must be in (0, %s], got %s", MaxHTTPProbeTimeout, cfg.Timeout)
	}

	if cfg.MaxRedirects < 0 || cfg.MaxRedirects > MaxAllowedRedirects {
		return VerificationProof{ProbeKind: ProbeKindHTTPProbe}, fmt.Errorf("maxRedirects must be in [0, %d], got %d", MaxAllowedRedirects, cfg.MaxRedirects)
	}

	slo := cfg.SLO
	if slo.MinAvailabilityPct == 0 && slo.MaxP99Ms == 0 && slo.MaxConsecutiveErrors == 0 && slo.ConfigSHA256 == "" {
		slo = HeisensimSLO{
			MinAvailabilityPct:   100.0,
			MaxConsecutiveErrors: 0,
		}
	}

	maxRedirects := cfg.MaxRedirects
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if maxRedirects == 0 {
				return http.ErrUseLastResponse
			}
			if len(via) > maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			if _, redirErr := validateProbeURL(req.URL.String()); redirErr != nil {
				return fmt.Errorf("invalid redirect target: %w", redirErr)
			}
			return nil
		},
	}

	maxWakeRetries := cfg.MaxWakeRetries
	if maxWakeRetries == 0 {
		maxWakeRetries = DefaultMaxWakeRetries
	} else if maxWakeRetries < 0 {
		maxWakeRetries = 0
	} else if maxWakeRetries > MaxAllowedWakeRetries {
		maxWakeRetries = MaxAllowedWakeRetries
	}
	wakeSleep := cfg.WakeSleep
	if wakeSleep == nil {
		wakeSleep = defaultWakeSleep
	}

	startedAt := time.Now().UTC()
	samples := make([]ProbeSample, 0, requests)
	for i := 0; i < requests; i++ {
		for wakeAttempt := 0; ; wakeAttempt++ {
			if err := ctx.Err(); err != nil {
				proof := EvaluateHeisensimSLO(slo, samples)
				proof.ProbeKind = ProbeKindHTTPProbe
				proof.StartedAt = startedAt
				proof.CompletedAt = time.Now().UTC()
				return proof, err
			}

			reqCtx, cancel := context.WithTimeout(ctx, timeout)
			req, reqErr := http.NewRequestWithContext(reqCtx, method, targetURL.String(), nil)
			if reqErr != nil {
				cancel()
				return VerificationProof{ProbeKind: ProbeKindHTTPProbe, StartedAt: startedAt}, fmt.Errorf("failed to build probe request: %w", reqErr)
			}
			for k, v := range cfg.Headers {
				req.Header.Set(k, v)
			}

			reqStart := time.Now()
			resp, doErr := client.Do(req)
			latencyMs := time.Since(reqStart).Milliseconds()
			if latencyMs < 0 {
				latencyMs = 0
			}

			sample := ProbeSample{LatencyMs: latencyMs}
			if doErr != nil {
				cancel()
				if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
					proof := EvaluateHeisensimSLO(slo, samples)
					proof.ProbeKind = ProbeKindHTTPProbe
					proof.StartedAt = startedAt
					proof.CompletedAt = time.Now().UTC()
					return proof, ctx.Err()
				}
				sample.Success = false
				sample.Error = doErr.Error()
				samples = append(samples, sample)
				break
			}

			sample.StatusCode = resp.StatusCode
			if isWakingResponse(resp) {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyReadBytes))
				_ = resp.Body.Close()
				cancel()
				if wakeAttempt < maxWakeRetries {
					delay := parseRetryAfter(resp.Header.Get("Retry-After"))
					if sleepErr := wakeSleep(ctx, delay); sleepErr != nil {
						proof := EvaluateHeisensimSLO(slo, samples)
						proof.ProbeKind = ProbeKindHTTPProbe
						proof.StartedAt = startedAt
						proof.CompletedAt = time.Now().UTC()
						return proof, sleepErr
					}
					continue
				}
				sample.Success = false
				sample.Error = fmt.Sprintf("HTTP %d: environment still waking after %d retries", resp.StatusCode, maxWakeRetries)
				samples = append(samples, sample)
				break
			}

			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				sample.Success = true
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyReadBytes))
			} else {
				sample.Success = false
				bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyReadBytes))
				bodySnippet := strings.TrimSpace(string(bodyBytes))
				if bodySnippet != "" {
					sample.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, bodySnippet)
				} else {
					sample.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
				}
			}
			_ = resp.Body.Close()
			cancel()
			samples = append(samples, sample)
			break
		}
	}

	proof := EvaluateHeisensimSLO(slo, samples)
	proof.ProbeKind = ProbeKindHTTPProbe
	proof.StartedAt = startedAt
	proof.CompletedAt = time.Now().UTC()
	return proof, nil
}

func isWakingResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(resp.Header.Get("X-Diverge-State")), "waking")
}

func parseRetryAfter(raw string) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultWakeRetryAfter
	}
	if secs, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if secs <= int64(MinWakeRetryAfter/time.Second) {
			return MinWakeRetryAfter
		}
		if secs >= int64(MaxWakeRetryAfter/time.Second) {
			return MaxWakeRetryAfter
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(trimmed); err == nil {
		d := time.Until(t)
		if d < MinWakeRetryAfter {
			return MinWakeRetryAfter
		}
		if d > MaxWakeRetryAfter {
			return MaxWakeRetryAfter
		}
		return d
	}
	return DefaultWakeRetryAfter
}

func defaultWakeSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func validateProbeURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("probe URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid probe URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported probe URL scheme %q (must be http or https)", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("probe URL must not contain userinfo")
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("probe URL must include a non-empty host")
	}
	return u, nil
}

// sanitizeFailureSummary applies DLP redaction and truncates cleanly on a UTF-8
// rune boundary to at most MaxFailureSummaryBytes (1024 bytes).
func sanitizeFailureSummary(raw string) string {
	redacted := dlp.RedactText(raw)
	if len(redacted) <= MaxFailureSummaryBytes {
		return redacted
	}
	const ellipsis = "..."
	limit := MaxFailureSummaryBytes - len(ellipsis)
	cut := limit
	for cut > 0 && !utf8.RuneStart(redacted[cut]) {
		cut--
	}
	return redacted[:cut] + ellipsis
}
