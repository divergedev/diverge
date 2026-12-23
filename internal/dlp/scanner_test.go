package dlp

import (
	"slices"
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
