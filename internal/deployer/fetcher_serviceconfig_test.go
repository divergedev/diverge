package deployer

import (
	"context"
	"testing"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestServiceConfigFetcher_Fetch(t *testing.T) {
	fetcher := &ServiceConfigFetcher{}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mr-42",
			Namespace: "demo-bank",
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "payments-api",
				Port:        8080,
				Image:       "registry/payments-api:mr-42-abc",
				Env: []v1alpha1.EnvVar{
					{Name: "DB_URL", Value: "postgres://localhost/preview"},
				},
			},
		},
	}

	objs, err := fetcher.Fetch(context.Background(), env)
	require.NoError(t, err)

	require.Len(t, objs, 2, "expected 2 objects (Deployment + Service)")

	expectedName := v1alpha1.ServiceConfigServiceName(env.Name, env.Spec.ServiceConfig.ServiceName)

	// Check Deployment
	deploy := objs[0]
	assert.Equal(t, "Deployment", deploy.GetKind())
	assert.Equal(t, expectedName, deploy.GetName())
	assert.Equal(t, "mr-42-payments-api", deploy.GetName())
	labels := deploy.GetLabels()
	assert.Equal(t, "preview", labels["divergedev.com/role"])
	assert.Equal(t, "mr-42", labels["divergedev.com/preview-id"])

	// Check Service
	svc := objs[1]
	assert.Equal(t, "Service", svc.GetKind())
	assert.Equal(t, expectedName, svc.GetName())
	assert.Equal(t, "mr-42-payments-api", svc.GetName())
}

func TestServiceConfigFetcher_NilConfig(t *testing.T) {
	fetcher := &ServiceConfigFetcher{}
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
	}

	_, err := fetcher.Fetch(context.Background(), env)
	require.Error(t, err, "expected error for nil serviceConfig")
}

func TestServiceConfigFetcher_EmptyImage(t *testing.T) {
	fetcher := &ServiceConfigFetcher{}
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "svc",
				Port:        8080,
			},
		},
	}

	_, err := fetcher.Fetch(context.Background(), env)
	require.Error(t, err, "expected error for empty image")
}

func TestServiceConfigFetcher_EmptyServiceName(t *testing.T) {
	fetcher := &ServiceConfigFetcher{}
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "",
				Port:        8080,
				Image:       "img",
			},
		},
	}

	_, err := fetcher.Fetch(context.Background(), env)
	require.ErrorContains(t, err, "serviceConfig.serviceName is required")
}

func TestServiceConfigFetcher_InvalidPorts(t *testing.T) {
	fetcher := &ServiceConfigFetcher{}

	ports := []int32{0, -1, 65536}
	for _, p := range ports {
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test"},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "svc",
					Port:        p,
					Image:       "img",
				},
			},
		}

		_, err := fetcher.Fetch(context.Background(), env)
		require.ErrorContains(t, err, "out of valid range 1-65535")
	}
}

func TestServiceConfigFetcher_FeatureFlagInjection(t *testing.T) {
	fetcher := &ServiceConfigFetcher{}
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-42",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Features: &v1alpha1.FeatureSpec{
				Provider: "configmap",
				Overrides: map[string]string{
					"checkout_v2": "true",
				},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "api",
				Port:        8080,
				Image:       "api:latest",
			},
		},
		Status: v1alpha1.EnvironmentStatus{
			FeatureConfigMap: "diverge-features-pr-42",
			FeatureEnvVars: map[string]string{
				"CUSTOM_FLAG_VAR": "val-123",
			},
		},
	}

	objs, err := fetcher.Fetch(context.Background(), env)
	require.NoError(t, err)
	require.Len(t, objs, 2)

	deploy := objs[0]
	spec := deploy.Object["spec"].(map[string]interface{})
	tmpl := spec["template"].(map[string]interface{})
	podSpec := tmpl["spec"].(map[string]interface{})

	// Check volume
	volumes, ok := podSpec["volumes"].([]interface{})
	require.True(t, ok)
	require.Len(t, volumes, 1)
	vol := volumes[0].(map[string]interface{})
	assert.Equal(t, "diverge-features", vol["name"])
	cmRef := vol["configMap"].(map[string]interface{})
	assert.Equal(t, "diverge-features-pr-42", cmRef["name"])

	// Check container
	containers := podSpec["containers"].([]interface{})
	require.Len(t, containers, 1)
	container := containers[0].(map[string]interface{})

	// Check volumeMount
	mounts, ok := container["volumeMounts"].([]interface{})
	require.True(t, ok)
	require.Len(t, mounts, 1)
	mount := mounts[0].(map[string]interface{})
	assert.Equal(t, "diverge-features", mount["name"])
	assert.Equal(t, "/etc/diverge/flags", mount["mountPath"])
	assert.Equal(t, true, mount["readOnly"])

	// Check env vars
	envs := container["env"].([]interface{})
	envMap := make(map[string]string)
	for _, raw := range envs {
		entry := raw.(map[string]interface{})
		if val, ok := entry["value"].(string); ok {
			envMap[entry["name"].(string)] = val
		}
	}
	assert.Equal(t, "diverge-features-pr-42", envMap["DIVERGE_FEATURE_CONFIGMAP"])
	assert.Equal(t, "/etc/diverge/flags/flags.json", envMap["FLAGD_FLAG_PATH"])
	assert.Equal(t, "val-123", envMap["CUSTOM_FLAG_VAR"])
}

func TestServiceConfigFetcher_SchemaDBAutoProvisionedSecret(t *testing.T) {
	fetcher := &ServiceConfigFetcher{}
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-99",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Database: v1alpha1.EnvironmentDatabase{
				Mode: "schema",
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "api",
				Port:        8080,
				Image:       "api:latest",
			},
		},
	}

	objs, err := fetcher.Fetch(context.Background(), env)
	require.NoError(t, err)
	require.Len(t, objs, 2)

	deploy := objs[0]
	containers := deploy.Object["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})
	container := containers[0].(map[string]interface{})
	envFrom, ok := container["envFrom"].([]interface{})
	require.True(t, ok, "expected envFrom to be mounted for schema database mode")
	require.Len(t, envFrom, 1)
	secretRef := envFrom[0].(map[string]interface{})["secretRef"].(map[string]interface{})
	expectedName := sanitizeDBEnvSecretName("diverge-db-env-pr-99", "pr-99", 63)
	assert.Equal(t, expectedName, secretRef["name"])
	assert.LessOrEqual(t, len(expectedName), 63)
}

func TestServiceConfigFetcher_AsyncEnvVarsAndHibernatedReplicas(t *testing.T) {
	fetcher := &ServiceConfigFetcher{}
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-101",
			Namespace: "default",
			Annotations: map[string]string{
				"divergedev.com/hibernated": "true",
			},
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "worker",
				Port:        8080,
				Image:       "worker:latest",
			},
		},
		Status: v1alpha1.EnvironmentStatus{
			AsyncEnvVars: map[string]string{
				"DIVERGE_REDIS_PREFIX": "preview:pr-101:",
				"REDIS_KEY_PREFIX":     "preview:pr-101:",
				"REDIS_NAMESPACE":      "preview:pr-101",
				"KAFKA_CONSUMER_GROUP": "orders-pr-101",
			},
		},
	}

	objs, err := fetcher.Fetch(context.Background(), env)
	require.NoError(t, err)
	require.Len(t, objs, 2)

	deploy := objs[0]
	spec := deploy.Object["spec"].(map[string]interface{})
	assert.Equal(t, int64(0), spec["replicas"])

	containers := spec["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})
	container := containers[0].(map[string]interface{})
	envs := container["env"].([]interface{})
	envMap := make(map[string]string)
	for _, raw := range envs {
		entry := raw.(map[string]interface{})
		if val, ok := entry["value"].(string); ok {
			envMap[entry["name"].(string)] = val
		}
	}
	assert.Equal(t, "preview:pr-101:", envMap["DIVERGE_REDIS_PREFIX"])
	assert.Equal(t, "preview:pr-101:", envMap["REDIS_KEY_PREFIX"])
	assert.Equal(t, "preview:pr-101", envMap["REDIS_NAMESPACE"])
	assert.Equal(t, "orders-pr-101", envMap["KAFKA_CONSUMER_GROUP"])
}

func TestResolveDBSecret_NeonUsesManagedEnvSecretNotAPICredentials(t *testing.T) {
	expectedManaged := sanitizeDBEnvSecretName("diverge-db-env-pr-42", "pr-42", 63)

	// While Neon branch is still provisioning (Conditions non-empty, DatabaseStatus empty),
	// resolveDBSecret must return "" rather than mounting hub API credentials (neon-api-creds)
	// or a not-yet-created diverge-db-env-pr-42 Secret.
	provisioningEnv := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-42", Namespace: "payments"},
		Spec: v1alpha1.EnvironmentSpec{
			Database: v1alpha1.EnvironmentDatabase{
				Mode:          "neon",
				ConnectionRef: "neon-api-creds",
			},
		},
		Status: v1alpha1.EnvironmentStatus{
			Conditions: []metav1.Condition{{Type: "DatabaseReady", Status: metav1.ConditionFalse}},
		},
	}
	assert.Equal(t, "", resolveDBSecret(provisioningEnv))

	// Once Neon branch is ready (DatabaseStatus populated), pods consume diverge-db-env-pr-42.
	readyEnv := provisioningEnv.DeepCopy()
	readyEnv.Status.DatabaseStatus = "Neon branch diverge-pr-42-a1b2c3d4 (br-1) is ready"
	assert.Equal(t, expectedManaged, resolveDBSecret(readyEnv))
}

func cloneTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, appsv1.AddToScheme(s))
	return s
}

func TestServiceConfigFetcher_CloneBaseline(t *testing.T) {
	ctx := context.Background()
	automount := true
	baselineDep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "directory-service",
			Namespace: "directory-service",
			Labels: map[string]string{
				"app.kubernetes.io/name": "directory-service",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app":                    "directory-service",
						"app.kubernetes.io/name": "directory-service",
						"tier":                   "backend",
					},
					Annotations: map[string]string{
						"prometheus.io/scrape": "true",
					},
				},
				Spec: corev1.PodSpec{
					ServiceAccountName:           "directory-service",
					AutomountServiceAccountToken: &automount,
					ImagePullSecrets:             []corev1.LocalObjectReference{{Name: "harbor-pull"}},
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: new(true),
					},
					InitContainers: []corev1.Container{
						{Name: "wait-for-vault", Image: "busybox:1.36"},
					},
					Volumes: []corev1.Volume{
						{
							Name: "spiffe-trust",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{Name: "trust-bundle"},
								},
							},
						},
					},
					Containers: []corev1.Container{
						{
							Name:            "directory-service",
							Image:           "harbor.example.com/apps/directory-service:v1.2.3",
							ImagePullPolicy: corev1.PullAlways,
							Ports: []corev1.ContainerPort{
								{ContainerPort: 8080},
							},
							EnvFrom: []corev1.EnvFromSource{
								{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "directory-config"}}},
							},
							Env: []corev1.EnvVar{
								{
									Name: "DB_CA",
									ValueFrom: &corev1.EnvVarSource{
										SecretKeyRef: &corev1.SecretKeySelector{
											LocalObjectReference: corev1.LocalObjectReference{Name: "db-ca"},
											Key:                  "ca.crt",
										},
									},
								},
								{
									Name: "OVERRIDDEN_FROM_SECRET",
									ValueFrom: &corev1.EnvVarSource{
										SecretKeyRef: &corev1.SecretKeySelector{
											LocalObjectReference: corev1.LocalObjectReference{Name: "old-sec"},
											Key:                  "val",
										},
									},
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "spiffe-trust", MountPath: "/etc/ssl/trust", ReadOnly: true},
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromInt32(8080)},
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("250m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
								},
							},
						},
						{
							Name:  "metrics-sidecar",
							Image: "prom/exporter:v0.5.0",
						},
					},
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(cloneTestScheme(t)).WithObjects(baselineDep).Build()
	fetcher := &ServiceConfigFetcher{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mr-99",
			Namespace: "diverge-previews",
			Annotations: map[string]string{
				"divergedev.com/baseline-fingerprint": "fp-123",
			},
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				CloneBaseline: true,
				ServiceName:   "directory-service",
				Namespace:     "directory-service",
				Port:          8080,
				Image:         "harbor.example.com/previews/directory-service:deadbeef1234",
				Env: []v1alpha1.EnvVar{
					{Name: "OVERRIDDEN_FROM_SECRET", Value: "plain-preview-val"},
					{Name: "PREVIEW_FLAG", Value: "enabled"},
				},
				Resources: &v1alpha1.ResourceOverride{
					CPURequest: "100m",
				},
			},
		},
	}

	objs, err := fetcher.Fetch(ctx, env)
	require.NoError(t, err)
	require.Len(t, objs, 2)

	var gotDep appsv1.Deployment
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(objs[0].Object, &gotDep))
	assert.Equal(t, "mr-99-directory-service", gotDep.Name)
	assert.Equal(t, "directory-service", gotDep.Namespace)

	// Pod labels MUST contain ONLY Diverge preview labels (never baseline labels like tier=backend,
	// app=directory-service, or divergedev.com/service) while carrying environment-namespace isolation.
	assert.Equal(t, map[string]string{
		"app":                              "mr-99-directory-service",
		"divergedev.com/role":              "preview",
		"divergedev.com/preview-id":        "mr-99",
		"divergedev.com/environment":       "mr-99",
		v1alpha1.LabelEnvironmentNamespace: "diverge-previews",
	}, gotDep.Spec.Template.Labels)
	assert.Equal(t, "directory-service", gotDep.Labels["divergedev.com/service"])
	assert.Equal(t, "diverge-previews", gotDep.Labels[v1alpha1.LabelEnvironmentNamespace])
	assert.Equal(t, "true", gotDep.Spec.Template.Annotations["prometheus.io/scrape"])
	assert.Equal(t, "fp-123", gotDep.Spec.Template.Annotations["divergedev.com/baseline-fingerprint"])

	assert.Equal(t, "directory-service", gotDep.Spec.Template.Spec.ServiceAccountName)
	require.NotNil(t, gotDep.Spec.Template.Spec.AutomountServiceAccountToken)
	assert.True(t, *gotDep.Spec.Template.Spec.AutomountServiceAccountToken)
	require.Len(t, gotDep.Spec.Template.Spec.ImagePullSecrets, 1)
	require.Len(t, gotDep.Spec.Template.Spec.InitContainers, 1)
	require.Len(t, gotDep.Spec.Template.Spec.Volumes, 1)
	require.Len(t, gotDep.Spec.Template.Spec.Containers, 2)

	mainC := gotDep.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "harbor.example.com/previews/directory-service:deadbeef1234", mainC.Image)
	assert.Equal(t, corev1.PullAlways, mainC.ImagePullPolicy)
	require.Len(t, mainC.EnvFrom, 1)
	assert.Equal(t, "directory-config", mainC.EnvFrom[0].ConfigMapRef.Name)
	require.NotNil(t, mainC.ReadinessProbe.HTTPGet)
	assert.Equal(t, "/readyz", mainC.ReadinessProbe.HTTPGet.Path)

	// Sidecar image stays untouched.
	assert.Equal(t, "prom/exporter:v0.5.0", gotDep.Spec.Template.Spec.Containers[1].Image)

	// Env preserves DB_CA ValueFrom, overrides OVERRIDDEN_FROM_SECRET cleanly, sets APP_VERSION & PREVIEW_FLAG.
	envByName := map[string]corev1.EnvVar{}
	for _, ev := range mainC.Env {
		envByName[ev.Name] = ev
	}
	require.NotNil(t, envByName["DB_CA"].ValueFrom)
	assert.Nil(t, envByName["OVERRIDDEN_FROM_SECRET"].ValueFrom)
	assert.Equal(t, "plain-preview-val", envByName["OVERRIDDEN_FROM_SECRET"].Value)
	assert.Equal(t, "mr-99", envByName["APP_VERSION"].Value)
	assert.Equal(t, "enabled", envByName["PREVIEW_FLAG"].Value)

	// Resources override updates CPURequest while preserving baseline MemoryRequest and Limits.
	assert.Equal(t, "100m", mainC.Resources.Requests.Cpu().String())
	assert.Equal(t, "512Mi", mainC.Resources.Requests.Memory().String())
	assert.Equal(t, "1", mainC.Resources.Limits.Cpu().String())

	svc := objs[1]
	assert.Equal(t, "Service", svc.GetKind())
	assert.Equal(t, "directory-service", svc.GetNamespace())
	assert.Equal(t, "mr-99-directory-service", svc.GetName())
	assert.Equal(t, "diverge-previews", svc.GetLabels()[v1alpha1.LabelEnvironmentNamespace])
}

func TestServiceConfigFetcher_CloneBaseline_HibernatedAndLabelLookupAndErrors(t *testing.T) {
	ctx := context.Background()
	scheme := cloneTestScheme(t)

	// Pre-existing preview Deployment named orders must be ignored in favor of labeled baseline.
	stalePreview := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "orders",
			Namespace: "orders-ns",
			Labels:    map[string]string{"divergedev.com/role": "preview", "divergedev.com/service": "orders"},
		},
	}
	labeledBaseline := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "orders-v2",
			Namespace: "orders-ns",
			Labels:    map[string]string{"divergedev.com/service": "orders"},
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: "orders:v1"}},
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stalePreview, labeledBaseline).Build()
	fetcher := &ServiceConfigFetcher{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "mr-7",
			Namespace:   "diverge-previews",
			Annotations: map[string]string{"divergedev.com/hibernated": "true"},
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				CloneBaseline: true,
				ServiceName:   "orders",
				Namespace:     "orders-ns",
				Port:          8080,
				Image:         "orders:mr-7",
			},
		},
	}

	objs, err := fetcher.Fetch(ctx, env)
	require.NoError(t, err)
	assert.Equal(t, int64(0), objs[0].Object["spec"].(map[string]interface{})["replicas"])

	// Error cases: nil client, empty namespace, missing baseline deployment.
	_, err = (&ServiceConfigFetcher{}).Fetch(ctx, env)
	require.ErrorContains(t, err, "client is required")

	missingNS := env.DeepCopy()
	missingNS.Spec.ServiceConfig.Namespace = ""
	_, err = fetcher.Fetch(ctx, missingNS)
	require.ErrorContains(t, err, "serviceConfig.namespace is required")

	missingDep := env.DeepCopy()
	missingDep.Spec.ServiceConfig.ServiceName = "nonexistent"
	_, err = fetcher.Fetch(ctx, missingDep)
	require.ErrorContains(t, err, "not found")
}

func TestServiceConfigFetcher_CloneBaseline_SelectorOverlapContainerAmbiguityAndDefaultDBKey(t *testing.T) {
	ctx := context.Background()
	scheme := cloneTestScheme(t)

	// 1. Baseline Service selecting divergedev.com/service=orders does NOT overlap cloned pod labels,
	//    and default DATABASE_URL from preview DB Secret overrides baseline DATABASE_URL.
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "orders-ns"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "orders",
							Image: "orders:v1",
							Env: []corev1.EnvVar{
								{Name: "DATABASE_URL", Value: "postgres://prod-baseline/orders"},
							},
						},
					},
				},
			},
		},
	}
	safeSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "orders-ns"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"divergedev.com/service": "orders"},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dep, safeSvc).Build()
	fetcher := &ServiceConfigFetcher{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "mr-12", Namespace: "diverge-previews"},
		Spec: v1alpha1.EnvironmentSpec{
			Database: v1alpha1.EnvironmentDatabase{Mode: "schema"},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				CloneBaseline: true,
				ServiceName:   "orders",
				Namespace:     "orders-ns",
				Port:          8080,
				Image:         "orders:mr-12",
			},
		},
		Status: v1alpha1.EnvironmentStatus{DatabaseStatus: "ready"},
	}

	objs, err := fetcher.Fetch(ctx, env)
	require.NoError(t, err)
	var gotDep appsv1.Deployment
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(objs[0].Object, &gotDep))
	var dbURL corev1.EnvVar
	for _, ev := range gotDep.Spec.Template.Spec.Containers[0].Env {
		if ev.Name == "DATABASE_URL" {
			dbURL = ev
		}
	}
	assert.Empty(t, dbURL.Value)
	require.NotNil(t, dbURL.ValueFrom)
	require.NotNil(t, dbURL.ValueFrom.SecretKeyRef)
	assert.Equal(t, sanitizeDBEnvSecretName("diverge-db-env-mr-12", "mr-12", 63), dbURL.ValueFrom.SecretKeyRef.Name)

	// 2. Overlapping baseline Service selector (e.g. selecting divergedev.com/role=preview) is rejected.
	overlappingSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "orders-ns"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"divergedev.com/role": "preview"},
		},
	}
	cOverlap := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dep, overlappingSvc).Build()
	_, err = (&ServiceConfigFetcher{Client: cOverlap}).Fetch(ctx, env)
	require.ErrorContains(t, err, "would match baseline Service")

	// 3. Multi-container deployment without name match or unique port match returns an ambiguity error.
	ambigDep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "orders-ns"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "envoy-sidecar", Image: "envoy:v1"},
						{Name: "app", Image: "orders:v1"},
					},
				},
			},
		},
	}
	cAmbig := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ambigDep).Build()
	ambigEnv := env.DeepCopy()
	ambigEnv.Spec.ServiceConfig.ServiceName = "multi"
	_, err = (&ServiceConfigFetcher{Client: cAmbig}).Fetch(ctx, ambigEnv)
	require.ErrorContains(t, err, "cannot determine target container")
}
