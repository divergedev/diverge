package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
)

func TestReconcileAndCleanupTaskSecrets(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &AgentTaskReconciler{Client: c, Scheme: scheme}

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-secret-test",
			Namespace: "factory-sandboxes",
			UID:       "uid-secret-1",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:         "Apply codemod",
			OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.example/base.tar.gz?sig=1",
				UploadPatchURL: "https://storage.example/patch.diff?sig=2",
				UploadMetaURL:  "https://storage.example/meta.json?sig=3",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				SecretEnv: map[string]string{
					"CONVERGE_EGRESS_TOKEN": "hmac-nonce-xyz",
				},
			},
		},
	}

	require.NoError(t, r.reconcileTaskSecrets(ctx, task))

	sec := &corev1.Secret{}
	secName := pkgauth.TaskSecretsName(task.Name)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "factory-sandboxes", Name: secName}, sec))
	assert.Equal(t, "https://storage.example/base.tar.gz?sig=1", string(sec.Data["tarball_url"]))
	assert.Equal(t, "https://storage.example/patch.diff?sig=2", string(sec.Data["upload_patch_url"]))
	assert.Equal(t, "https://storage.example/meta.json?sig=3", string(sec.Data["upload_meta_url"]))
	assert.Equal(t, "hmac-nonce-xyz", string(sec.Data["CONVERGE_EGRESS_TOKEN"]))
	require.Len(t, sec.OwnerReferences, 1)
	assert.Equal(t, task.Name, sec.OwnerReferences[0].Name)

	// Update SecretEnv and re-reconcile idempotently.
	task.Spec.Sandbox.SecretEnv["CONVERGE_EGRESS_TOKEN"] = "hmac-nonce-2"
	require.NoError(t, r.reconcileTaskSecrets(ctx, task))
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "factory-sandboxes", Name: secName}, sec))
	assert.Equal(t, "hmac-nonce-2", string(sec.Data["CONVERGE_EGRESS_TOKEN"]))

	// Cleanup deletes the Secret and is idempotent on repeated calls.
	require.NoError(t, r.cleanupTaskSecrets(ctx, task))
	err := c.Get(ctx, client.ObjectKey{Namespace: "factory-sandboxes", Name: secName}, sec)
	assert.True(t, apierrors.IsNotFound(err))
	require.NoError(t, r.cleanupTaskSecrets(ctx, task))
}

func TestReconcileAndCleanupTaskSecrets_SecretRefNoop(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	callerSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "caller-owned-secret",
			Namespace: "factory-sandboxes",
		},
		Data: map[string][]byte{"tarball_url": []byte("https://storage.example/t.tar.gz")},
	}
	isCtrl := true
	priorManaged := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pkgauth.TaskSecretsName("task-with-secretref"),
			Namespace: "factory-sandboxes",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "divergedev.com/v1alpha1",
				Kind:       "AgentTask",
				Name:       "task-with-secretref",
				UID:        "uid-secretref-1",
				Controller: &isCtrl,
			}},
		},
		Data: map[string][]byte{"tarball_url": []byte("https://storage.example/old.tar.gz")},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(callerSecret, priorManaged).Build()
	r := &AgentTaskReconciler{Client: c, Scheme: scheme}

	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-with-secretref",
			Namespace: "factory-sandboxes",
			UID:       "uid-secretref-1",
		},
		Spec: v1alpha1.AgentTaskSpec{
			Objective:         "Run with caller Secret",
			OrchestrationMode: v1alpha1.AgentTaskOrchestrationModeExternal,
			Repository: v1alpha1.AgentTaskRepository{
				PushMode:       v1alpha1.AgentTaskPushModeNone,
				TarballURL:     "https://storage.example/other.tar.gz",
				UploadPatchURL: "https://storage.example/other.diff",
			},
			Sandbox: v1alpha1.AgentTaskSandbox{
				SecretRef: "caller-owned-secret",
			},
		},
	}

	require.NoError(t, r.reconcileTaskSecrets(ctx, task))

	// Prior Diverge-owned managed secret must be cleaned up when transitioning to secretRef.
	var managed corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: "factory-sandboxes", Name: pkgauth.TaskSecretsName(task.Name)}, &managed)
	assert.True(t, apierrors.IsNotFound(err))

	// Unowned secret sharing the managed name must NOT be deleted.
	unowned := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pkgauth.TaskSecretsName(task.Name),
			Namespace: "factory-sandboxes",
		},
		Data: map[string][]byte{"tarball_url": []byte("https://storage.example/unowned.tar.gz")},
	}
	require.NoError(t, c.Create(ctx, unowned))
	require.NoError(t, r.cleanupTaskSecrets(ctx, task))
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "factory-sandboxes", Name: pkgauth.TaskSecretsName(task.Name)}, &managed))

	// Caller-owned secretRef remains completely untouched.
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "factory-sandboxes", Name: "caller-owned-secret"}, &managed))
	assert.Equal(t, "https://storage.example/t.tar.gz", string(managed.Data["tarball_url"]))
}
