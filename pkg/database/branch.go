package database

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// branchMarker separates the seed prefix from the sanitized environment name.
	branchMarker = "_prv_"
	// maxBranchIdentLen matches the 63-byte PostgreSQL identifier limit.
	maxBranchIdentLen = 63
	// branchHashBytes is the number of SHA-256 bytes appended on truncation (8 hex chars).
	branchHashBytes = 4
	// defaultOrphanGrace is the grace period added beyond maxTTL before a branch is orphaned.
	defaultOrphanGrace = time.Hour
)

var (
	seedDatabaseNameRegex = regexp.MustCompile(`^[a-z][a-z0-9_]{0,45}_seed$`)
	branchIdentifierRegex = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	nonIdentCharsRegex    = regexp.MustCompile(`[^a-z0-9_]`)
	multiUnderscoreRegex  = regexp.MustCompile(`_{2,}`)
)

// ValidateSeedDatabaseName enforces that a source seed database name is strictly
// synthetic-only (matching ^[a-z][a-z0-9_]{0,45}_seed$). Non-seed names such as
// production databases, uppercase letters, hyphens, and SQL metacharacters are rejected.
func ValidateSeedDatabaseName(name string) error {
	if !seedDatabaseNameRegex.MatchString(name) {
		return fmt.Errorf("invalid seed database name %q: must match %s", name, seedDatabaseNameRegex.String())
	}
	return nil
}

// ValidateBranchIdentifier enforces that generated database, role, and table
// identifiers match ^[a-z][a-z0-9_]{0,62}$.
func ValidateBranchIdentifier(name string) error {
	if !branchIdentifierRegex.MatchString(name) {
		return fmt.Errorf("invalid branch identifier %q: must match %s", name, branchIdentifierRegex.String())
	}
	return nil
}

func sanitizeBranchComponent(raw, fallback string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.NewReplacer("-", "_", ".", "_", "/", "_", " ", "_").Replace(s)
	s = nonIdentCharsRegex.ReplaceAllString(s, "")
	s = multiUnderscoreRegex.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	if s == "" {
		return fallback
	}
	return s
}

func shortHash(parts ...string) string {
	h := sha256.New()
	for i, part := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil)[:branchHashBytes])
}

// BranchDatabaseName returns a deterministic identifier of the form
// <prefix>_prv_<sanitized_env> bounded to 63 characters. When truncation is
// required, an 8-character SHA-256 suffix derived from (sourceSeed, envName) is appended.
func BranchDatabaseName(sourceSeed, envName string) string {
	prefix := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(sourceSeed)), "_seed")
	prefix = sanitizeBranchComponent(prefix, "db")
	if prefix[0] < 'a' || prefix[0] > 'z' {
		prefix = "db_" + prefix
	}
	envPart := sanitizeBranchComponent(envName, "env")

	full := prefix + branchMarker + envPart
	if len(full) <= maxBranchIdentLen {
		return full
	}

	suffix := shortHash(sourceSeed, envName)
	hashLen := len(suffix)
	maxPrefixLen := maxBranchIdentLen - len(branchMarker) - 1 - hashLen
	if len(prefix) > maxPrefixLen {
		prefix = strings.TrimRight(prefix[:maxPrefixLen], "_")
		if prefix == "" {
			prefix = "db"
		}
	}

	remain := maxBranchIdentLen - len(prefix) - len(branchMarker) - 1 - hashLen
	if remain <= 0 {
		return prefix + branchMarker + suffix
	}
	if len(envPart) > remain {
		envPart = strings.TrimRight(envPart[:remain], "_")
	}
	if envPart == "" {
		return prefix + branchMarker + suffix
	}
	return prefix + branchMarker + envPart + "_" + suffix
}

// BranchRoleName returns a deterministic role identifier of the form
// diverge_prv_<sanitized_env> bounded to 63 characters.
func BranchRoleName(envName string) string {
	const prefix = "diverge_prv_"
	envPart := sanitizeBranchComponent(envName, "env")
	full := prefix + envPart
	if len(full) <= maxBranchIdentLen {
		return full
	}

	suffix := shortHash(envName)
	remain := maxBranchIdentLen - len(prefix) - 1 - len(suffix)
	envPart = strings.TrimRight(envPart[:remain], "_")
	if envPart == "" {
		return prefix + suffix
	}
	return prefix + envPart + "_" + suffix
}

// IsBranchDatabaseName reports whether name is a valid identifier containing
// the preview branch marker "_prv_" with non-empty prefix and suffix.
func IsBranchDatabaseName(name string) bool {
	if ValidateBranchIdentifier(name) != nil {
		return false
	}
	idx := strings.Index(name, branchMarker)
	return idx > 0 && idx+len(branchMarker) < len(name)
}

// IsOrphanedBranch reports whether branchDB matches *_prv_*, is absent from
// activeBranchDBs, and is older than maxTTL + 1h at time now.
func IsOrphanedBranch(branchDB string, createdAt, now time.Time, maxTTL time.Duration, activeBranchDBs map[string]bool) bool {
	if !IsBranchDatabaseName(branchDB) {
		return false
	}
	if activeBranchDBs[branchDB] {
		return false
	}
	if createdAt.IsZero() {
		return false
	}
	if maxTTL < 0 {
		maxTTL = 0
	}
	return now.Sub(createdAt) > maxTTL+defaultOrphanGrace
}
