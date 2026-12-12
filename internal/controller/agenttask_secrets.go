package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
)

// TaskSecretsMountPath is the read-only mount path inside sandbox pods for per-task Secrets.
const TaskSecretsMountPath = "/run/diverge/secrets"

func buildTaskSecretData(task *v1alpha1.AgentTask) (map[string][]byte, error) {
	if task == nil {
		return nil, nil
	}
	data := make(map[string][]byte)
	if task.Spec.Repository.PushMode == v1alpha1.AgentTaskPushModeNone {
		if u := strings.TrimSpace(task.Spec.Repository.TarballURL); u != "" {
			data["tarball_url"] = []byte(u)
		}
		if u := strings.TrimSpace(task.Spec.Repository.UploadPatchURL); u != "" {
			data["upload_patch_url"] = []byte(u)
		}
		if u := strings.TrimSpace(task.Spec.Repository.UploadMetaURL); u != "" {
			data["upload_meta_url"] = []byte(u)
		}
	}
	for k, v := range task.Spec.Sandbox.SecretEnv {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" || trimmedKey == "." || trimmedKey == ".." || trimmedKey != k ||
			strings.Contains(trimmedKey, "/") || strings.Contains(trimmedKey, "\\") || strings.Contains(trimmedKey, "..") {
			return nil, fmt.Errorf("invalid secretEnv key %q", k)
		}
		data[trimmedKey] = []byte(v)
	}
	return data, nil
}

func (r *AgentTaskReconciler) reconcileTaskSecrets(ctx context.Context, task *v1alpha1.AgentTask) error {
	if task == nil || strings.TrimSpace(task.Spec.Sandbox.SecretRef) != "" {
		return nil
	}
	data, err := buildTaskSecretData(task)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}

	secretName := pkgauth.TaskSecretsName(task.Name)
	sec := &corev1.Secret{}
	getErr := r.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: secretName}, sec)
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		return fmt.Errorf("get task secret %s: %w", secretName, getErr)
	}

	labels := map[string]string{
		"divergedev.com/agent-task":    pkgauth.TaskLabelValue(task.Name),
		"app.kubernetes.io/managed-by": "diverge",
	}

	if apierrors.IsNotFound(getErr) {
		sec = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: task.Namespace,
				Labels:    labels,
			},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}
		if r.Scheme != nil {
			if err := controllerutil.SetControllerReference(task, sec, r.Scheme); err != nil {
				return fmt.Errorf("set owner reference on task secret %s: %w", secretName, err)
			}
		}
		if err := r.Create(ctx, sec); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create task secret %s: %w", secretName, err)
		}
		return nil
	}

	patch := client.MergeFrom(sec.DeepCopy())
	if sec.Labels == nil {
		sec.Labels = make(map[string]string, len(labels))
	}
	for k, v := range labels {
		sec.Labels[k] = v
	}
	sec.Data = data
	if err := r.Patch(ctx, sec, patch); err != nil {
		return fmt.Errorf("patch task secret %s: %w", secretName, err)
	}
	return nil
}

func (r *AgentTaskReconciler) cleanupTaskSecrets(ctx context.Context, task *v1alpha1.AgentTask) error {
	if task == nil || strings.TrimSpace(task.Spec.Sandbox.SecretRef) != "" {
		return nil
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pkgauth.TaskSecretsName(task.Name),
			Namespace: task.Namespace,
		},
	}
	if err := r.Delete(ctx, sec); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete task secret %s: %w", sec.Name, err)
	}
	return nil
}
