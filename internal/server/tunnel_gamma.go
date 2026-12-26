package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultTunnelProxyServiceName = "diverge-tunnel-proxy"
	gammaRouteAPIVersion          = "gateway.networking.k8s.io/v1"
	gammaRouteKind                = "HTTPRoute"
	gammaManagedByLabel           = "divergedev.com/managed-by"
	gammaManagedByValue           = "diverge"
	gammaRoleLabel                = "divergedev.com/role"
	gammaRoleValue                = "tunnel"
	gammaEnvironmentLabel         = "divergedev.com/environment"
	gammaTunnelIDAnnotation       = "divergedev.com/tunnel-id"
)

var (
	gammaNonDNS1123Chars = regexp.MustCompile(`[^a-z0-9-]+`)
	gammaMultiHyphens    = regexp.MustCompile(`-{2,}`)
	gammaDNS1123LabelRe  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	gammaHTTPRouteGVK    = schema.GroupVersionKind{
		Group:   "gateway.networking.k8s.io",
		Version: "v1",
		Kind:    gammaRouteKind,
	}
)

func sanitizeDNS1123Segment(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = gammaNonDNS1123Chars.ReplaceAllString(s, "-")
	s = gammaMultiHyphens.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	return s
}

// gammaTunnelRouteName returns a deterministic, DNS-1123 valid (<= 63 char) HTTPRoute name
// for an east-west GAMMA tunnel route. When the combined name exceeds 63 characters or
// sanitization alters either segment, an 8-char SHA-256 suffix is appended to prevent collisions.
func gammaTunnelRouteName(env, svc string) string {
	sEnv := sanitizeDNS1123Segment(env)
	sSvc := sanitizeDNS1123Segment(svc)

	raw := "diverge-tunnel"
	if sEnv != "" {
		raw += "-" + sEnv
	}
	if sSvc != "" {
		raw += "-" + sSvc
	}

	needsHash := len(raw) > dns1123LabelMaxLen || sEnv != env || sSvc != svc || sEnv == "" || sSvc == ""
	if !needsHash {
		return raw
	}

	sum := sha256.Sum256([]byte(env + "\x00" + svc))
	hashSuffix := hex.EncodeToString(sum[:])[:tunnelHashSuffixLen]

	maxPrefixLen := dns1123LabelMaxLen - 1 - tunnelHashSuffixLen // 54
	if len(raw) > maxPrefixLen {
		raw = raw[:maxPrefixLen]
	}
	raw = strings.Trim(raw, "-")
	if raw == "" {
		return "diverge-tunnel-" + hashSuffix
	}
	return raw + "-" + hashSuffix
}

// parseTunnelProxyServiceAddr extracts optional service name, namespace, and port
// from a cluster-internal address such as "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081".
func parseTunnelProxyServiceAddr(addr string) (svcName, namespace string, port int32) {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return "", "", 0
	}
	trimmed = strings.TrimPrefix(trimmed, "https://")
	trimmed = strings.TrimPrefix(trimmed, "http://")
	if idx := strings.IndexByte(trimmed, '/'); idx != -1 {
		trimmed = trimmed[:idx]
	}

	host := trimmed
	if h, p, err := net.SplitHostPort(trimmed); err == nil {
		host = h
		if parsed, convErr := strconv.Atoi(p); convErr == nil && parsed >= 1 && parsed <= 65535 {
			port = int32(parsed)
		}
	}

	parts := strings.Split(host, ".")
	if len(parts) >= 1 && gammaDNS1123LabelRe.MatchString(parts[0]) {
		svcName = parts[0]
	}
	if len(parts) >= 2 && gammaDNS1123LabelRe.MatchString(parts[1]) && parts[1] != "svc" && parts[1] != "cluster" && parts[1] != "local" {
		namespace = parts[1]
	}
	return svcName, namespace, port
}

func (tm *TunnelManager) shouldEmitGammaTunnelRoute() bool {
	return !tm.createPerTunnelServices && tm.enableGammaTunnels
}

func isManagedGammaTunnelRoute(obj *unstructured.Unstructured) bool {
	labels := obj.GetLabels()
	return labels[gammaManagedByLabel] == gammaManagedByValue && labels[gammaRoleLabel] == gammaRoleValue
}

func (tm *TunnelManager) buildGammaTunnelRoute(ns, env, svc, tunnelID string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(gammaRouteAPIVersion)
	u.SetKind(gammaRouteKind)
	u.SetName(gammaTunnelRouteName(env, svc))
	u.SetNamespace(ns)
	u.SetLabels(map[string]string{
		gammaManagedByLabel:   gammaManagedByValue,
		gammaRoleLabel:        gammaRoleValue,
		gammaEnvironmentLabel: env,
	})
	if tunnelID != "" {
		u.SetAnnotations(map[string]string{
			gammaTunnelIDAnnotation: tunnelID,
		})
	}
	u.Object["spec"] = map[string]interface{}{
		"parentRefs": []interface{}{
			map[string]interface{}{
				"group":     "",
				"kind":      "Service",
				"name":      svc,
				"namespace": ns,
			},
		},
		"rules": []interface{}{
			map[string]interface{}{
				"matches": []interface{}{
					map[string]interface{}{
						"headers": []interface{}{
							map[string]interface{}{
								"type":  "Exact",
								"name":  "x-diverge-env",
								"value": env,
							},
						},
					},
				},
				"filters": []interface{}{
					map[string]interface{}{
						"type": "RequestHeaderModifier",
						"requestHeaderModifier": map[string]interface{}{
							"set": []interface{}{
								map[string]interface{}{
									"name":  "X-Diverge-Env",
									"value": env,
								},
								map[string]interface{}{
									"name":  "X-Diverge-Service",
									"value": svc,
								},
								map[string]interface{}{
									"name":  "X-Diverge-Namespace",
									"value": ns,
								},
							},
						},
					},
				},
				"backendRefs": []interface{}{
					map[string]interface{}{
						"name":      tm.tunnelProxyServiceName,
						"namespace": tm.tunnelProxyNamespace,
						"port":      int64(tm.tunnelProxyPort),
					},
				},
			},
		},
	}
	return u
}

func (tm *TunnelManager) reconcileGammaTunnelRoute(ctx context.Context, ns, env, svc, tunnelID, leaseName string) error {
	if !tm.shouldEmitGammaTunnelRoute() {
		return nil
	}
	if tm.crdClient == nil {
		return nil
	}
	if ns == "" || env == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("namespace and environment are required for GAMMA HTTPRoute"))
	}
	if !tm.isNamespaceAllowed(ns) {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("namespace %q is not allowed for tunnels", ns))
	}
	if svc == "" {
		tm.logger.Debug("skipping GAMMA HTTPRoute for unnamed tunnel", "env", env, "namespace", ns)
		return nil
	}
	if leaseName != "" {
		if err := tm.ensureLeaseHolder(ctx, ns, leaseName, tunnelID); err != nil {
			return err
		}
	}

	route := tm.buildGammaTunnelRoute(ns, env, svc, tunnelID)
	if err := tm.crdClient.Create(ctx, route); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create GAMMA HTTPRoute %s/%s: %w", ns, route.GetName(), err)
		}
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(gammaHTTPRouteGVK)
		if getErr := tm.crdClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: route.GetName()}, existing); getErr != nil {
			return fmt.Errorf("failed to get existing GAMMA HTTPRoute %s/%s: %w", ns, route.GetName(), getErr)
		}
		if !isManagedGammaTunnelRoute(existing) {
			return fmt.Errorf("refusing to overwrite unmanaged HTTPRoute %s/%s", ns, route.GetName())
		}
		if leaseName != "" {
			if holdErr := tm.ensureLeaseHolder(ctx, ns, leaseName, tunnelID); holdErr != nil {
				return holdErr
			}
		}
		route.SetResourceVersion(existing.GetResourceVersion())
		if updErr := tm.crdClient.Update(ctx, route); updErr != nil {
			return fmt.Errorf("failed to update GAMMA HTTPRoute %s/%s: %w", ns, route.GetName(), updErr)
		}
	}

	tm.logger.Info("reconciled GAMMA tunnel HTTPRoute",
		"name", route.GetName(),
		"namespace", ns,
		"env", env,
		"service", svc,
		"backend_service", tm.tunnelProxyServiceName,
		"backend_namespace", tm.tunnelProxyNamespace,
		"backend_port", tm.tunnelProxyPort,
	)
	return nil
}

func (tm *TunnelManager) deleteGammaTunnelRoute(ctx context.Context, ns, env, svc, tunnelID string) {
	if !tm.shouldEmitGammaTunnelRoute() {
		return
	}
	if tm.crdClient == nil || ns == "" || env == "" || svc == "" {
		return
	}

	name := gammaTunnelRouteName(env, svc)
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(gammaHTTPRouteGVK)
	if err := tm.crdClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, existing); err != nil {
		if !apierrors.IsNotFound(err) {
			tm.logger.Warn("failed to get GAMMA tunnel HTTPRoute for deletion",
				"name", name, "namespace", ns, "err", err)
		}
		return
	}
	if !isManagedGammaTunnelRoute(existing) {
		tm.logger.Warn("skipping deletion of unmanaged HTTPRoute", "name", name, "namespace", ns)
		return
	}
	if tunnelID != "" {
		if existingID := existing.GetAnnotations()[gammaTunnelIDAnnotation]; existingID != "" && existingID != tunnelID {
			return
		}
	}
	if err := tm.crdClient.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
		tm.logger.Warn("failed to delete GAMMA tunnel HTTPRoute",
			"name", name, "namespace", ns, "err", err)
		return
	}
	tm.logger.Info("deleted GAMMA tunnel HTTPRoute", "name", name, "namespace", ns, "env", env, "service", svc)
}
