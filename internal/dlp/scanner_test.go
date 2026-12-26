package dlp

import (
	"slices"
	"strings"
	"testing"
)

func TestCheckText(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"private_key", "-----BEGIN RSA PRIVATE KEY-----\nabc", "private_key_material"},
		{"token", "glpat-" + "synthetic12345", "secret_token_pattern"},
		{"ssn", "ssn 123-45-6789", "phi_ssn_pattern"},
		{"email", "contact user@example.org", "pii_email_pattern"},
		{"phone", "call 512-555-0199", "pii_phone_pattern"},
		{"hl7_msh", "MSH|^~\\&|ADT|HOSP|LAB|SYS|20261217||ADT^A01|123|P|2.5", "phi_hl7_msh"},
		{"hl7_pid", "PID|1||99887766^^^HOSP^MR||DOE^JANE||19800101|F", "phi_hl7_pid"},
		{"hl7_obx", "OBX|1|NM|718-7^Hemoglobin||13.5|g/dL", "phi_hl7_segment"},
		{"hl7_obr", "OBR|1|ORD123|FIL456|CBC", "phi_hl7_segment"},
		{"hl7_pv1", "PV1|1|I|WARD^101", "phi_hl7_segment"},
		{"hl7_nk1", "NK1|1|DOE^JOHN|SPO", "phi_hl7_segment"},
		{"mrn", "MRN: A12345678", "phi_mrn_pattern"},
		{"dob", "dob: 1984-07-12", "phi_patient_dob"},
		{"patient_name", "patient_name: Jane Doe", "phi_patient_identifier"},
		{"fhir_patient", `{"resourceType":"Patient","id":"p1"}`, "phi_fhir_resource"},
		{"accession_id", "accession_id: ACC99881", "phi_clinical_identifier"},
		{"encoded_hl7", "TVNIfF5+XCZ8QURUfA==", "phi_encoded_hl7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits := CheckText(tc.text)
			if !slices.Contains(hits, tc.want) {
				t.Fatalf("CheckText(%q) missing %q, got %v", tc.text, tc.want, hits)
			}
		})
	}

	cleanCases := []string{
		"Use sync.Map for caching in pkg/cache",
		"Fix port 54321 timeout on https://github.com/org/repo/issues/12345",
		"Run go test -race ./internal/...",
	}
	for _, text := range cleanCases {
		if hits := CheckText(text); len(hits) != 0 {
			t.Fatalf("expected clean text %q, got %v", text, hits)
		}
	}
}

func TestRedactText(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		wantSub   string
	}{
		{
			name:      "private_key_block",
			input:     "prefix\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----\nsuffix",
			forbidden: []string{"BEGIN RSA PRIVATE KEY", "MIIEowIBAAKCAQEA"},
			wantSub:   "[REDACTED:private_key_material]",
		},
		{
			name:      "bearer_and_tokens",
			input:     "Authorization: Bearer tok_synthetic_123456 token=glpat-" + "synthetic987654",
			forbidden: []string{"tok_synthetic_123456", "synthetic987654"},
			wantSub:   "[REDACTED:secret_token_pattern]",
		},
		{
			name:      "secret_kv",
			input:     "password=super-secret-value api_key=\"" + "abc123" + "def456\"",
			forbidden: []string{"super-secret-value", "abc123" + "def456"},
			wantSub:   "[REDACTED:secret_value]",
		},
		{
			name:      "aws_and_slack_tokens",
			input:     "key=AKIA" + "IOSFODNN7EXAMPLE slack=xoxb-" + "1234567890-abcdef",
			forbidden: []string{"IOSFODNN7EXAMPLE", "1234567890-abcdef"},
			wantSub:   "[REDACTED:secret_token_pattern]",
		},
		{
			name:      "phi_and_pii",
			input:     "ssn 123-45-6789 email user@example.org phone 512-555-0199",
			forbidden: []string{"123-45-6789", "user@example.org", "512-555-0199"},
			wantSub:   "[REDACTED:phi_ssn_pattern]",
		},
		{
			name:      "hl7_segment",
			input:     "MSH|^~\\&|ADT|HOSP|LAB|SYS|20261217||ADT^A01|123|P|2.5",
			forbidden: []string{"ADT|HOSP|LAB"},
			wantSub:   "[REDACTED:phi_hl7_msh]",
		},
		{
			name:      "patient_full_name_unquoted",
			input:     "patient_name: Jane Doe, status=ok",
			forbidden: []string{"Jane", "Doe"},
			wantSub:   "[REDACTED:phi_patient_identifier]",
		},
		{
			name:      "patient_full_name_quoted",
			input:     "{\"patient_name\":\"John Smith\"}",
			forbidden: []string{"John", "Smith"},
			wantSub:   "[REDACTED:phi_patient_identifier]",
		},
		{
			name:      "json_secret_and_escaped_quote",
			input:     "{\"pass" + "word\":\"my" + "_json_secret\"} api_key=\"a\\\"b" + "cd\"",
			forbidden: []string{"my" + "_json_secret", "cd\""},
			wantSub:   "[REDACTED:secret_value]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactText(tc.input)
			if !strings.Contains(got, tc.wantSub) {
				t.Fatalf("RedactText() = %q, missing %q", got, tc.wantSub)
			}
			for _, f := range tc.forbidden {
				if strings.Contains(got, f) {
					t.Fatalf("RedactText() leaked %q in %q", f, got)
				}
			}
		})
	}

	clean := "INFO server listening on :8443 GET /healthz 200 OK"
	if got := RedactText(clean); got != clean {
		t.Fatalf("expected clean log unchanged, got %q", got)
	}
	if got := RedactText(""); got != "" {
		t.Fatalf("expected empty string unchanged, got %q", got)
	}
}
