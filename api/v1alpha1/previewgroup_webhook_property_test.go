package v1alpha1

import (
	"testing"
	"testing/quick"
)

func TestValidatePreviewGroup_LocalEmptyEndpointAllowed(t *testing.T) {
	f := func(endpoint string) bool {
		pg := &PreviewGroup{
			Spec: PreviewGroupSpec{
				Services: []PreviewGroupServiceSpec{
					{
						Name:     "test",
						Mode:     ServiceModeLocal,
						Endpoint: endpoint,
					},
				},
			},
		}

		errs := validatePreviewGroup(pg)
		// Empty endpoint is valid for tunnel-backed local mode; non-empty must never trigger FieldValueRequired.
		for _, e := range errs {
			if e.Field == "spec.services[0].endpoint" && e.Type == "FieldValueRequired" {
				return false
			}
		}
		if endpoint == "" {
			for _, e := range errs {
				if e.Field == "spec.services[0].endpoint" {
					return false
				}
			}
		}
		return true
	}
	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}

func TestValidatePreviewGroup_ValidImageAlwaysHasImage(t *testing.T) {
	f := func(image string) bool {
		pg := &PreviewGroup{
			Spec: PreviewGroupSpec{
				Services: []PreviewGroupServiceSpec{
					{
						Name:  "test",
						Mode:  ServiceModeImage, // Image mode
						Image: image,
					},
				},
			},
		}

		errs := validatePreviewGroup(pg)
		if image == "" {
			return len(errs) > 0
		}

		for _, e := range errs {
			if e.Field == "spec.services[0].image" && e.Type == "FieldValueRequired" {
				return false
			}
		}
		return true
	}
	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}
