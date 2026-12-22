package agentrunner

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLogTranscript(t *testing.T) {
	const signedURL = "https://bucket/object?expires=1&sig=x"
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("task-token\n"), 0o600))

	for _, tc := range []struct {
		name    string
		enabled bool
		out     string
		want    string
	}{
		{"off by default", false, `{"event":"init"}`, ""},
		{"one entry per event", true, "{\"event\":\"init\"}\n\n{\"event\":\"tool\"}\n", "{\"event\":\"init\"}\n{\"event\":\"tool\"}\n"},
		{"tokens", true, "task-token egress-token scm-token github-token gitlab-token", "[REDACTED] [REDACTED] [REDACTED] [REDACTED] [REDACTED]\n"},
		{"signed URL", true, signedURL, "[REDACTED]\n"},
		{"signed URL escaped by a JSON encoder", true, `{"text":"https://bucket/object?expires=1\u0026sig=x"}`, "{\"text\":\"[REDACTED]\"}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := &Runner{Logger: &buf, Config: &Config{
				LogTranscript:  tc.enabled,
				TokenFile:      tokenFile,
				EgressToken:    "egress-token",
				SCMToken:       "scm-token",
				GitHubToken:    "github-token",
				GitLabToken:    "gitlab-token",
				UploadPatchURL: signedURL,
			}}
			r.logTranscript(tc.out)
			require.Equal(t, tc.want, buf.String())
		})
	}
}
