package verification

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProbeKind_Allowlist(t *testing.T) {
	allowed := []ProbeKind{
		ProbeKindHeisensim,
		ProbeKindPlaywrightE2E,
		ProbeKindHTTPProbe,
		ProbeKindHookRetry,
	}
	for _, k := range allowed {
		assert.True(t, k.IsValid(), "expected %q to be valid", k)
		parsed, err := ParseProbeKind("  " + strings.ToUpper(string(k)) + " ")
		require.NoError(t, err)
		assert.Equal(t, k, parsed)
	}
	assert.Equal(t, allowed, AllowedProbeKinds())

	rejected := []string{
		"",
		"shell",
		"bash",
		"sh",
		"exec",
		"command",
		"curl",
		"http-probe; rm -rf /",
		"unknown",
	}
	for _, raw := range rejected {
		assert.False(t, ProbeKind(raw).IsValid(), "expected %q to be rejected", raw)
		_, err := ParseProbeKind(raw)
		assert.Error(t, err, "expected ParseProbeKind(%q) to fail closed", raw)
	}
}

func TestParseHeisensimConfig(t *testing.T) {
	t.Run("valid TOML with section and comments", func(t *testing.T) {
		raw := []byte(`
# Reliability SLO profile
[slo]
min_availability_pct = 99.5 # percentage
max_p99_ms = 250
max_consecutive_errors = 2
`)
		slo, err := ParseHeisensimConfig(raw)
		require.NoError(t, err)
		assert.Equal(t, 99.5, slo.MinAvailabilityPct)
		assert.Equal(t, int64(250), slo.MaxP99Ms)
		assert.Equal(t, 2, slo.MaxConsecutiveErrors)

		wantSum := sha256.Sum256(raw)
		assert.Equal(t, hex.EncodeToString(wantSum[:]), slo.ConfigSHA256)

		// Deterministic SHA-256 across calls
		slo2, err := ParseHeisensimConfig(raw)
		require.NoError(t, err)
		assert.Equal(t, slo.ConfigSHA256, slo2.ConfigSHA256)
	})

	t.Run("valid key-value without section and quoted value", func(t *testing.T) {
		raw := []byte("minAvailabilityPct = \"98.0\"\nmaxP99Ms = 500\nmaxConsecutiveErrors = 0\n")
		slo, err := ParseHeisensimConfig(raw)
		require.NoError(t, err)
		assert.Equal(t, 98.0, slo.MinAvailabilityPct)
		assert.Equal(t, int64(500), slo.MaxP99Ms)
		assert.Equal(t, 0, slo.MaxConsecutiveErrors)
		assert.Len(t, slo.ConfigSHA256, 64)
	})

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"empty", "   \n\t  "},
		{"comments only", "# just a comment\n"},
		{"empty section only", "[slo]\n"},
		{"unknown section", "[exec]\nmin_availability_pct = 99\n"},
		{"malformed section", "[slo\nmin_availability_pct = 99\n"},
		{"missing equals", "min_availability_pct 99\n"},
		{"unknown key", "command = \"echo hi\"\n"},
		{"duplicate key", "max_p99_ms = 100\nmax_p99_ms = 200\n"},
		{"unterminated quote", "min_availability_pct = \"99.5\n"},
		{"availability zero", "min_availability_pct = 0\n"},
		{"availability negative", "min_availability_pct = -1\n"},
		{"availability over 100", "min_availability_pct = 100.5\n"},
		{"availability NaN", "min_availability_pct = NaN\n"},
		{"availability Inf", "min_availability_pct = Inf\n"},
		{"p99 zero", "max_p99_ms = 0\n"},
		{"p99 negative", "max_p99_ms = -10\n"},
		{"p99 float", "max_p99_ms = 12.5\n"},
		{"p99 too large", "max_p99_ms = 600001\n"},
		{"consecutive negative", "max_consecutive_errors = -1\n"},
		{"consecutive too large", "max_consecutive_errors = 101\n"},
		{"oversized config", strings.Repeat("# a\n", 20000)},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseHeisensimConfig([]byte(tc.raw))
			assert.Error(t, err)
		})
	}
}

func TestEvaluateHeisensimSLO(t *testing.T) {
	t.Run("empty samples fail closed", func(t *testing.T) {
		proof := EvaluateHeisensimSLO(HeisensimSLO{MinAvailabilityPct: 99}, nil)
		assert.False(t, proof.Passed)
		assert.Equal(t, 0, proof.TotalRequests)
		assert.Contains(t, proof.FailureSummary, "no probe samples")
	})

	t.Run("passes all thresholds", func(t *testing.T) {
		slo := HeisensimSLO{
			MinAvailabilityPct:   80,
			MaxP99Ms:             150,
			MaxConsecutiveErrors: 1,
			ConfigSHA256:         "abc123",
		}
		samples := []ProbeSample{
			{Success: true, LatencyMs: 10},
			{Success: false, LatencyMs: 20, Error: "transient 503"},
			{Success: true, LatencyMs: 30},
			{Success: true, LatencyMs: 40},
			{Success: true, LatencyMs: 120},
		}
		proof := EvaluateHeisensimSLO(slo, samples)
		assert.True(t, proof.Passed)
		assert.Equal(t, ProbeKindHeisensim, proof.ProbeKind)
		assert.Equal(t, "abc123", proof.ConfigSHA256)
		assert.Equal(t, 5, proof.TotalRequests)
		assert.Equal(t, 4, proof.SuccessCount)
		assert.Equal(t, 1, proof.FailureCount)
		assert.Equal(t, 80.0, proof.AvailabilityPct)
		assert.Equal(t, int64(120), proof.P99Ms)
		assert.Equal(t, 1, proof.ConsecutiveErrors)
		assert.Empty(t, proof.FailureSummary)
	})

	t.Run("fails availability threshold", func(t *testing.T) {
		slo := HeisensimSLO{MinAvailabilityPct: 90, MaxP99Ms: 500, MaxConsecutiveErrors: 2}
		samples := []ProbeSample{
			{Success: true, LatencyMs: 10},
			{Success: false, LatencyMs: 15, Error: "HTTP 503"},
		}
		proof := EvaluateHeisensimSLO(slo, samples)
		assert.False(t, proof.Passed)
		assert.Contains(t, proof.FailureSummary, "availability")
	})

	t.Run("fails p99 threshold", func(t *testing.T) {
		slo := HeisensimSLO{MinAvailabilityPct: 50, MaxP99Ms: 50, MaxConsecutiveErrors: 1}
		samples := []ProbeSample{
			{Success: true, LatencyMs: 10},
			{Success: true, LatencyMs: 80},
		}
		proof := EvaluateHeisensimSLO(slo, samples)
		assert.False(t, proof.Passed)
		assert.Contains(t, proof.FailureSummary, "p99 latency")
	})

	t.Run("fails consecutive errors threshold", func(t *testing.T) {
		slo := HeisensimSLO{MinAvailabilityPct: 50, MaxP99Ms: 500, MaxConsecutiveErrors: 1}
		samples := []ProbeSample{
			{Success: true, LatencyMs: 10},
			{Success: false, LatencyMs: 10, Error: "err1"},
			{Success: false, LatencyMs: 10, Error: "err2"},
			{Success: true, LatencyMs: 10},
		}
		proof := EvaluateHeisensimSLO(slo, samples)
		assert.False(t, proof.Passed)
		assert.Equal(t, 2, proof.ConsecutiveErrors)
		assert.Contains(t, proof.FailureSummary, "consecutive errors")
	})
}

func TestRunHTTPProbe_Healthy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-env", r.Header.Get("X-Diverge-Env"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	proof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
		URL:      srv.URL + "/healthz",
		Headers:  map[string]string{"X-Diverge-Env": "test-env"},
		Requests: 5,
		Timeout:  2 * time.Second,
		SLO: HeisensimSLO{
			MinAvailabilityPct:   100,
			MaxP99Ms:             2000,
			MaxConsecutiveErrors: 0,
		},
	})
	require.NoError(t, err)
	assert.True(t, proof.Passed)
	assert.Equal(t, ProbeKindHTTPProbe, proof.ProbeKind)
	assert.Equal(t, 5, proof.TotalRequests)
	assert.Equal(t, 5, proof.SuccessCount)
	assert.Equal(t, 0, proof.FailureCount)
	assert.Equal(t, 100.0, proof.AvailabilityPct)
	assert.Equal(t, 0, proof.ConsecutiveErrors)
	assert.Empty(t, proof.FailureSummary)
	assert.False(t, proof.StartedAt.IsZero())
	assert.False(t, proof.CompletedAt.IsZero())
}

func TestRunHTTPProbe_Partial503Failure(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if count.Add(1)%2 == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("temporary overload"))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Passes relaxed SLO allowing 1 consecutive error and >= 50% availability.
	passProof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
		URL:      srv.URL,
		Requests: 4,
		Timeout:  2 * time.Second,
		SLO: HeisensimSLO{
			MinAvailabilityPct:   50,
			MaxP99Ms:             2000,
			MaxConsecutiveErrors: 1,
		},
	})
	require.NoError(t, err)
	assert.True(t, passProof.Passed)
	assert.Equal(t, 2, passProof.SuccessCount)
	assert.Equal(t, 2, passProof.FailureCount)
	assert.Equal(t, 50.0, passProof.AvailabilityPct)
	assert.Equal(t, 1, passProof.ConsecutiveErrors)

	// Fails strict SLO.
	count.Store(0)
	failProof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
		URL:      srv.URL,
		Requests: 4,
		Timeout:  2 * time.Second,
		SLO: HeisensimSLO{
			MinAvailabilityPct:   90,
			MaxP99Ms:             2000,
			MaxConsecutiveErrors: 0,
		},
	})
	require.NoError(t, err)
	assert.False(t, failProof.Passed)
	assert.Contains(t, failProof.FailureSummary, "availability")
	assert.Contains(t, failProof.FailureSummary, "consecutive errors")
	assert.Contains(t, failProof.FailureSummary, "HTTP 503")
}

func TestRunHTTPProbe_ConsecutiveFailure(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := count.Add(1)
		if n == 2 || n == 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	proof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
		URL:      srv.URL,
		Requests: 4,
		Timeout:  2 * time.Second,
		SLO: HeisensimSLO{
			MinAvailabilityPct:   50,
			MaxP99Ms:             2000,
			MaxConsecutiveErrors: 1,
		},
	})
	require.NoError(t, err)
	assert.False(t, proof.Passed)
	assert.Equal(t, 50.0, proof.AvailabilityPct)
	assert.Equal(t, 2, proof.ConsecutiveErrors)
	assert.Contains(t, proof.FailureSummary, "consecutive errors 2 exceeds maximum 1")
}

func TestRunHTTPProbe_InvalidURLAndBoundsRejected(t *testing.T) {
	cases := []struct {
		name string
		cfg  HTTPProbeConfig
	}{
		{"empty url", HTTPProbeConfig{URL: ""}},
		{"file scheme", HTTPProbeConfig{URL: "file:///etc/passwd"}},
		{"ftp scheme", HTTPProbeConfig{URL: "ftp://example.com/resource"}},
		{"javascript scheme", HTTPProbeConfig{URL: "javascript:alert(1)"}},
		{"empty host", HTTPProbeConfig{URL: "http:///healthz"}},
		{"userinfo present", HTTPProbeConfig{URL: "https://user:pass@example.com/healthz"}},
		{"userinfo only user", HTTPProbeConfig{URL: "http://token@example.com"}},
		{"requests negative", HTTPProbeConfig{URL: "http://example.com", Requests: -1}},
		{"requests over max", HTTPProbeConfig{URL: "http://example.com", Requests: MaxHTTPProbeRequests + 1}},
		{"timeout negative", HTTPProbeConfig{URL: "http://example.com", Timeout: -time.Second}},
		{"timeout over max", HTTPProbeConfig{URL: "http://example.com", Timeout: MaxHTTPProbeTimeout + time.Second}},
		{"redirects negative", HTTPProbeConfig{URL: "http://example.com", MaxRedirects: -1}},
		{"redirects over max", HTTPProbeConfig{URL: "http://example.com", MaxRedirects: MaxAllowedRedirects + 1}},
		{"unsupported method", HTTPProbeConfig{URL: "http://example.com", Method: http.MethodDelete}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RunHTTPProbe(context.Background(), tc.cfg)
			assert.Error(t, err)
		})
	}
}

func TestRunHTTPProbe_RedirectsDisabledByDefault(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("redirect target should not have been called when redirects are disabled")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	proof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
		URL:      redirector.URL,
		Requests: 1,
		Timeout:  2 * time.Second,
	})
	require.NoError(t, err)
	assert.True(t, proof.Passed)
	assert.Equal(t, 1, proof.SuccessCount)
}

func TestRunHTTPProbe_DLPRedactionAndOneKiBCap(t *testing.T) {
	secret := "super-secret-db-pass-999"
	token := "ghp_syntheticTokenValue123456"
	email := "oncall@example.org"
	ssn := "123-45-6789"
	// Append multi-byte UTF-8 runes past 1024 bytes to verify rune-boundary truncation.
	padding := strings.Repeat("🔥", 500)
	payload := fmt.Sprintf("error password=%s Authorization: Bearer %s email=%s ssn=%s %s", secret, token, email, ssn, padding)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	proof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
		URL:      srv.URL,
		Requests: 1,
		Timeout:  2 * time.Second,
	})
	require.NoError(t, err)
	assert.False(t, proof.Passed)
	assert.NotEmpty(t, proof.FailureSummary)
	assert.LessOrEqual(t, len(proof.FailureSummary), MaxFailureSummaryBytes)
	assert.True(t, utf8.ValidString(proof.FailureSummary), "FailureSummary must remain valid UTF-8 after truncation")
	assert.NotContains(t, proof.FailureSummary, secret)
	assert.NotContains(t, proof.FailureSummary, token)
	assert.NotContains(t, proof.FailureSummary, email)
	assert.NotContains(t, proof.FailureSummary, ssn)
	assert.Contains(t, proof.FailureSummary, "[REDACTED:")
}

func TestRunHTTPProbe_WakingInterstitialRetriesAndPasses(t *testing.T) {
	statuses := []struct {
		name   string
		status int
		state  string
	}{
		{"202 waking", http.StatusAccepted, "waking"},
		{"202 waking case-insensitive with whitespace", http.StatusAccepted, "  WaKiNg  "},
		{"503 waking", http.StatusServiceUnavailable, "waking"},
	}

	for _, tc := range statuses {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if attempts.Add(1) <= 2 {
					w.Header().Set("X-Diverge-State", tc.state)
					w.Header().Set("Retry-After", "4")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte("waking up"))
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ready"))
			}))
			defer srv.Close()

			var sleeps []time.Duration
			proof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
				URL:      srv.URL + "/healthz",
				Requests: 1,
				Timeout:  2 * time.Second,
				WakeSleep: func(_ context.Context, d time.Duration) error {
					sleeps = append(sleeps, d)
					return nil
				},
			})
			require.NoError(t, err)
			assert.True(t, proof.Passed)
			assert.Equal(t, 1, proof.TotalRequests)
			assert.Equal(t, 1, proof.SuccessCount)
			assert.Equal(t, 0, proof.FailureCount)
			assert.Equal(t, int32(3), attempts.Load())
			assert.Equal(t, []time.Duration{4 * time.Second, 4 * time.Second}, sleeps)
		})
	}
}

func TestRunHTTPProbe_NonWaking202And503DoNotRetry(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		stateHdr   string
		wantPassed bool
	}{
		{"202 no header", http.StatusAccepted, "", true},
		{"202 other header", http.StatusAccepted, "ready", true},
		{"503 no header", http.StatusServiceUnavailable, "", false},
		{"503 other header", http.StatusServiceUnavailable, "degraded", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				if tc.stateHdr != "" {
					w.Header().Set("X-Diverge-State", tc.stateHdr)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			var sleepCount int
			proof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
				URL:      srv.URL,
				Requests: 1,
				Timeout:  2 * time.Second,
				WakeSleep: func(_ context.Context, _ time.Duration) error {
					sleepCount++
					return nil
				},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantPassed, proof.Passed)
			assert.Equal(t, 1, proof.TotalRequests)
			assert.Equal(t, int32(1), attempts.Load())
			assert.Equal(t, 0, sleepCount)
		})
	}
}

func TestRunHTTPProbe_WakeRetryExhaustionAndBounds(t *testing.T) {
	cases := []struct {
		name           string
		status         int
		maxWakeRetries int
		wantAttempts   int32
		wantSleeps     int
		wantErrSubstr  string
	}{
		{"202 default exhaustion", http.StatusAccepted, 0, 6, 5, "HTTP 202: environment still waking after 5 retries"},
		{"503 default exhaustion", http.StatusServiceUnavailable, 0, 6, 5, "HTTP 503: environment still waking after 5 retries"},
		{"202 disabled via negative", http.StatusAccepted, -1, 1, 0, "HTTP 202: environment still waking after 0 retries"},
		{"503 disabled via negative", http.StatusServiceUnavailable, -1, 1, 0, "HTTP 503: environment still waking after 0 retries"},
		{"202 capped above max", http.StatusAccepted, 25, 11, 10, "HTTP 202: environment still waking after 10 retries"},
		{"503 capped above max", http.StatusServiceUnavailable, 25, 11, 10, "HTTP 503: environment still waking after 10 retries"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("X-Diverge-State", "waking")
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			var sleepCount int
			proof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
				URL:            srv.URL,
				Requests:       1,
				Timeout:        2 * time.Second,
				MaxWakeRetries: tc.maxWakeRetries,
				WakeSleep: func(_ context.Context, _ time.Duration) error {
					sleepCount++
					return nil
				},
			})
			require.NoError(t, err)
			assert.False(t, proof.Passed)
			assert.Equal(t, 1, proof.TotalRequests)
			assert.Equal(t, 0, proof.SuccessCount)
			assert.Equal(t, 1, proof.FailureCount)
			assert.Equal(t, tc.wantAttempts, attempts.Load())
			assert.Equal(t, tc.wantSleeps, sleepCount)
			assert.Contains(t, proof.FailureSummary, tc.wantErrSubstr)
		})
	}
}

func TestParseRetryAfter_Clamping(t *testing.T) {
	t.Run("static and integer values", func(t *testing.T) {
		cases := []struct {
			raw  string
			want time.Duration
		}{
			{"", DefaultWakeRetryAfter},
			{"   ", DefaultWakeRetryAfter},
			{"0", MinWakeRetryAfter},
			{"-2", MinWakeRetryAfter},
			{"-999999999999999999", MinWakeRetryAfter},
			{"1", 1 * time.Second},
			{"5", 5 * time.Second},
			{" 15 ", 15 * time.Second},
			{"60", MaxWakeRetryAfter},
			{"999999999999999999", MaxWakeRetryAfter},
			{"invalid", DefaultWakeRetryAfter},
		}
		for _, tc := range cases {
			assert.Equal(t, tc.want, parseRetryAfter(tc.raw), "raw=%q", tc.raw)
		}
	})

	t.Run("HTTP-date values clamped", func(t *testing.T) {
		past := time.Now().UTC().Add(-10 * time.Second).Format(http.TimeFormat)
		assert.Equal(t, MinWakeRetryAfter, parseRetryAfter(past))

		futureFar := time.Now().UTC().Add(120 * time.Second).Format(http.TimeFormat)
		assert.Equal(t, MaxWakeRetryAfter, parseRetryAfter(futureFar))

		futureMid := time.Now().UTC().Add(6 * time.Second).Format(http.TimeFormat)
		got := parseRetryAfter(futureMid)
		assert.GreaterOrEqual(t, got, 4*time.Second)
		assert.LessOrEqual(t, got, 7*time.Second)
	})
}

func TestRunHTTPProbe_WakeSleepDoesNotStarveAttemptTimeout(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("X-Diverge-State", "waking")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	proof, err := RunHTTPProbe(context.Background(), HTTPProbeConfig{
		URL:      srv.URL,
		Requests: 1,
		Timeout:  150 * time.Millisecond,
		WakeSleep: func(ctx context.Context, _ time.Duration) error {
			return defaultWakeSleep(ctx, 200*time.Millisecond)
		},
	})
	require.NoError(t, err)
	assert.True(t, proof.Passed)
	assert.Equal(t, 1, proof.TotalRequests)
	assert.Equal(t, 1, proof.SuccessCount)
	assert.Equal(t, int32(2), attempts.Load())
}

func TestRunHTTPProbe_WakeSleepContextCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Diverge-State", "waking")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proof, err := RunHTTPProbe(ctx, HTTPProbeConfig{
		URL:      srv.URL,
		Requests: 1,
		Timeout:  2 * time.Second,
		WakeSleep: func(sleepCtx context.Context, _ time.Duration) error {
			cancel()
			return sleepCtx.Err()
		},
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, proof.Passed)
	assert.Equal(t, 0, proof.TotalRequests)
}
