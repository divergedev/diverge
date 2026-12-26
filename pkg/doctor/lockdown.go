package doctor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"sigs.k8s.io/yaml"
)

const (
	// LockdownProfileStandard is the baseline strict OSS posture profile.
	LockdownProfileStandard = "standard"
	// LockdownProfileRegulated requires egress deny, non-root/RO rootfs, wake auth token, DLP, and TTL ceiling.
	LockdownProfileRegulated = "regulated"
	// LockdownProfileSovereignCell adds sovereign region pinning on top of regulated.
	LockdownProfileSovereignCell = "sovereign_cell"
)

// ErrUnknownLockdownProfile indicates an unrecognized lockdown profile name.
var ErrUnknownLockdownProfile = errors.New("doctor: unknown lockdown profile")

// ClusterPosture describes security-posture flags for a Diverge cluster evaluated against a lockdown profile.
type ClusterPosture struct {
	NetworkPolicyEgressDeny bool `json:"networkPolicyEgressDeny" yaml:"networkPolicyEgressDeny"`
	NonRootPodSecurity      bool `json:"nonRootPodSecurity" yaml:"nonRootPodSecurity"`
	ReadOnlyRootFS          bool `json:"readOnlyRootFS" yaml:"readOnlyRootFS"`
	WakeAuthTokenConfigured bool `json:"wakeAuthTokenConfigured" yaml:"wakeAuthTokenConfigured"`
	DLPResponseScrubbing    bool `json:"dlpResponseScrubbing" yaml:"dlpResponseScrubbing"`
	MaxEnvironmentTTLHours  int  `json:"maxEnvironmentTTLHours" yaml:"maxEnvironmentTTLHours"`
	SovereignRegionPinned   bool `json:"sovereignRegionPinned" yaml:"sovereignRegionPinned"`
}

// LockdownCheck captures a single control check result.
type LockdownCheck struct {
	ID       string `json:"id"`
	Required bool   `json:"required"`
	Passed   bool   `json:"passed"`
	Summary  string `json:"summary"`
}

// LockdownReport summarizes evaluation of ClusterPosture against a lockdown profile.
type LockdownReport struct {
	Profile string          `json:"profile"`
	Passed  bool            `json:"passed"`
	Checks  []LockdownCheck `json:"checks"`
}

// LoadClusterPostureFile reads a JSON or YAML ClusterPosture file.
func LoadClusterPostureFile(path string) (ClusterPosture, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ClusterPosture{}, fmt.Errorf("read posture file: %w", err)
	}
	var posture ClusterPosture
	if err := yaml.Unmarshal(raw, &posture); err != nil {
		return ClusterPosture{}, fmt.Errorf("parse posture file: %w", err)
	}
	return posture, nil
}

// EvaluateLockdownProfile evaluates posture strictly against profile (standard | regulated | sovereign_cell).
func EvaluateLockdownProfile(profile string, posture ClusterPosture) (LockdownReport, error) {
	norm := strings.ToLower(strings.TrimSpace(profile))
	var reqRegulated, reqSovereign bool
	switch norm {
	case LockdownProfileStandard:
	case LockdownProfileRegulated:
		reqRegulated = true
	case LockdownProfileSovereignCell:
		reqRegulated = true
		reqSovereign = true
	default:
		return LockdownReport{}, fmt.Errorf("%w: %q (expected standard, regulated, or sovereign_cell)", ErrUnknownLockdownProfile, profile)
	}

	maxTTL := 0
	if reqRegulated {
		maxTTL = 72
	}
	checks := []LockdownCheck{
		{
			ID:       "pod.non_root",
			Required: true,
			Passed:   posture.NonRootPodSecurity,
			Summary:  summaryFor(posture.NonRootPodSecurity, "Non-root pod security enforced", "Non-root pod security is not enabled"),
		},
		{
			ID:       "network.egress_default_deny",
			Required: reqRegulated,
			Passed:   posture.NetworkPolicyEgressDeny,
			Summary:  summaryFor(posture.NetworkPolicyEgressDeny, "Default-deny egress NetworkPolicy active", "Default-deny egress NetworkPolicy is missing"),
		},
		{
			ID:       "pod.read_only_root_fs",
			Required: reqRegulated,
			Passed:   posture.ReadOnlyRootFS,
			Summary:  summaryFor(posture.ReadOnlyRootFS, "Read-only root filesystem enforced", "Read-only root filesystem is not enabled"),
		},
		{
			ID:       "wake.auth_token_configured",
			Required: reqRegulated,
			Passed:   posture.WakeAuthTokenConfigured,
			Summary:  summaryFor(posture.WakeAuthTokenConfigured, "Dedicated wake auth token configured", "Wake auth token is not configured"),
		},
		{
			ID:       "dlp.response_scrubbing",
			Required: reqRegulated,
			Passed:   posture.DLPResponseScrubbing,
			Summary:  summaryFor(posture.DLPResponseScrubbing, "DLP response scrubbing enabled", "DLP response scrubbing is disabled"),
		},
		{
			ID:       "env.max_ttl_hours",
			Required: maxTTL > 0,
			Passed:   maxTTL == 0 || (posture.MaxEnvironmentTTLHours > 0 && posture.MaxEnvironmentTTLHours <= maxTTL),
			Summary:  summaryFor(maxTTL == 0 || (posture.MaxEnvironmentTTLHours > 0 && posture.MaxEnvironmentTTLHours <= maxTTL), "Environment TTL ceiling within profile limit", "Environment TTL ceiling missing or exceeds 72h"),
		},
		{
			ID:       "residency.sovereign_region_pinned",
			Required: reqSovereign,
			Passed:   posture.SovereignRegionPinned,
			Summary:  summaryFor(posture.SovereignRegionPinned, "Sovereign region pinning active", "Sovereign region pinning is not active"),
		},
	}

	passed := true
	for _, c := range checks {
		if c.Required && !c.Passed {
			passed = false
			break
		}
	}
	return LockdownReport{
		Profile: norm,
		Passed:  passed,
		Checks:  checks,
	}, nil
}

func summaryFor(ok bool, okMsg, failMsg string) string {
	if ok {
		return okMsg
	}
	return failMsg
}

// FormatLockdownJSON writes LockdownReport as indented JSON.
func FormatLockdownJSON(w io.Writer, report LockdownReport) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

// FormatLockdownTable writes a concise human-readable lockdown posture table.
func FormatLockdownTable(w io.Writer, report LockdownReport) error {
	status := "PASS"
	if !report.Passed {
		status = "FAIL"
	}
	if _, err := fmt.Fprintf(w, "Lockdown Profile: %s (%s)\n", report.Profile, status); err != nil {
		return err
	}
	for _, c := range report.Checks {
		mark := "PASS"
		if !c.Passed {
			if c.Required {
				mark = "FAIL"
			} else {
				mark = "WARN"
			}
		}
		req := "optional"
		if c.Required {
			req = "required"
		}
		if _, err := fmt.Fprintf(w, "  [%s] %-32s (%s) %s\n", mark, c.ID, req, c.Summary); err != nil {
			return err
		}
	}
	return nil
}
