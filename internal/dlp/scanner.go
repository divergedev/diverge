package dlp

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

var (
	privateKeyRe   = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	tokenRe        = regexp.MustCompile(`\b(?:glpat-|ghp_|github_pat_|AIza|sk-)[A-Za-z0-9_-]+`)
	ssnRe          = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	emailRe        = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`)
	phoneRe        = regexp.MustCompile(`(?:\+?1[-.\s]?)?\(?\d{3}\)?[-.\s]\d{3}[-.\s]\d{4}\b`)
	hl7MSHRe       = regexp.MustCompile(`(?m)(?:^|[\s:;,"'(])MSH\|[^\r\n]*`)
	hl7PIDRe       = regexp.MustCompile(`(?m)(?:^|[\s:;,"'(])PID\|[^\r\n]*`)
	hl7SegmentRe   = regexp.MustCompile(`(?m)(?:^|[\s:;,"'(])(?:OBX|OBR|PV1|NK1)\|[^\r\n]*`)
	mrnRe          = regexp.MustCompile(`(?i)\b(?:mrn|medical[\s_-]?record[\s_-]?(?:number|no|id))\s*[:=#]?\s*[A-Z0-9-]{4,}`)
	patientDOBRe   = regexp.MustCompile(`(?i)\b(?:dob|date[\s_-]?of[\s_-]?birth|patient[\s_-]?birth(?:date)?)\s*[:=#]?\s*(?:\d{4}[-/]\d{2}[-/]\d{2}|\d{2}[-/]\d{2}[-/]\d{4})`)
	patientNameRe  = regexp.MustCompile(`(?i)\b(?:patient[\s_-]?name|patient[\s_-]?id|first[\s_-]?name|last[\s_-]?name)\s*[:=#]\s*\S+`)
	fhirResourceRe = regexp.MustCompile(`(?i)"resourceType"\s*:\s*"(?:Patient|Observation|DiagnosticReport|DocumentReference|Condition|Encounter|MedicationRequest|AllergyIntolerance)"`)
	clinicalIDRe   = regexp.MustCompile(`(?i)\b(?:acc(?:ession)?|enc(?:ounter)?|chart)[\s_-]?(?:number|no|id)\s*[:=#]\s*[A-Z0-9-]{4,}`)
	encodedHL7Re   = regexp.MustCompile(`(?:TVNIf|UElEf)[A-Za-z0-9+/=]{6,}`)

	// Redaction-only patterns (broader than CheckText to avoid leaking values in log snapshots).
	privateKeyBlockRe   = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	bearerTokenRe       = regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/-]+=*`)
	awsAccessKeyRe      = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	slackTokenRe        = regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]+\b`)
	secretKVRe          = regexp.MustCompile(`(?i)(?:"(password|passwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret)"|'(password|passwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret)'|\b(password|passwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret))(\s*[:=]\s*)(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|[^\s,;}]+)`)
	patientNameRedactRe = regexp.MustCompile(`(?i)(?:"(?:patient[\s_-]?name|patient[\s_-]?id|first[\s_-]?name|last[\s_-]?name)"|'(?:patient[\s_-]?name|patient[\s_-]?id|first[\s_-]?name|last[\s_-]?name)'|\b(?:patient[\s_-]?name|patient[\s_-]?id|first[\s_-]?name|last[\s_-]?name))(\s*[:=#]\s*)(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|[^\r\n,;}]+)`)
)

// RedactText replaces detected secrets, PII, HL7 segments, FHIR resource markers,
// and PHI patterns with redaction placeholders for safe bounded log snapshots.
func RedactText(raw string) string {
	if raw == "" {
		return ""
	}
	out := raw
	out = privateKeyBlockRe.ReplaceAllString(out, "[REDACTED:private_key_material]")
	out = privateKeyRe.ReplaceAllString(out, "[REDACTED:private_key_material]")
	out = bearerTokenRe.ReplaceAllString(out, "$1 [REDACTED:secret_token_pattern]")
	out = awsAccessKeyRe.ReplaceAllString(out, "[REDACTED:secret_token_pattern]")
	out = slackTokenRe.ReplaceAllString(out, "[REDACTED:secret_token_pattern]")
	out = tokenRe.ReplaceAllString(out, "[REDACTED:secret_token_pattern]")
	out = secretKVRe.ReplaceAllStringFunc(out, func(match string) string {
		sub := secretKVRe.FindStringSubmatchIndex(match)
		if len(sub) >= 10 && sub[8] >= 0 && sub[9] >= 0 {
			return match[:sub[9]] + "[REDACTED:secret_value]"
		}
		return "[REDACTED:secret_value]"
	})
	out = hl7MSHRe.ReplaceAllString(out, "[REDACTED:phi_hl7_msh]")
	out = hl7PIDRe.ReplaceAllString(out, "[REDACTED:phi_hl7_pid]")
	out = hl7SegmentRe.ReplaceAllString(out, "[REDACTED:phi_hl7_segment]")
	out = encodedHL7Re.ReplaceAllString(out, "[REDACTED:phi_encoded_hl7]")
	out = fhirResourceRe.ReplaceAllString(out, "[REDACTED:phi_fhir_resource]")
	out = ssnRe.ReplaceAllString(out, "[REDACTED:phi_ssn_pattern]")
	out = mrnRe.ReplaceAllString(out, "[REDACTED:phi_mrn_pattern]")
	out = patientDOBRe.ReplaceAllString(out, "[REDACTED:phi_patient_dob]")
	out = patientNameRedactRe.ReplaceAllString(out, "[REDACTED:phi_patient_identifier]")
	out = clinicalIDRe.ReplaceAllString(out, "[REDACTED:phi_clinical_identifier]")
	out = emailRe.ReplaceAllString(out, "[REDACTED:pii_email_pattern]")
	out = phoneRe.ReplaceAllString(out, "[REDACTED:pii_phone_pattern]")
	return out
}

// CheckText scans arbitrary text for secrets, PII, HL7 segments, FHIR payloads, and PHI patterns,
// returning sorted deduplicated violation codes. Scanning is strictly fail-closed (no sanitization).
func CheckText(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var hits []string
	if privateKeyRe.MatchString(raw) {
		hits = append(hits, "private_key_material")
	}
	if tokenRe.MatchString(raw) {
		hits = append(hits, "secret_token_pattern")
	}
	if ssnRe.MatchString(raw) {
		hits = append(hits, "phi_ssn_pattern")
	}
	if emailRe.MatchString(raw) {
		hits = append(hits, "pii_email_pattern")
	}
	if phoneRe.MatchString(raw) {
		hits = append(hits, "pii_phone_pattern")
	}
	if hl7MSHRe.MatchString(raw) {
		hits = append(hits, "phi_hl7_msh")
	}
	if hl7PIDRe.MatchString(raw) {
		hits = append(hits, "phi_hl7_pid")
	}
	if hl7SegmentRe.MatchString(raw) {
		hits = append(hits, "phi_hl7_segment")
	}
	if mrnRe.MatchString(raw) {
		hits = append(hits, "phi_mrn_pattern")
	}
	if patientDOBRe.MatchString(raw) {
		hits = append(hits, "phi_patient_dob")
	}
	if patientNameRe.MatchString(raw) {
		hits = append(hits, "phi_patient_identifier")
	}
	if fhirResourceRe.MatchString(raw) {
		hits = append(hits, "phi_fhir_resource")
	}
	if clinicalIDRe.MatchString(raw) {
		hits = append(hits, "phi_clinical_identifier")
	}
	if encodedHL7Re.MatchString(raw) {
		hits = append(hits, "phi_encoded_hl7")
	}
	if len(hits) == 0 {
		return nil
	}
	sort.Strings(hits)
	return slices.Compact(hits)
}
