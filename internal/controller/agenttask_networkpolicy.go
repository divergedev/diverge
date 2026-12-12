package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
)

func taskNetworkPolicyName(taskName string) string {
	sanitized := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return '-'
	}, strings.TrimSpace(taskName))
	sanitized = strings.Trim(sanitized, "-")
	if sanitized == "" {
		sanitized = "task"
	}
	candidate := "agenttask-netpol-" + sanitized
	if len(candidate) <= 63 {
		return candidate
	}
	h := sha256.Sum256([]byte(taskName))
	hashStr := hex.EncodeToString(h[:4])
	prefixLen := 63 - 1 - len(hashStr)
	prefix := strings.TrimRight(candidate[:prefixLen], "-")
	return prefix + "-" + hashStr
}

func buildTaskNetworkPolicy(task *v1alpha1.AgentTask) (*networkingv1.NetworkPolicy, error) {
	profile := task.Spec.Sandbox.NetworkProfile
	if profile == "" || profile == v1alpha1.AgentTaskNetworkProfileDefault {
		return nil, nil
	}

	udpProto := corev1.ProtocolUDP
	tcpProto := corev1.ProtocolTCP
	dnsPort := intstr.FromInt(53)

	egressRules := []networkingv1.NetworkPolicyEgressRule{
		{
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: &udpProto, Port: &dnsPort},
				{Protocol: &tcpProto, Port: &dnsPort},
			},
		},
	}

	if len(task.Spec.Sandbox.AllowedEgressCIDRs) > 0 {
		httpsPort := intstr.FromInt(443)
		peers := make([]networkingv1.NetworkPolicyPeer, 0, len(task.Spec.Sandbox.AllowedEgressCIDRs))
		for _, rawCIDR := range task.Spec.Sandbox.AllowedEgressCIDRs {
			cidr := strings.TrimSpace(rawCIDR)
			if cidr == "" {
				continue
			}
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				return nil, fmt.Errorf("invalid allowedEgressCIDR %q: %w", cidr, err)
			}
			peers = append(peers, networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{CIDR: cidr},
			})
		}
		if len(peers) > 0 {
			egressRules = append(egressRules, networkingv1.NetworkPolicyEgressRule{
				To: peers,
				Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: &tcpProto, Port: &httpsPort},
				},
			})
		}
	}

	if profile == v1alpha1.AgentTaskNetworkProfileEgressProxyOnly || profile == v1alpha1.AgentTaskNetworkProfilePreviewVerify {
		if len(task.Spec.Sandbox.EgressProxyPodSelector) > 0 || strings.TrimSpace(task.Spec.Sandbox.EgressProxyNamespace) != "" {
			peer := networkingv1.NetworkPolicyPeer{}
			if len(task.Spec.Sandbox.EgressProxyPodSelector) > 0 {
				sel := make(map[string]string, len(task.Spec.Sandbox.EgressProxyPodSelector))
				keys := make([]string, 0, len(task.Spec.Sandbox.EgressProxyPodSelector))
				for k := range task.Spec.Sandbox.EgressProxyPodSelector {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					sel[k] = task.Spec.Sandbox.EgressProxyPodSelector[k]
				}
				peer.PodSelector = &metav1.LabelSelector{MatchLabels: sel}
			}
			if ns := strings.TrimSpace(task.Spec.Sandbox.EgressProxyNamespace); ns != "" {
				peer.NamespaceSelector = &metav1.LabelSelector{
					MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns},
				}
			}
			ports := resolvedEgressProxyPorts(task.Spec.Sandbox.EgressProxyPorts)
			netPorts := make([]networkingv1.NetworkPolicyPort, 0, len(ports))
			for _, portNum := range ports {
				p := intstr.FromInt(int(portNum))
				netPorts = append(netPorts, networkingv1.NetworkPolicyPort{
					Protocol: &tcpProto,
					Port:     &p,
				})
			}
			egressRules = append(egressRules, networkingv1.NetworkPolicyEgressRule{
				To:    []networkingv1.NetworkPolicyPeer{peer},
				Ports: netPorts,
			})
		}
	}

	if profile == v1alpha1.AgentTaskNetworkProfilePreviewVerify {
		previewEnvName := linkedPreviewEnvironmentName(task.Name)
		previewPeer := networkingv1.NetworkPolicyPeer{
			PodSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"divergedev.com/environment": previewEnvName,
				},
			},
		}
		if previewNS := strings.TrimSpace(task.Spec.Sandbox.PreviewNamespace); previewNS != "" {
			previewPeer.NamespaceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"kubernetes.io/metadata.name": previewNS,
				},
			}
		}
		egressRules = append(egressRules, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{previewPeer},
		})
	}

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskNetworkPolicyName(task.Name),
			Namespace: task.Namespace,
			Labels: map[string]string{
				"divergedev.com/agent-task":    pkgauth.TaskLabelValue(task.Name),
				"app.kubernetes.io/managed-by": "diverge",
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"divergedev.com/agent-task": pkgauth.TaskLabelValue(task.Name),
				},
			},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress,
				networkingv1.PolicyTypeEgress,
			},
			Ingress: []networkingv1.NetworkPolicyIngressRule{},
			Egress:  egressRules,
		},
	}, nil
}

func (r *AgentTaskReconciler) reconcileTaskNetworkPolicy(ctx context.Context, task *v1alpha1.AgentTask) error {
	desired, err := buildTaskNetworkPolicy(task)
	if err != nil {
		return err
	}
	if desired == nil {
		return nil
	}

	existing := &networkingv1.NetworkPolicy{}
	getErr := r.Get(ctx, client.ObjectKey{Namespace: desired.Namespace, Name: desired.Name}, existing)
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		return fmt.Errorf("get task NetworkPolicy %s: %w", desired.Name, getErr)
	}

	if apierrors.IsNotFound(getErr) {
		if r.Scheme != nil {
			if err := controllerutil.SetControllerReference(task, desired, r.Scheme); err != nil {
				return fmt.Errorf("set owner reference on NetworkPolicy %s: %w", desired.Name, err)
			}
		}
		if err := r.Create(ctx, desired); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create task NetworkPolicy %s: %w", desired.Name, err)
		}
		return nil
	}

	patch := client.MergeFrom(existing.DeepCopy())
	existing.Labels = desired.Labels
	existing.Spec = desired.Spec
	if err := r.Patch(ctx, existing, patch); err != nil {
		return fmt.Errorf("patch task NetworkPolicy %s: %w", desired.Name, err)
	}
	return nil
}

func resolvedEgressProxyPorts(configured []int32) []int32 {
	if len(configured) == 0 {
		return []int32{443, 8080, 8091}
	}
	seen := make(map[int32]bool, len(configured))
	ports := make([]int32, 0, len(configured))
	for _, p := range configured {
		if p < 1 || p > 65535 || seen[p] {
			continue
		}
		seen[p] = true
		ports = append(ports, p)
	}
	if len(ports) == 0 {
		return []int32{443, 8080, 8091}
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	return ports
}
