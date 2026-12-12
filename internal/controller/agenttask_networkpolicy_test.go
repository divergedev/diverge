package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/divergedev/diverge/api/v1alpha1"
)

func TestReconcileTaskNetworkPolicy_Profiles(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))

	t.Run("airgapped-codemod allows DNS and configured storage CIDRs only", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}
		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "task-airgapped",
				Namespace: "factory-sandboxes",
				UID:       "uid-netpol-1",
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective: "Deterministic codemod",
				Sandbox: v1alpha1.AgentTaskSandbox{
					NetworkProfile:     v1alpha1.AgentTaskNetworkProfileAirgappedCodemod,
					AllowedEgressCIDRs: []string{"199.36.153.4/30"},
				},
			},
		}

		require.NoError(t, r.reconcileTaskNetworkPolicy(ctx, task))

		np := &networkingv1.NetworkPolicy{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{
			Namespace: "factory-sandboxes",
			Name:      taskNetworkPolicyName(task.Name),
		}, np))
		require.Len(t, np.OwnerReferences, 1)
		assert.Equal(t, task.Name, np.OwnerReferences[0].Name)
		assert.Empty(t, np.Spec.Ingress)
		// Rule 0 = DNS (UDP/TCP 53), Rule 1 = AllowedEgressCIDRs (TCP 443)
		require.Len(t, np.Spec.Egress, 2)
		assert.Equal(t, "199.36.153.4/30", np.Spec.Egress[1].To[0].IPBlock.CIDR)
	})

	t.Run("egress-proxy-only adds proxy namespace/pod selector", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}
		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "task-proxy-only",
				Namespace: "factory-sandboxes",
				UID:       "uid-netpol-2",
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective: "LLM repair",
				Sandbox: v1alpha1.AgentTaskSandbox{
					NetworkProfile:         v1alpha1.AgentTaskNetworkProfileEgressProxyOnly,
					EgressProxyNamespace:   "platform",
					EgressProxyPodSelector: map[string]string{"app.kubernetes.io/name": "egress-proxy"},
					AllowedEgressCIDRs:     []string{"199.36.153.4/30"},
				},
			},
		}

		require.NoError(t, r.reconcileTaskNetworkPolicy(ctx, task))

		np := &networkingv1.NetworkPolicy{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{
			Namespace: "factory-sandboxes",
			Name:      taskNetworkPolicyName(task.Name),
		}, np))
		require.Len(t, np.Spec.Egress, 3)
		proxyPeer := np.Spec.Egress[2].To[0]
		require.NotNil(t, proxyPeer.NamespaceSelector)
		assert.Equal(t, "platform", proxyPeer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"])
		require.NotNil(t, proxyPeer.PodSelector)
		assert.Equal(t, "egress-proxy", proxyPeer.PodSelector.MatchLabels["app.kubernetes.io/name"])
		var gotDefaultPorts []int
		for _, p := range np.Spec.Egress[2].Ports {
			gotDefaultPorts = append(gotDefaultPorts, p.Port.IntValue())
		}
		assert.Equal(t, []int{443, 8080, 8091}, gotDefaultPorts)
	})

	t.Run("preview-verify configures custom proxy ports and cross-namespace preview selector", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		r := &AgentTaskReconciler{Client: c, Scheme: scheme}
		task := &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "task-preview-verify",
				Namespace: "factory-sandboxes",
				UID:       "uid-netpol-3",
			},
			Spec: v1alpha1.AgentTaskSpec{
				Objective: "Verify preview",
				Sandbox: v1alpha1.AgentTaskSandbox{
					NetworkProfile:         v1alpha1.AgentTaskNetworkProfilePreviewVerify,
					EgressProxyNamespace:   "platform",
					EgressProxyPodSelector: map[string]string{"app.kubernetes.io/name": "egress-proxy"},
					EgressProxyPorts:       []int32{8443, 8080, 8443},
					PreviewNamespace:       "diverge-previews",
				},
			},
		}

		require.NoError(t, r.reconcileTaskNetworkPolicy(ctx, task))

		np := &networkingv1.NetworkPolicy{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{
			Namespace: "factory-sandboxes",
			Name:      taskNetworkPolicyName(task.Name),
		}, np))
		// Rule 0 = DNS, Rule 1 = Proxy (deduped sorted ports), Rule 2 = Preview
		require.Len(t, np.Spec.Egress, 3)
		var gotPorts []int
		for _, p := range np.Spec.Egress[1].Ports {
			gotPorts = append(gotPorts, p.Port.IntValue())
		}
		assert.Equal(t, []int{8080, 8443}, gotPorts)

		previewPeer := np.Spec.Egress[2].To[0]
		require.NotNil(t, previewPeer.NamespaceSelector)
		assert.Equal(t, "diverge-previews", previewPeer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"])
		require.NotNil(t, previewPeer.PodSelector)
		assert.Equal(t, linkedPreviewEnvironmentName(task.Name), previewPeer.PodSelector.MatchLabels["divergedev.com/environment"])
	})
}
