package deployer

import (
	"context"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/database"
	"github.com/divergedev/diverge/internal/multicluster"
	"github.com/divergedev/diverge/pkg/features"
)

// ServiceConfigFetcher generates Kubernetes Deployment and Service manifests
// from the ServicePreviewConfig on the Environment CR. This is used for
// multi-repo preview mode where we deploy a single preview pod based on
// the .diverge.yaml configuration rather than fetching pre-rendered manifests.
type ServiceConfigFetcher struct {
	Client client.Client
}

var _ ManifestFetcher = (*ServiceConfigFetcher)(nil)

// Fetch generates a Deployment and Service for the preview pod.
func (f *ServiceConfigFetcher) Fetch(ctx context.Context, env *v1alpha1.Environment) ([]unstructured.Unstructured, error) {
	cfg := env.Spec.ServiceConfig
	if cfg == nil {
		return nil, fmt.Errorf("serviceConfig is required for ServiceConfigFetcher")
	}
	if cfg.ServiceName == "" {
		return nil, fmt.Errorf("serviceConfig.serviceName is required")
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("serviceConfig.port %d out of valid range 1-65535", cfg.Port)
	}
	if cfg.Image == "" {
		return nil, fmt.Errorf("serviceConfig.image is required")
	}
	if cfg.CloneBaseline {
		return f.fetchCloneBaseline(ctx, env, cfg)
	}

	previewName := v1alpha1.ServiceConfigServiceName(env.Name, cfg.ServiceName)
	previewID := env.Name

	// Default imagePullPolicy to IfNotPresent
	pullPolicy := cfg.ImagePullPolicy
	if pullPolicy == "" {
		pullPolicy = "IfNotPresent"
	}

	// Build env vars — auto-inject APP_VERSION, then add user-provided (skipping dupes)
	seen := map[string]bool{"APP_VERSION": true}
	var containerEnv []interface{}
	containerEnv = append(containerEnv, map[string]interface{}{
		"name":  "APP_VERSION",
		"value": previewID,
	})
	for _, e := range cfg.Env {
		if seen[e.Name] {
			continue
		}
		seen[e.Name] = true
		containerEnv = append(containerEnv, map[string]interface{}{
			"name":  e.Name,
			"value": e.Value,
		})
	}

	// Build envFrom for database secret injection
	var containerEnvFrom []interface{}
	dbSecretName := resolveDBSecretWithContext(ctx, env)
	if dbSecretName != "" {
		containerEnvFrom = append(containerEnvFrom, map[string]interface{}{
			"secretRef": map[string]interface{}{
				"name": dbSecretName,
			},
		})
	}

	// If DatabaseEnvKey is set and differs from DATABASE_URL, add explicit mapping
	if dbSecretName != "" && cfg.DatabaseEnvKey != "" && !seen[cfg.DatabaseEnvKey] {
		seen[cfg.DatabaseEnvKey] = true
		containerEnv = append(containerEnv, map[string]interface{}{
			"name": cfg.DatabaseEnvKey,
			"valueFrom": map[string]interface{}{
				"secretKeyRef": map[string]interface{}{
					"name": dbSecretName,
					"key":  "DATABASE_URL",
				},
			},
		})
	}

	// Inject feature flag ConfigMap volume and env vars if configured
	var containerVolumeMounts []interface{}
	var podVolumes []interface{}
	if env.Spec.Features != nil {
		cmName := features.ConfigMapName(env.Name)
		if !seen["DIVERGE_FEATURE_CONFIGMAP"] {
			seen["DIVERGE_FEATURE_CONFIGMAP"] = true
			containerEnv = append(containerEnv, map[string]interface{}{
				"name":  "DIVERGE_FEATURE_CONFIGMAP",
				"value": cmName,
			})
		}
		if !seen["FLAGD_FLAG_PATH"] {
			seen["FLAGD_FLAG_PATH"] = true
			containerEnv = append(containerEnv, map[string]interface{}{
				"name":  "FLAGD_FLAG_PATH",
				"value": "/etc/diverge/flags/flags.json",
			})
		}
		containerVolumeMounts = append(containerVolumeMounts, map[string]interface{}{
			"name":      "diverge-features",
			"mountPath": "/etc/diverge/flags",
			"readOnly":  true,
		})
		podVolumes = append(podVolumes, map[string]interface{}{
			"name": "diverge-features",
			"configMap": map[string]interface{}{
				"name": cmName,
			},
		})
	}

	// Inject any feature environment variables from status
	if len(env.Status.FeatureEnvVars) > 0 {
		featKeys := make([]string, 0, len(env.Status.FeatureEnvVars))
		for k := range env.Status.FeatureEnvVars {
			featKeys = append(featKeys, k)
		}
		sort.Strings(featKeys)
		for _, k := range featKeys {
			if !seen[k] {
				seen[k] = true
				containerEnv = append(containerEnv, map[string]interface{}{
					"name":  k,
					"value": env.Status.FeatureEnvVars[k],
				})
			}
		}
	}

	// Inject any async routing environment variables from status
	if len(env.Status.AsyncEnvVars) > 0 {
		asyncKeys := make([]string, 0, len(env.Status.AsyncEnvVars))
		for k := range env.Status.AsyncEnvVars {
			asyncKeys = append(asyncKeys, k)
		}
		sort.Strings(asyncKeys)
		for _, k := range asyncKeys {
			if !seen[k] {
				seen[k] = true
				containerEnv = append(containerEnv, map[string]interface{}{
					"name":  k,
					"value": env.Status.AsyncEnvVars[k],
				})
			}
		}
	}

	replicas := int64(1)
	if strings.EqualFold(strings.TrimSpace(env.Annotations["divergedev.com/hibernated"]), "true") {
		replicas = 0
	}

	// Deployment
	deploy := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]interface{}{
				"name": previewName,
				"labels": map[string]interface{}{
					"app":                        previewName,
					"divergedev.com/service":     cfg.ServiceName,
					"divergedev.com/role":        "preview",
					"divergedev.com/preview-id":  previewID,
					"divergedev.com/environment": env.Name,
					"divergedev.com/managed-by":  "diverge",
				},
			},
			"spec": map[string]interface{}{
				"replicas": replicas,
				"selector": map[string]interface{}{
					"matchLabels": map[string]interface{}{
						"app":                       previewName,
						"divergedev.com/preview-id": previewID,
					},
				},
				"template": map[string]interface{}{
					"metadata": map[string]interface{}{
						"labels": map[string]interface{}{
							"app":                        previewName,
							"divergedev.com/service":     cfg.ServiceName,
							"divergedev.com/role":        "preview",
							"divergedev.com/preview-id":  previewID,
							"divergedev.com/environment": env.Name,
						},
					},
					"spec": map[string]interface{}{
						"automountServiceAccountToken": false,
						"containers": []interface{}{
							map[string]interface{}{
								"name":            cfg.ServiceName,
								"image":           cfg.Image,
								"imagePullPolicy": pullPolicy,
								"ports": []interface{}{
									map[string]interface{}{
										"containerPort": int64(cfg.Port),
									},
								},
								"env": containerEnv,
								"readinessProbe": map[string]interface{}{
									"httpGet": map[string]interface{}{
										"path": "/health",
										"port": int64(cfg.Port),
									},
								},
							},
						},
					},
				},
			},
		},
	}

	// Conditionally inject envFrom if there are database secrets to mount
	if len(containerEnvFrom) > 0 {
		containers := deploy.Object["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})
		container := containers[0].(map[string]interface{})
		container["envFrom"] = containerEnvFrom
	}
	if len(containerVolumeMounts) > 0 {
		containers := deploy.Object["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})
		container := containers[0].(map[string]interface{})
		container["volumeMounts"] = containerVolumeMounts
	}
	if len(podVolumes) > 0 {
		podSpec := deploy.Object["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
		podSpec["volumes"] = podVolumes
	}
	if fp := strings.TrimSpace(env.Annotations["divergedev.com/baseline-fingerprint"]); fp != "" {
		annos, found, _ := unstructured.NestedStringMap(deploy.Object, "spec", "template", "metadata", "annotations")
		if !found || annos == nil {
			annos = make(map[string]string)
		}
		annos["divergedev.com/baseline-fingerprint"] = fp
		_ = unstructured.SetNestedStringMap(deploy.Object, annos, "spec", "template", "metadata", "annotations")
	}
	if rev := strings.TrimSpace(env.Annotations[database.AnnotationDBCredentialRevision]); rev != "" {
		annos, found, _ := unstructured.NestedStringMap(deploy.Object, "spec", "template", "metadata", "annotations")
		if !found || annos == nil {
			annos = make(map[string]string)
		}
		annos[database.AnnotationDBCredentialRevision] = rev
		_ = unstructured.SetNestedStringMap(deploy.Object, annos, "spec", "template", "metadata", "annotations")
	}

	// Service
	svc := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]interface{}{
				"name": previewName,
				"labels": map[string]interface{}{
					"divergedev.com/role":        "preview",
					"divergedev.com/preview-id":  previewID,
					"divergedev.com/environment": env.Name,
					"divergedev.com/managed-by":  "diverge",
				},
			},
			"spec": map[string]interface{}{
				"selector": map[string]interface{}{
					"app":                       previewName,
					"divergedev.com/preview-id": previewID,
				},
				"ports": []interface{}{
					map[string]interface{}{
						"port":       int64(cfg.Port),
						"targetPort": int64(cfg.Port),
					},
				},
			},
		},
	}

	return []unstructured.Unstructured{deploy, svc}, nil
}

// resolveDBSecret determines the database connection Secret name for a preview pod.
// Priority:
//  1. connectionRef (user's pre-existing Secret — the primary path)
//  2. Auto-provisioned Secret from SchemaProvider (diverge-db-env-<env.Name>)
//  3. Empty string (no database injection)
func resolveDBSecret(env *v1alpha1.Environment) string {
	return resolveDBSecretWithContext(context.Background(), env)
}

func resolveDBSecretWithContext(ctx context.Context, env *v1alpha1.Environment) string {
	if env == nil {
		return ""
	}
	db := env.Spec.Database
	connRef := strings.TrimSpace(db.ConnectionRef)
	providerAnno := strings.TrimSpace(env.Annotations["divergedev.com/database-provider"])
	// Explicitly shared-group children use their group ConnectionRef (or the ready shared Secret
	// identified during readiness for legacy children before ConnectionRef is populated), even if
	// Status.DatabaseProvider still records an earlier standalone Neon database for teardown.
	if env.Annotations["divergedev.com/shared-group-db"] == "true" {
		if connRef != "" {
			return connRef
		}
		return database.ResolvedSharedDBSecret(ctx, env.Namespace, env.Name)
	}
	isNeon := db.Mode == "neon" || providerAnno == "neon" || strings.TrimSpace(env.Status.DatabaseProvider) == "neon"

	// For Neon CoW branching, connectionRef holds the hub-side Neon API credentials Secret,
	// NOT the application DATABASE_URL; preview pods always consume diverge-db-env-<env.Name>.
	if isNeon {
		if env.Status.DatabaseStatus != "" || len(env.Status.Conditions) == 0 {
			return database.EnvSecretName(env.Name)
		}
		return ""
	}

	// Primary path: user-provided connection secret
	if connRef != "" {
		return connRef
	}

	// Auto-provisioned secret for schema and branching modes (when database provisioning has
	// recorded status or when evaluated standalone without controller status conditions)
	isAutoEnvSecretMode := db.Mode == "schema" || db.Mode == "cnpg" || db.Mode == "snapshot" || db.Mode == "fresh" ||
		providerAnno == "cnpg" || providerAnno == "snapshot" || providerAnno == "fresh" || providerAnno == "schema"
	if isAutoEnvSecretMode && (env.Status.DatabaseStatus != "" || len(env.Status.Conditions) == 0) {
		return database.EnvSecretName(env.Name)
	}

	return ""
}

func sanitizeDBEnvSecretName(raw, hashInput string, maxLength int) string {
	return database.SanitizeK8sSecretName(raw, hashInput, maxLength)
}

func (f *ServiceConfigFetcher) resolveCloneClient(ctx context.Context) (client.Client, error) {
	if pinned, ok := multicluster.TargetFromContext(ctx); ok && pinned != nil && pinned.Client != nil {
		return pinned.Client, nil
	}
	if f != nil && f.Client != nil {
		return f.Client, nil
	}
	return nil, fmt.Errorf("kubernetes client is required when serviceConfig.cloneBaseline is true")
}

func (f *ServiceConfigFetcher) fetchCloneBaseline(ctx context.Context, env *v1alpha1.Environment, cfg *v1alpha1.ServicePreviewConfig) ([]unstructured.Unstructured, error) {
	baselineNS := strings.TrimSpace(cfg.Namespace)
	if baselineNS == "" {
		return nil, fmt.Errorf("serviceConfig.namespace is required when serviceConfig.cloneBaseline is true")
	}
	c, err := f.resolveCloneClient(ctx)
	if err != nil {
		return nil, err
	}

	baselineDep, err := findBaselineDeployment(ctx, c, baselineNS, cfg.ServiceName)
	if err != nil {
		return nil, err
	}

	previewName := v1alpha1.ServiceConfigServiceName(env.Name, cfg.ServiceName)
	previewID := env.Name

	template := *baselineDep.Spec.Template.DeepCopy()
	if len(template.Spec.Containers) == 0 {
		return nil, fmt.Errorf("baseline deployment %s/%s has no containers", baselineNS, baselineDep.Name)
	}

	// Strip all baseline pod labels so the baseline Kubernetes Service selector
	// never routes baseline traffic to cloned preview pods. Service identity is kept
	// on Deployment metadata only (not pod labels) to prevent matching Services that
	// select divergedev.com/service.
	template.Labels = map[string]string{
		"app":                              previewName,
		"divergedev.com/role":              "preview",
		"divergedev.com/preview-id":        previewID,
		"divergedev.com/environment":       env.Name,
		v1alpha1.LabelEnvironmentNamespace: env.Namespace,
	}

	var baselineSvc corev1.Service
	if svcErr := c.Get(ctx, client.ObjectKey{Namespace: baselineNS, Name: cfg.ServiceName}, &baselineSvc); svcErr == nil {
		if len(baselineSvc.Spec.Selector) > 0 && labels.SelectorFromSet(baselineSvc.Spec.Selector).Matches(labels.Set(template.Labels)) {
			return nil, fmt.Errorf("cloned pod labels would match baseline Service %s/%s selector", baselineNS, cfg.ServiceName)
		}
	} else if !apierrors.IsNotFound(svcErr) {
		return nil, fmt.Errorf("failed to inspect baseline service %s/%s: %w", baselineNS, cfg.ServiceName, svcErr)
	}

	annos := make(map[string]string, len(baselineDep.Spec.Template.Annotations)+2)
	for k, v := range baselineDep.Spec.Template.Annotations {
		annos[k] = v
	}
	if fp := strings.TrimSpace(env.Annotations["divergedev.com/baseline-fingerprint"]); fp != "" {
		annos["divergedev.com/baseline-fingerprint"] = fp
	}
	if rev := strings.TrimSpace(env.Annotations[database.AnnotationDBCredentialRevision]); rev != "" {
		annos[database.AnnotationDBCredentialRevision] = rev
	}
	if len(annos) > 0 {
		template.Annotations = annos
	} else {
		template.Annotations = nil
	}

	target, err := selectTargetContainer(template.Spec.Containers, cfg.ServiceName, cfg.Port)
	if err != nil {
		return nil, err
	}
	if cfg.StripBaselineSecrets {
		stripPodTemplateSecrets(&template.Spec)
		target, err = selectTargetContainer(template.Spec.Containers, cfg.ServiceName, cfg.Port)
		if err != nil {
			return nil, err
		}
	}
	if sa := strings.TrimSpace(cfg.ServiceAccountName); sa != "" {
		template.Spec.ServiceAccountName = sa
		template.Spec.DeprecatedServiceAccount = ""
	}
	target.Image = cfg.Image
	if pullPolicy := strings.TrimSpace(cfg.ImagePullPolicy); pullPolicy != "" {
		target.ImagePullPolicy = corev1.PullPolicy(pullPolicy)
	}

	dbSecretName := resolveDBSecretWithContext(ctx, env)
	target.Env = mergeCloneContainerEnv(target.Env, env, cfg, previewID, dbSecretName)

	if dbSecretName != "" && !hasEnvFromSecret(target.EnvFrom, dbSecretName) {
		target.EnvFrom = append(target.EnvFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: dbSecretName},
			},
		})
	}

	if env.Spec.Features != nil {
		cmName := features.ConfigMapName(env.Name)
		upsertVolumeMount(target, corev1.VolumeMount{
			Name:      "diverge-features",
			MountPath: "/etc/diverge/flags",
			ReadOnly:  true,
		})
		upsertConfigMapVolume(&template.Spec, "diverge-features", cmName)
	}

	if cfg.Resources != nil {
		if err := applyResourceOverride(&target.Resources, cfg.Resources); err != nil {
			return nil, fmt.Errorf("invalid serviceConfig.resources: %w", err)
		}
	}

	templateMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&template)
	if err != nil {
		return nil, fmt.Errorf("failed to convert cloned pod template: %w", err)
	}
	if metaMap, ok := templateMap["metadata"].(map[string]interface{}); ok {
		delete(metaMap, "creationTimestamp")
	}

	replicas := int64(1)
	if strings.EqualFold(strings.TrimSpace(env.Annotations["divergedev.com/hibernated"]), "true") {
		replicas = 0
	}

	deploy := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]interface{}{
				"name":      previewName,
				"namespace": baselineNS,
				"labels": map[string]interface{}{
					"app":                              previewName,
					"divergedev.com/service":           cfg.ServiceName,
					"divergedev.com/role":              "preview",
					"divergedev.com/preview-id":        previewID,
					"divergedev.com/environment":       env.Name,
					v1alpha1.LabelEnvironmentNamespace: env.Namespace,
					"divergedev.com/managed-by":        "diverge",
				},
			},
			"spec": map[string]interface{}{
				"replicas": replicas,
				"selector": map[string]interface{}{
					"matchLabels": map[string]interface{}{
						"app":                              previewName,
						"divergedev.com/preview-id":        previewID,
						v1alpha1.LabelEnvironmentNamespace: env.Namespace,
					},
				},
				"template": templateMap,
			},
		},
	}

	svc := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]interface{}{
				"name":      previewName,
				"namespace": baselineNS,
				"labels": map[string]interface{}{
					"divergedev.com/role":              "preview",
					"divergedev.com/preview-id":        previewID,
					"divergedev.com/environment":       env.Name,
					v1alpha1.LabelEnvironmentNamespace: env.Namespace,
					"divergedev.com/managed-by":        "diverge",
				},
			},
			"spec": map[string]interface{}{
				"selector": map[string]interface{}{
					"app":                              previewName,
					"divergedev.com/preview-id":        previewID,
					v1alpha1.LabelEnvironmentNamespace: env.Namespace,
				},
				"ports": []interface{}{
					map[string]interface{}{
						"port":       int64(cfg.Port),
						"targetPort": int64(cfg.Port),
					},
				},
			},
		},
	}

	return []unstructured.Unstructured{deploy, svc}, nil
}

func isPreviewDeployment(dep *appsv1.Deployment) bool {
	if dep == nil {
		return false
	}
	return dep.Labels["divergedev.com/role"] == "preview" || dep.Labels["divergedev.com/environment"] != ""
}

func findBaselineDeployment(ctx context.Context, c client.Client, baselineNS, serviceName string) (*appsv1.Deployment, error) {
	var dep appsv1.Deployment
	err := c.Get(ctx, client.ObjectKey{Namespace: baselineNS, Name: serviceName}, &dep)
	if err == nil {
		if !isPreviewDeployment(&dep) {
			return &dep, nil
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get baseline deployment %s/%s: %w", baselineNS, serviceName, err)
	}

	var list appsv1.DeploymentList
	if listErr := c.List(ctx, &list, client.InNamespace(baselineNS)); listErr != nil {
		return nil, fmt.Errorf("failed to list deployments in baseline namespace %q: %w", baselineNS, listErr)
	}

	labelKeys := []string{"divergedev.com/service", "app.kubernetes.io/name", "app"}
	for _, key := range labelKeys {
		var matches []appsv1.Deployment
		for i := range list.Items {
			cand := &list.Items[i]
			if isPreviewDeployment(cand) {
				continue
			}
			if cand.Labels[key] == serviceName {
				matches = append(matches, *cand)
			}
		}
		if len(matches) == 0 {
			continue
		}
		sort.Slice(matches, func(i, j int) bool {
			return matches[i].Name < matches[j].Name
		})
		if len(matches) > 1 {
			names := make([]string, len(matches))
			for i := range matches {
				names[i] = matches[i].Name
			}
			return nil, fmt.Errorf("multiple baseline deployments matched %s=%q in namespace %q: %s",
				key, serviceName, baselineNS, strings.Join(names, ", "))
		}
		return &matches[0], nil
	}

	return nil, fmt.Errorf("baseline deployment for service %q not found in namespace %q", serviceName, baselineNS)
}

func selectTargetContainer(containers []corev1.Container, serviceName string, port int32) (*corev1.Container, error) {
	for i := range containers {
		if containers[i].Name == serviceName {
			return &containers[i], nil
		}
	}
	if len(containers) == 1 {
		return &containers[0], nil
	}
	if port > 0 {
		var portMatches []int
		for i := range containers {
			for _, p := range containers[i].Ports {
				if p.ContainerPort == port {
					portMatches = append(portMatches, i)
					break
				}
			}
		}
		if len(portMatches) == 1 {
			return &containers[portMatches[0]], nil
		}
		if len(portMatches) > 1 {
			return nil, fmt.Errorf("ambiguous target container for service %q in multi-container deployment: %d containers expose port %d", serviceName, len(portMatches), port)
		}
	}
	return nil, fmt.Errorf("cannot determine target container for service %q in multi-container deployment: no container is named %q or uniquely exposes port %d", serviceName, serviceName, port)
}

func upsertContainerEnvVar(envVars []corev1.EnvVar, entry corev1.EnvVar) []corev1.EnvVar {
	for i := range envVars {
		if envVars[i].Name == entry.Name {
			envVars[i] = entry
			return envVars
		}
	}
	return append(envVars, entry)
}

func mergeCloneContainerEnv(
	baseline []corev1.EnvVar,
	env *v1alpha1.Environment,
	cfg *v1alpha1.ServicePreviewConfig,
	previewID, dbSecretName string,
) []corev1.EnvVar {
	out := append([]corev1.EnvVar(nil), baseline...)
	out = upsertContainerEnvVar(out, corev1.EnvVar{
		Name:  "APP_VERSION",
		Value: previewID,
	})
	for _, e := range cfg.Env {
		out = upsertContainerEnvVar(out, corev1.EnvVar{
			Name:  e.Name,
			Value: e.Value,
		})
	}
	if dbSecretName != "" {
		dbEnvKey := strings.TrimSpace(cfg.DatabaseEnvKey)
		if dbEnvKey == "" {
			dbEnvKey = "DATABASE_URL"
		}
		out = upsertContainerEnvVar(out, corev1.EnvVar{
			Name: dbEnvKey,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: dbSecretName},
					Key:                  "DATABASE_URL",
				},
			},
		})
	}
	if env.Spec.Features != nil {
		cmName := features.ConfigMapName(env.Name)
		out = upsertContainerEnvVar(out, corev1.EnvVar{
			Name:  "DIVERGE_FEATURE_CONFIGMAP",
			Value: cmName,
		})
		out = upsertContainerEnvVar(out, corev1.EnvVar{
			Name:  "FLAGD_FLAG_PATH",
			Value: "/etc/diverge/flags/flags.json",
		})
	}
	if len(env.Status.FeatureEnvVars) > 0 {
		keys := make([]string, 0, len(env.Status.FeatureEnvVars))
		for k := range env.Status.FeatureEnvVars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = upsertContainerEnvVar(out, corev1.EnvVar{
				Name:  k,
				Value: env.Status.FeatureEnvVars[k],
			})
		}
	}
	if len(env.Status.AsyncEnvVars) > 0 {
		keys := make([]string, 0, len(env.Status.AsyncEnvVars))
		for k := range env.Status.AsyncEnvVars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = upsertContainerEnvVar(out, corev1.EnvVar{
				Name:  k,
				Value: env.Status.AsyncEnvVars[k],
			})
		}
	}
	return out
}

func hasEnvFromSecret(envFrom []corev1.EnvFromSource, secretName string) bool {
	for _, ef := range envFrom {
		if ef.SecretRef != nil && ef.SecretRef.Name == secretName {
			return true
		}
	}
	return false
}

func stripPodTemplateSecrets(spec *corev1.PodSpec) {
	if spec == nil {
		return
	}
	removedVolumes := make(map[string]struct{})
	if len(spec.Volumes) > 0 {
		keptVolumes := make([]corev1.Volume, 0, len(spec.Volumes))
		for _, vol := range spec.Volumes {
			if vol.Secret != nil {
				removedVolumes[vol.Name] = struct{}{}
				continue
			}
			if vol.Projected != nil {
				keptSources := make([]corev1.VolumeProjection, 0, len(vol.Projected.Sources))
				for _, src := range vol.Projected.Sources {
					if src.Secret != nil {
						continue
					}
					keptSources = append(keptSources, src)
				}
				if len(keptSources) == 0 {
					removedVolumes[vol.Name] = struct{}{}
					continue
				}
				vol.Projected.Sources = keptSources
			}
			keptVolumes = append(keptVolumes, vol)
		}
		if len(keptVolumes) == 0 {
			spec.Volumes = nil
		} else {
			spec.Volumes = keptVolumes
		}
	}

	for i := range spec.Containers {
		c := &spec.Containers[i]
		c.EnvFrom, c.Env, c.VolumeMounts = stripContainerSecretFields(c.EnvFrom, c.Env, c.VolumeMounts, removedVolumes)
	}
	for i := range spec.InitContainers {
		c := &spec.InitContainers[i]
		c.EnvFrom, c.Env, c.VolumeMounts = stripContainerSecretFields(c.EnvFrom, c.Env, c.VolumeMounts, removedVolumes)
	}
	for i := range spec.EphemeralContainers {
		c := &spec.EphemeralContainers[i]
		c.EnvFrom, c.Env, c.VolumeMounts = stripContainerSecretFields(c.EnvFrom, c.Env, c.VolumeMounts, removedVolumes)
	}
}

func stripContainerSecretFields(
	envFrom []corev1.EnvFromSource,
	env []corev1.EnvVar,
	mounts []corev1.VolumeMount,
	removedVolumes map[string]struct{},
) ([]corev1.EnvFromSource, []corev1.EnvVar, []corev1.VolumeMount) {
	if len(envFrom) > 0 {
		kept := make([]corev1.EnvFromSource, 0, len(envFrom))
		for _, ef := range envFrom {
			if ef.SecretRef != nil {
				continue
			}
			kept = append(kept, ef)
		}
		if len(kept) == 0 {
			envFrom = nil
		} else {
			envFrom = kept
		}
	}
	if len(env) > 0 {
		kept := make([]corev1.EnvVar, 0, len(env))
		for _, ev := range env {
			if ev.ValueFrom != nil && ev.ValueFrom.SecretKeyRef != nil {
				continue
			}
			kept = append(kept, ev)
		}
		if len(kept) == 0 {
			env = nil
		} else {
			env = kept
		}
	}
	if len(mounts) > 0 && len(removedVolumes) > 0 {
		kept := make([]corev1.VolumeMount, 0, len(mounts))
		for _, vm := range mounts {
			if _, removed := removedVolumes[vm.Name]; removed {
				continue
			}
			kept = append(kept, vm)
		}
		if len(kept) == 0 {
			mounts = nil
		} else {
			mounts = kept
		}
	}
	return envFrom, env, mounts
}

func upsertVolumeMount(c *corev1.Container, mount corev1.VolumeMount) {
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == mount.Name {
			c.VolumeMounts[i] = mount
			return
		}
	}
	c.VolumeMounts = append(c.VolumeMounts, mount)
}

func upsertConfigMapVolume(podSpec *corev1.PodSpec, volumeName, configMapName string) {
	vol := corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: configMapName},
			},
		},
	}
	for i := range podSpec.Volumes {
		if podSpec.Volumes[i].Name == volumeName {
			podSpec.Volumes[i] = vol
			return
		}
	}
	podSpec.Volumes = append(podSpec.Volumes, vol)
}

func applyResourceOverride(dst *corev1.ResourceRequirements, override *v1alpha1.ResourceOverride) error {
	setQty := func(list *corev1.ResourceList, key corev1.ResourceName, raw string) error {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil
		}
		q, err := resource.ParseQuantity(raw)
		if err != nil {
			return fmt.Errorf("%s %q: %w", key, raw, err)
		}
		if *list == nil {
			*list = corev1.ResourceList{}
		}
		(*list)[key] = q
		return nil
	}
	if err := setQty(&dst.Requests, corev1.ResourceCPU, override.CPURequest); err != nil {
		return err
	}
	if err := setQty(&dst.Requests, corev1.ResourceMemory, override.MemoryRequest); err != nil {
		return err
	}
	if err := setQty(&dst.Limits, corev1.ResourceCPU, override.CPULimit); err != nil {
		return err
	}
	if err := setQty(&dst.Limits, corev1.ResourceMemory, override.MemoryLimit); err != nil {
		return err
	}
	return nil
}
