package v1alpha1

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateEnvironment(t *testing.T) {
	tests := []struct {
		name      string
		env       *Environment
		wantErrs  int
		wantField string
	}{
		{
			name: "valid minimal environment",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Project:  "org/repo",
						Branch:   "feat/test",
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "valid environment with same-namespace SecretRefs and subdomain",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "preview",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "gitlab",
						Branch:   "main",
					},
					Routing: EnvironmentRouting{
						Mode:       "subdomain",
						BaseDomain: "preview.example.com",
					},
					Deploy: EnvironmentDeploy{
						Manifests: &ManifestSource{
							Type: "url",
							URL:  "https://example.com/manifests.yaml",
						},
						EnvFrom: []SecretRef{
							{Name: "app-secret", Namespace: "preview"},
							{Name: "default-ns-secret"},
						},
					},
					Database: EnvironmentDatabase{
						Atlas: &AtlasSpec{
							Mode:               "versioned",
							MigrationConfigMap: "migrations-cm",
						},
						MigrationJob: &MigrationJobSpec{
							Image: "migrate/migrate:v4",
							EnvFrom: []SecretRef{
								{Name: "db-secret", Namespace: "preview"},
							},
						},
					},
					ServiceConfig: &ServicePreviewConfig{
						ServiceName: "api",
						Port:        8080,
						Image:       "api:v1",
						Endpoint:    "100.64.0.1:8080",
					},
					EnvFrom: []SecretRef{
						{Name: "env-secret", Namespace: "preview"},
					},
				},
			},
			wantErrs: 0,
		},
		{
			name: "blocked namespace kube-system",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "kube-system",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Branch:   "main",
					},
				},
			},
			wantErrs:  1,
			wantField: "metadata.namespace",
		},
		{
			name: "missing source provider and branch",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{},
			},
			wantErrs:  2,
			wantField: "spec.source.provider",
		},
		{
			name: "unsupported source provider",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "bitbucket",
						Branch:   "main",
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.source.provider",
		},
		{
			name: "cross-namespace SecretRef in spec.envFrom",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "team-a",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Branch:   "main",
					},
					EnvFrom: []SecretRef{
						{Name: "other-secret", Namespace: "team-b"},
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.envFrom[0].namespace",
		},
		{
			name: "cross-namespace SecretRef in spec.deploy.envFrom and migrationJob.envFrom",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "team-a",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Branch:   "main",
					},
					Deploy: EnvironmentDeploy{
						EnvFrom: []SecretRef{
							{Name: "deploy-secret", Namespace: "kube-system"},
						},
					},
					Database: EnvironmentDatabase{
						MigrationJob: &MigrationJobSpec{
							EnvFrom: []SecretRef{
								{Name: "db-secret", Namespace: "prod"},
							},
						},
					},
				},
			},
			wantErrs:  2,
			wantField: "cross-namespace SecretRef is not allowed",
		},
		{
			name: "subdomain routing without baseDomain",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Branch:   "main",
					},
					Routing: EnvironmentRouting{
						Mode: "subdomain",
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.routing.baseDomain",
		},
		{
			name: "atlas versioned without migrationConfigMap",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Branch:   "main",
					},
					Database: EnvironmentDatabase{
						Atlas: &AtlasSpec{
							Mode: "versioned",
						},
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.database.atlas.migrationConfigMap",
		},
		{
			name: "atlas declarative without schemaConfigMap",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Branch:   "main",
					},
					Database: EnvironmentDatabase{
						Atlas: &AtlasSpec{
							Mode: "declarative",
						},
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.database.atlas.schemaConfigMap",
		},
		{
			name: "manifests url without url value",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Branch:   "main",
					},
					Deploy: EnvironmentDeploy{
						Manifests: &ManifestSource{
							Type: "url",
						},
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.deploy.manifests.url",
		},
		{
			name: "manifests url with invalid scheme",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "github",
						Branch:   "main",
					},
					Deploy: EnvironmentDeploy{
						Manifests: &ManifestSource{
							Type: "url",
							URL:  "ftp://example.com/manifests.yaml",
						},
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.deploy.manifests.url",
		},
		{
			name: "invalid serviceConfig endpoint",
			env: &Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: "default",
				},
				Spec: EnvironmentSpec{
					Source: EnvironmentSource{
						Provider: "local",
						Branch:   "dev",
					},
					ServiceConfig: &ServicePreviewConfig{
						ServiceName: "api",
						Endpoint:    "invalid-endpoint",
					},
				},
			},
			wantErrs:  1,
			wantField: "spec.serviceConfig.endpoint",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := ValidateEnvironment(tt.env)
			if len(errs) != tt.wantErrs {
				t.Errorf("got %d errors, want %d:\n%v", len(errs), tt.wantErrs, errs)
				return
			}
			if tt.wantField != "" && len(errs) > 0 {
				found := false
				for _, e := range errs {
					if contains(e.Field, tt.wantField) || contains(e.Detail, tt.wantField) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected error mentioning %q, got: %v", tt.wantField, errs)
				}
			}
		})
	}
}

func TestEnvironmentValidatorLifecycle(t *testing.T) {
	v := &environmentValidator{}
	ctx := context.Background()

	validEnv := &Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-1",
			Namespace: "default",
		},
		Spec: EnvironmentSpec{
			Source: EnvironmentSource{
				Provider: "github",
				Branch:   "main",
			},
		},
	}

	if _, err := v.ValidateCreate(ctx, validEnv); err != nil {
		t.Errorf("ValidateCreate on valid env returned error: %v", err)
	}

	invalidEnv := &Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-1",
			Namespace: "kube-system",
		},
		Spec: EnvironmentSpec{
			Source: EnvironmentSource{
				Provider: "github",
				Branch:   "main",
			},
		},
	}

	if _, err := v.ValidateCreate(ctx, invalidEnv); err == nil {
		t.Error("ValidateCreate on invalid env expected error, got nil")
	}

	if _, err := v.ValidateUpdate(ctx, validEnv, invalidEnv); err == nil {
		t.Error("ValidateUpdate to invalid env expected error, got nil")
	}

	if _, err := v.ValidateUpdate(ctx, validEnv, validEnv); err != nil {
		t.Errorf("ValidateUpdate to valid env returned error: %v", err)
	}

	if _, err := v.ValidateDelete(ctx, invalidEnv); err != nil {
		t.Errorf("ValidateDelete returned error: %v", err)
	}

	now := metav1.Now()
	deletingInvalidEnv := invalidEnv.DeepCopy()
	deletingInvalidEnv.DeletionTimestamp = &now
	if _, err := v.ValidateUpdate(ctx, invalidEnv, deletingInvalidEnv); err != nil {
		t.Errorf("ValidateUpdate on deleting env returned error: %v", err)
	}
}

func TestEnvironmentValidateUpdate_ClusterRefImmutability(t *testing.T) {
	v := &environmentValidator{}
	ctx := context.Background()

	provisionedWest := &Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-west",
			Namespace: "default",
		},
		Spec: EnvironmentSpec{
			Source: EnvironmentSource{Provider: "github", Branch: "feat/a"},
			Deploy: EnvironmentDeploy{
				ClusterRef: &ClusterTargetRef{
					Name: "us-west",
					KubeconfigSecretRef: &SecretRef{
						Name: "west-kubeconfig",
					},
				},
			},
		},
		Status: EnvironmentStatus{
			TargetCluster: "us-west",
		},
	}

	// Moving from us-west to us-east after TargetCluster is recorded must be rejected.
	movedEast := provisionedWest.DeepCopy()
	movedEast.Spec.Deploy.ClusterRef = &ClusterTargetRef{
		Name: "us-east",
		KubeconfigSecretRef: &SecretRef{
			Name: "east-kubeconfig",
		},
	}
	if _, err := v.ValidateUpdate(ctx, provisionedWest, movedEast); err == nil {
		t.Fatal("expected error moving provisioned Environment from us-west to us-east, got nil")
	}

	// Clearing clusterRef back to local after TargetCluster is recorded must also be rejected.
	movedLocal := provisionedWest.DeepCopy()
	movedLocal.Spec.Deploy.ClusterRef = nil
	if _, err := v.ValidateUpdate(ctx, provisionedWest, movedLocal); err == nil {
		t.Fatal("expected error clearing clusterRef on provisioned Environment, got nil")
	}

	// Canonical equivalent (explicit same namespace) must remain allowed.
	sameCanonical := provisionedWest.DeepCopy()
	sameCanonical.Spec.Deploy.ClusterRef.KubeconfigSecretRef.Namespace = "default"
	sameCanonical.Spec.Source.CommitSHA = "deadbeef"
	if _, err := v.ValidateUpdate(ctx, provisionedWest, sameCanonical); err != nil {
		t.Fatalf("expected canonical same-cluster update to succeed, got: %v", err)
	}

	// Before TargetCluster is assigned (e.g. repairing an unprovisioned reference), updating clusterRef is allowed.
	unprovisioned := provisionedWest.DeepCopy()
	unprovisioned.Status.TargetCluster = ""
	if _, err := v.ValidateUpdate(ctx, unprovisioned, movedEast); err != nil {
		t.Fatalf("expected repairing unprovisioned clusterRef to succeed, got: %v", err)
	}

	// Deleting Environment must still block clusterRef mutation so teardown cleans up the original spoke,
	// while permitting finalizer/metadata updates when clusterRef is unchanged.
	delNow := metav1.Now()
	deletingMoved := movedEast.DeepCopy()
	deletingMoved.DeletionTimestamp = &delNow
	if _, err := v.ValidateUpdate(ctx, provisionedWest, deletingMoved); err == nil {
		t.Fatal("expected deleting Environment to still reject clusterRef mutation when TargetCluster is assigned")
	}

	deletingSameCluster := provisionedWest.DeepCopy()
	deletingSameCluster.DeletionTimestamp = &delNow
	deletingSameCluster.Spec.Source.Provider = "" // structural checks remain skipped on deletion
	if _, err := v.ValidateUpdate(ctx, provisionedWest, deletingSameCluster); err != nil {
		t.Fatalf("expected deleting Environment with unchanged clusterRef to succeed, got: %v", err)
	}

	// Remote clusterRef resolving to reserved "local" sentinel must be rejected at admission.
	sentinelExplicit := &Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-sentinel", Namespace: "default"},
		Spec: EnvironmentSpec{
			Source: EnvironmentSource{Provider: "github", Branch: "feat/a"},
			Deploy: EnvironmentDeploy{
				ClusterRef: &ClusterTargetRef{
					Name:                "local",
					KubeconfigSecretRef: &SecretRef{Name: "spoke-secret"},
				},
			},
		},
	}
	if _, err := v.ValidateCreate(ctx, sentinelExplicit); err == nil {
		t.Fatal("expected remote clusterRef named \"local\" to be rejected")
	}

	sentinelViaSecretName := &Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-sentinel-sec", Namespace: "default"},
		Spec: EnvironmentSpec{
			Source: EnvironmentSource{Provider: "github", Branch: "feat/a"},
			Deploy: EnvironmentDeploy{
				ClusterRef: &ClusterTargetRef{
					KubeconfigSecretRef: &SecretRef{Name: "local"},
				},
			},
		},
	}
	if _, err := v.ValidateCreate(ctx, sentinelViaSecretName); err == nil {
		t.Fatal("expected remote clusterRef with blank name and kubeconfigSecretRef \"local\" to be rejected")
	}

	// Explicit local hub reference (no kubeconfigSecretRef) remains valid.
	explicitLocalHub := &Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-local", Namespace: "default"},
		Spec: EnvironmentSpec{
			Source: EnvironmentSource{Provider: "github", Branch: "feat/a"},
			Deploy: EnvironmentDeploy{
				ClusterRef: &ClusterTargetRef{Name: "local"},
			},
		},
	}
	if _, err := v.ValidateCreate(ctx, explicitLocalHub); err != nil {
		t.Fatalf("expected local hub clusterRef without kubeconfigSecretRef to be allowed, got: %v", err)
	}

	// serviceConfig.tunnel is allowed alone, and rejected when combined with endpoint.
	tunnelOnly := &Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-tunnel", Namespace: "default"},
		Spec: EnvironmentSpec{
			Source: EnvironmentSource{Provider: "local", Branch: "feat/a"},
			ServiceConfig: &ServicePreviewConfig{
				ServiceName: "api",
				Port:        8080,
				Tunnel:      true,
			},
		},
	}
	if _, err := v.ValidateCreate(ctx, tunnelOnly); err != nil {
		t.Fatalf("expected serviceConfig.tunnel without endpoint to be allowed, got: %v", err)
	}

	tunnelAndEndpoint := tunnelOnly.DeepCopy()
	tunnelAndEndpoint.Spec.ServiceConfig.Endpoint = "100.64.1.2:8080"
	if _, err := v.ValidateCreate(ctx, tunnelAndEndpoint); err == nil {
		t.Fatal("expected serviceConfig.tunnel combined with endpoint to be rejected")
	}

	// serviceConfig.cloneBaseline validation cases.
	cloneValid := &Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-clone", Namespace: "diverge-previews"},
		Spec: EnvironmentSpec{
			Source: EnvironmentSource{Provider: "gitlab", Branch: "feat/clone"},
			Deploy: EnvironmentDeploy{Namespace: "same"},
			ServiceConfig: &ServicePreviewConfig{
				CloneBaseline: true,
				ServiceName:   "directory-service",
				Namespace:     "directory-service",
				Port:          8080,
				Image:         "harbor.example.com/previews/directory-service:abc123",
			},
		},
	}
	if _, err := v.ValidateCreate(ctx, cloneValid); err != nil {
		t.Fatalf("expected valid cloneBaseline environment to pass, got: %v", err)
	}

	cloneMissingNS := cloneValid.DeepCopy()
	cloneMissingNS.Spec.ServiceConfig.Namespace = ""
	if _, err := v.ValidateCreate(ctx, cloneMissingNS); err == nil {
		t.Fatal("expected cloneBaseline without namespace to be rejected")
	}

	cloneInvalidNS := cloneValid.DeepCopy()
	cloneInvalidNS.Spec.ServiceConfig.Namespace = "Invalid_NS"
	if _, err := v.ValidateCreate(ctx, cloneInvalidNS); err == nil {
		t.Fatal("expected cloneBaseline with non-DNS-1123 namespace to be rejected")
	}

	cloneMissingSvc := cloneValid.DeepCopy()
	cloneMissingSvc.Spec.ServiceConfig.ServiceName = ""
	if _, err := v.ValidateCreate(ctx, cloneMissingSvc); err == nil {
		t.Fatal("expected cloneBaseline without serviceName to be rejected")
	}

	cloneWithTunnel := cloneValid.DeepCopy()
	cloneWithTunnel.Spec.ServiceConfig.Tunnel = true
	if _, err := v.ValidateCreate(ctx, cloneWithTunnel); err == nil {
		t.Fatal("expected cloneBaseline with tunnel to be rejected")
	}

	cloneWithEndpoint := cloneValid.DeepCopy()
	cloneWithEndpoint.Spec.ServiceConfig.Endpoint = "100.64.1.2:8080"
	if _, err := v.ValidateCreate(ctx, cloneWithEndpoint); err == nil {
		t.Fatal("expected cloneBaseline with endpoint to be rejected")
	}

	cloneWithCreateNS := cloneValid.DeepCopy()
	cloneWithCreateNS.Spec.Deploy.Namespace = "create"
	if _, err := v.ValidateCreate(ctx, cloneWithCreateNS); err == nil {
		t.Fatal("expected cloneBaseline with deploy.namespace=create to be rejected")
	}

	cloneBlockedNS := cloneValid.DeepCopy()
	cloneBlockedNS.Spec.ServiceConfig.Namespace = "kube-system"
	if _, err := v.ValidateCreate(ctx, cloneBlockedNS); err == nil {
		t.Fatal("expected cloneBaseline targeting blocked namespace kube-system to be rejected")
	}

	// Workload namespace becomes immutable once provisioned.
	provisioned := cloneValid.DeepCopy()
	provisioned.Status.Phase = PhaseRunning
	sameNSUpdate := provisioned.DeepCopy()
	sameNSUpdate.Spec.ServiceConfig.Image = "harbor.example.com/previews/directory-service:def456"
	if _, err := v.ValidateUpdate(ctx, provisioned, sameNSUpdate); err != nil {
		t.Fatalf("expected update keeping effective workload namespace to pass, got: %v", err)
	}

	changedNSUpdate := provisioned.DeepCopy()
	changedNSUpdate.Spec.ServiceConfig.Namespace = "other-service"
	if _, err := v.ValidateUpdate(ctx, provisioned, changedNSUpdate); err == nil {
		t.Fatal("expected ValidateUpdate changing effective workload namespace after provisioning to be rejected")
	}

	// stripBaselineSecrets and serviceAccountName validation.
	stripValid := cloneValid.DeepCopy()
	stripValid.Spec.ServiceConfig.StripBaselineSecrets = true
	stripValid.Spec.ServiceConfig.ServiceAccountName = "preview-sa"
	if _, err := v.ValidateCreate(ctx, stripValid); err != nil {
		t.Fatalf("expected valid stripBaselineSecrets + serviceAccountName to pass, got: %v", err)
	}

	stripWithoutClone := cloneValid.DeepCopy()
	stripWithoutClone.Spec.ServiceConfig.CloneBaseline = false
	stripWithoutClone.Spec.ServiceConfig.StripBaselineSecrets = true
	if _, err := v.ValidateCreate(ctx, stripWithoutClone); err == nil {
		t.Fatal("expected stripBaselineSecrets without cloneBaseline to be rejected")
	}

	saWithoutClone := cloneValid.DeepCopy()
	saWithoutClone.Spec.ServiceConfig.CloneBaseline = false
	saWithoutClone.Spec.ServiceConfig.ServiceAccountName = "preview-sa"
	if _, err := v.ValidateCreate(ctx, saWithoutClone); err == nil {
		t.Fatal("expected serviceAccountName without cloneBaseline to be rejected")
	}

	saInvalid := cloneValid.DeepCopy()
	saInvalid.Spec.ServiceConfig.ServiceAccountName = "Invalid_SA"
	if _, err := v.ValidateCreate(ctx, saInvalid); err == nil {
		t.Fatal("expected invalid DNS-1123 serviceAccountName to be rejected")
	}
}
