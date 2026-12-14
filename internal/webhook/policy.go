package webhook

import (
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/divergedev/diverge/api/v1alpha1"
)

const (
	// LabelCreatedBy records which subsystem created an Environment ("webhook", "slash-command", "agenttask", "cli", "api").
	LabelCreatedBy = "divergedev.com/created-by"
	// LabelSourceType records the provenance class of an Environment ("mr", "local", "agenttask", "manual").
	LabelSourceType = "divergedev.com/source-type"

	annotationHibernateAfter = "divergedev.com/hibernate-after"
)

// MRWebhookMode controls whether pull/merge request webhook events create new Environments.
type MRWebhookMode string

const (
	// MRModeAuto creates preview Environments on open/reopen/update (legacy default).
	MRModeAuto MRWebhookMode = "auto"
	// MRModeNonDraft creates preview Environments only on non-draft MRs/PRs.
	MRModeNonDraft MRWebhookMode = "non-draft"
	// MRModeOptIn never auto-creates previews unless a required label is present (or via /diverge preview).
	MRModeOptIn MRWebhookMode = "opt-in"
)

// ParseMRWebhookMode parses and validates an MR webhook mode string.
func ParseMRWebhookMode(raw string) (MRWebhookMode, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return MRModeAuto, nil
	}
	switch MRWebhookMode(trimmed) {
	case MRModeAuto, MRModeNonDraft, MRModeOptIn:
		return MRWebhookMode(trimmed), nil
	default:
		return "", fmt.Errorf("invalid webhook MR mode %q (must be auto, non-draft, or opt-in)", raw)
	}
}

// WebhookAdmissionPolicy filters whether SCM MR/PR events may create new preview Environments.
// Deletion events (merge/close) are never blocked by this policy.
type WebhookAdmissionPolicy struct {
	MRMode                MRWebhookMode
	RequireLabel          string
	IgnoreDrafts          bool
	AllowedMRUsers        []string
	BlockedMRUsers        []string
	IgnoreBranchPrefixes  []string
	IgnoreMetadataUpdates bool
}

// MRMetadata carries normalized SCM MR/PR attributes evaluated by WebhookAdmissionPolicy.
type MRMetadata struct {
	Title    string
	Branch   string
	Draft    bool
	UserID   string
	Username string
	IsBot    bool
	Labels   []string
	Exists   bool
}

// EffectiveMode returns the configured MRWebhookMode, defaulting to MRModeAuto.
func (p WebhookAdmissionPolicy) EffectiveMode() MRWebhookMode {
	if p.MRMode == "" {
		return MRModeAuto
	}
	return p.MRMode
}

// IsDraftTitle reports whether a PR/MR title carries a Draft: or WIP: prefix.
func IsDraftTitle(title string) bool {
	upper := strings.ToUpper(strings.TrimSpace(title))
	return strings.HasPrefix(upper, "DRAFT:") ||
		strings.HasPrefix(upper, "[DRAFT]") ||
		strings.HasPrefix(upper, "WIP:") ||
		strings.HasPrefix(upper, "[WIP]")
}

func matchesIdentityList(list []string, userID, username string) bool {
	uid := strings.TrimSpace(userID)
	uname := strings.TrimSpace(username)
	for _, entry := range list {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if uid != "" && trimmed == uid {
			return true
		}
		if uname != "" && strings.EqualFold(trimmed, uname) {
			return true
		}
	}
	return false
}

func hasRequiredLabel(labels []string, required string) bool {
	req := strings.TrimSpace(required)
	if req == "" {
		return false
	}
	for _, lbl := range labels {
		if strings.EqualFold(strings.TrimSpace(lbl), req) {
			return true
		}
	}
	return false
}

// EvaluateMR evaluates whether an MR/PR event should proceed with creating or syncing an Environment.
// Existing Environments are always allowed to sync (callers filter IgnoreMetadataUpdates separately).
func (p WebhookAdmissionPolicy) EvaluateMR(meta MRMetadata) (bool, string) {
	if meta.Exists {
		return true, "existing_environment"
	}

	if matchesIdentityList(p.BlockedMRUsers, meta.UserID, meta.Username) {
		return false, "blocked_user"
	}
	if len(p.AllowedMRUsers) > 0 && !matchesIdentityList(p.AllowedMRUsers, meta.UserID, meta.Username) {
		return false, "user_not_allowed"
	}
	branch := strings.TrimSpace(meta.Branch)
	for _, prefix := range p.IgnoreBranchPrefixes {
		trimmed := strings.TrimSpace(prefix)
		if trimmed != "" && strings.HasPrefix(branch, trimmed) {
			return false, "ignored_branch_prefix"
		}
	}

	isDraft := meta.Draft || IsDraftTitle(meta.Title)
	mode := p.EffectiveMode()
	if (p.IgnoreDrafts || mode == MRModeNonDraft) && isDraft {
		return false, "draft_mr"
	}
	hasLabel := strings.TrimSpace(p.RequireLabel) == "" || hasRequiredLabel(meta.Labels, p.RequireLabel)
	if mode == MRModeOptIn {
		if strings.TrimSpace(p.RequireLabel) == "" || !hasLabel {
			return false, "opt_in_required"
		}
	} else if !hasLabel {
		return false, "required_label_missing"
	}
	return true, "allowed"
}

// ApplyDefaultLifecycle stamps provenance labels and default TTL / hibernate-after when unset.
func ApplyDefaultLifecycle(env *v1alpha1.Environment, defaultTTL, defaultHibernateAfter time.Duration, createdBy, sourceType string) {
	if env == nil {
		return
	}
	if env.Labels == nil {
		env.Labels = make(map[string]string)
	}
	if createdBy != "" && env.Labels[LabelCreatedBy] == "" {
		env.Labels[LabelCreatedBy] = createdBy
	}
	if sourceType != "" && env.Labels[LabelSourceType] == "" {
		env.Labels[LabelSourceType] = sourceType
	}
	if defaultTTL > 0 && env.Spec.Lifecycle.TTL == nil {
		env.Spec.Lifecycle.TTL = &metav1.Duration{Duration: defaultTTL}
	}
	if defaultHibernateAfter > 0 {
		if env.Annotations == nil {
			env.Annotations = make(map[string]string)
		}
		if strings.TrimSpace(env.Annotations[annotationHibernateAfter]) == "" {
			env.Annotations[annotationHibernateAfter] = defaultHibernateAfter.String()
		}
	}
}
