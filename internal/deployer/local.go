package deployer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	discoveryv1apply "k8s.io/client-go/applyconfigurations/discovery/v1"
	metav1apply "k8s.io/client-go/applyconfigurations/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/divergedev/diverge/api/v1alpha1"
)

const defaultTunnelProxyPort int32 = 8081

const (
	dns1123LabelMaxLen  = 63
	tunnelHashSuffixLen = 8
)

var (
	// ErrInvalidEndpoint indicates the local endpoint is not a valid IPv4 host:port.
	ErrInvalidEndpoint = errors.New("invalid endpoint format: expected host:port")
	// ErrMissingEndpoint indicates neither tunnel mode nor a static endpoint was configured.
	ErrMissingEndpoint = errors.New("local mode requires endpoint or tunnel to be set")
	// ErrTunnelServerNotConfigured indicates tunnel mode was requested without --tunnel-server-service.
	ErrTunnelServerNotConfigured = errors.New("tunnel mode requires --tunnel-server-service to be configured")
	// ErrNoTunnelServerEndpoints indicates no ready diverge-server pod IPs were found for the tunnel server service.
	ErrNoTunnelServerEndpoints = errors.New("no ready tunnel server endpoints found")
)

// IsLocalEnvironment reports whether env uses local/tunnel mode rather than container workload deployment.
func IsLocalEnvironment(env *v1alpha1.Environment) bool {
	return env != nil && env.Spec.ServiceConfig != nil &&
		(strings.TrimSpace(env.Spec.ServiceConfig.Endpoint) != "" || env.Spec.ServiceConfig.Tunnel)
}

// LocalDeployer provisions a ClusterIP Service and EndpointSlice for local or tunnel-backed previews.
type LocalDeployer struct {
	Client              client.Client
	APIReader           client.Reader
	TunnelServerService types.NamespacedName
	TunnelProxyPort     int32
}

func (d *LocalDeployer) targetNamespace(env *v1alpha1.Environment) string {
	targetNS := env.Namespace
	if env.Spec.Deploy.Namespace == "create" {
		targetNS = env.PreviewNamespace()
	}
	return targetNS
}

func localServiceName(env *v1alpha1.Environment) (svcName string, serviceLabel string) {
	if env.Spec.ServiceConfig != nil {
		if s := strings.TrimSpace(env.Spec.ServiceConfig.ServiceName); s != "" {
			return v1alpha1.ServiceConfigServiceName(env.Name, s), s
		}
	}
	if len(env.Spec.Deploy.ChangedServices) > 0 {
		if s := strings.TrimSpace(env.Spec.Deploy.ChangedServices[0]); s != "" {
			return v1alpha1.ServiceConfigServiceName(env.Name, s), s
		}
	}
	return env.Name, ""
}

// EnvironmentTunnelKey returns the target namespace, routing header value (preview ID),
// and service label used to match a tunnel-backed Environment to its tunnel Lease.
func EnvironmentTunnelKey(env *v1alpha1.Environment) (targetNS, headerValue, serviceLabel string) {
	if env == nil {
		return "", "", ""
	}
	targetNS = env.Namespace
	if env.Spec.Deploy.Namespace == "create" {
		targetNS = env.PreviewNamespace()
	}
	headerValue = strings.TrimSpace(env.Spec.Routing.HeaderValue)
	if headerValue == "" {
		headerValue = env.Name
	}
	_, serviceLabel = localServiceName(env)
	return targetNS, headerValue, serviceLabel
}

// TunnelLeaseName computes the deterministic DNS-1123 Kubernetes Lease name for a tunnel,
// matching internal/server/tunnel_naming.go.
func TunnelLeaseName(previewID, service string) string {
	if service == "" {
		return tunnelResourceName("diverge-tunnel-lease", previewID, "")
	}
	return tunnelResourceName("diverge-tlease", previewID, service)
}

func tunnelResourceName(prefix, previewID, service string) string {
	raw := prefix + "-" + previewID
	if service != "" {
		raw += "-" + service
	}
	if service == "" && len(raw) <= dns1123LabelMaxLen {
		return raw
	}

	hashInput := prefix + "/" + previewID + "/" + service
	sum := sha256.Sum256([]byte(hashInput))
	hashSuffix := hex.EncodeToString(sum[:])[:tunnelHashSuffixLen]

	maxPrefixLen := dns1123LabelMaxLen - 1 - tunnelHashSuffixLen // 54
	if len(raw) > maxPrefixLen {
		raw = raw[:maxPrefixLen]
	}
	raw = strings.Trim(raw, "-")
	if raw == "" {
		return "t-" + hashSuffix
	}
	return raw + "-" + hashSuffix
}

func sortedSetKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func activeTunnelHolderPod(lease *coordinationv1.Lease, previewID, service string, now time.Time) string {
	if lease == nil || !lease.DeletionTimestamp.IsZero() {
		return ""
	}
	if lease.Labels["divergedev.com/tunnel"] != "true" {
		return ""
	}
	if lease.Labels["divergedev.com/preview-id"] != previewID {
		return ""
	}
	if lease.Labels["divergedev.com/service"] != service {
		return ""
	}
	if lease.Spec.HolderIdentity == nil {
		return ""
	}
	if lease.Spec.RenewTime == nil || lease.Spec.LeaseDurationSeconds == nil || *lease.Spec.LeaseDurationSeconds <= 0 {
		return ""
	}
	expiresAt := lease.Spec.RenewTime.Add(time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second)
	if now.After(expiresAt) {
		return ""
	}
	podName, tunnelID, ok := strings.Cut(strings.TrimSpace(*lease.Spec.HolderIdentity), ":")
	if !ok || strings.TrimSpace(podName) == "" || strings.TrimSpace(tunnelID) == "" {
		return ""
	}
	return strings.TrimSpace(podName)
}

func (d *LocalDeployer) resolveTunnelHolderPod(ctx context.Context, targetNS, headerValue, serviceLabel string) (string, error) {
	if targetNS == "" || headerValue == "" {
		return "", nil
	}

	reader := client.Reader(d.Client)
	if d.APIReader != nil {
		reader = d.APIReader
	}

	leaseName := TunnelLeaseName(headerValue, serviceLabel)
	var lease coordinationv1.Lease
	if err := reader.Get(ctx, client.ObjectKey{Namespace: targetNS, Name: leaseName}, &lease); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to get tunnel lease %q: %w", leaseName, err)
	}

	return activeTunnelHolderPod(&lease, headerValue, serviceLabel, time.Now()), nil
}

func (d *LocalDeployer) resolveTunnelEndpoints(ctx context.Context, targetPodName string) ([]string, discoveryv1.AddressType, error) {
	if strings.TrimSpace(d.TunnelServerService.Namespace) == "" || strings.TrimSpace(d.TunnelServerService.Name) == "" {
		return nil, "", ErrTunnelServerNotConfigured
	}

	reader := client.Reader(d.Client)
	if d.APIReader != nil {
		reader = d.APIReader
	}

	var sliceList discoveryv1.EndpointSliceList
	if err := reader.List(ctx, &sliceList,
		client.InNamespace(d.TunnelServerService.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: d.TunnelServerService.Name},
	); err != nil {
		return nil, "", fmt.Errorf("failed to list tunnel server endpointslices: %w", err)
	}

	allIPv4 := make(map[string]struct{})
	allIPv6 := make(map[string]struct{})
	podIPv4 := make(map[string]struct{})
	podIPv6 := make(map[string]struct{})

	for i := range sliceList.Items {
		slice := &sliceList.Items[i]
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}
			matchesPod := targetPodName != "" &&
				ep.TargetRef != nil &&
				(ep.TargetRef.Kind == "" || ep.TargetRef.Kind == "Pod") &&
				ep.TargetRef.Name == targetPodName
			for _, addr := range ep.Addresses {
				ip := net.ParseIP(strings.TrimSpace(addr))
				if ip == nil {
					continue
				}
				ipStr := ip.String()
				if ip.To4() != nil || slice.AddressType == discoveryv1.AddressTypeIPv4 {
					allIPv4[ipStr] = struct{}{}
					if matchesPod {
						podIPv4[ipStr] = struct{}{}
					}
				} else if slice.AddressType == discoveryv1.AddressTypeIPv6 {
					allIPv6[ipStr] = struct{}{}
					if matchesPod {
						podIPv6[ipStr] = struct{}{}
					}
				}
			}
		}
	}

	if len(podIPv4) > 0 {
		return sortedSetKeys(podIPv4), discoveryv1.AddressTypeIPv4, nil
	}
	if len(podIPv6) > 0 {
		return sortedSetKeys(podIPv6), discoveryv1.AddressTypeIPv6, nil
	}
	if len(allIPv4) > 0 {
		return sortedSetKeys(allIPv4), discoveryv1.AddressTypeIPv4, nil
	}
	if len(allIPv6) > 0 {
		return sortedSetKeys(allIPv6), discoveryv1.AddressTypeIPv6, nil
	}
	return nil, "", ErrNoTunnelServerEndpoints
}

// Deploy creates or updates a ClusterIP Service and EndpointSlice backing a local or tunnel-backed Environment.
func (d *LocalDeployer) Deploy(ctx context.Context, env *v1alpha1.Environment) error {
	if env == nil || env.Spec.ServiceConfig == nil {
		return ErrMissingEndpoint
	}

	cfg := env.Spec.ServiceConfig
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if !cfg.Tunnel && endpoint == "" {
		return ErrMissingEndpoint
	}
	if cfg.Tunnel && endpoint != "" {
		return fmt.Errorf("%w: tunnel and endpoint are mutually exclusive", ErrInvalidEndpoint)
	}

	targetNS := d.targetNamespace(env)
	svcName, serviceLabel := localServiceName(env)

	var (
		addresses   []string
		addressType discoveryv1.AddressType
		svcPort     int32
		targetPort  int32
	)

	if cfg.Tunnel {
		_, headerValue, _ := EnvironmentTunnelKey(env)
		targetPodName, err := d.resolveTunnelHolderPod(ctx, targetNS, headerValue, serviceLabel)
		if err != nil {
			return err
		}
		addresses, addressType, err = d.resolveTunnelEndpoints(ctx, targetPodName)
		if err != nil {
			return err
		}
		targetPort = d.TunnelProxyPort
		if targetPort <= 0 {
			targetPort = defaultTunnelProxyPort
		}
		svcPort = cfg.Port
		if svcPort <= 0 {
			svcPort = 8080
		}
	} else {
		host, portStr, err := net.SplitHostPort(endpoint)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidEndpoint, err)
		}
		if net.ParseIP(host).To4() == nil {
			return fmt.Errorf("%w: invalid IPv4 address %q", ErrInvalidEndpoint, host)
		}
		portNum, err := strconv.ParseInt(portStr, 10, 32)
		if err != nil {
			return fmt.Errorf("%w: invalid port %q: %v", ErrInvalidEndpoint, portStr, err)
		}
		if portNum < 1 || portNum > 65535 {
			return fmt.Errorf("%w: port must be between 1 and 65535", ErrInvalidEndpoint)
		}
		addresses = []string{host}
		addressType = discoveryv1.AddressTypeIPv4
		targetPort = int32(portNum)
		svcPort = cfg.Port
		if svcPort <= 0 {
			svcPort = targetPort
		}
	}

	labels := map[string]string{
		"divergedev.com/managed-by":  "diverge",
		"divergedev.com/environment": env.Name,
	}
	if serviceLabel != "" {
		labels["divergedev.com/service"] = serviceLabel
	}

	appProtocol := "http"
	if strings.EqualFold(strings.TrimSpace(cfg.Protocol), "grpc") {
		appProtocol = "kubernetes.io/h2c"
	}

	// Create or Update ClusterIP Service (Envoy/Istio Ambient/GAMMA route reliably to ClusterIP VIPs).
	svcApply := corev1apply.Service(svcName, targetNS).
		WithLabels(labels).
		WithSpec(corev1apply.ServiceSpec().
			WithType(corev1.ServiceTypeClusterIP).
			WithPorts(corev1apply.ServicePort().
				WithName("http").
				WithProtocol(corev1.ProtocolTCP).
				WithPort(svcPort).
				WithTargetPort(intstr.FromInt32(targetPort)).
				WithAppProtocol(appProtocol)))

	if err := d.Client.Apply(ctx, svcApply, client.FieldOwner("diverge"), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply local service: %w", err)
	}

	// Fetch the Service UID so the EndpointSlice is garbage-collected with it.
	var actualSvc corev1.Service
	if err := d.Client.Get(ctx, client.ObjectKey{Name: svcName, Namespace: targetNS}, &actualSvc); err != nil {
		return fmt.Errorf("failed to get local service to set owner reference: %w", err)
	}

	epsLabels := make(map[string]string, len(labels)+2)
	for k, v := range labels {
		epsLabels[k] = v
	}
	epsLabels["endpointslice.kubernetes.io/managed-by"] = "diverge"
	epsLabels[discoveryv1.LabelServiceName] = svcName

	epApplyConfigs := make([]*discoveryv1apply.EndpointApplyConfiguration, 0, len(addresses))
	for _, addr := range addresses {
		epApplyConfigs = append(epApplyConfigs, discoveryv1apply.Endpoint().
			WithAddresses(addr).
			WithConditions(discoveryv1apply.EndpointConditions().WithReady(true)))
	}

	epsApply := discoveryv1apply.EndpointSlice(svcName, targetNS).
		WithLabels(epsLabels).
		WithOwnerReferences(metav1apply.OwnerReference().
			WithAPIVersion("v1").
			WithKind("Service").
			WithName(svcName).
			WithUID(actualSvc.UID)).
		WithAddressType(addressType).
		WithEndpoints(epApplyConfigs...).
		WithPorts(discoveryv1apply.EndpointPort().
			WithName("http").
			WithProtocol(corev1.ProtocolTCP).
			WithPort(targetPort))

	if err := d.Client.Apply(ctx, epsApply, client.FieldOwner("diverge"), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply endpointslice: %w", err)
	}

	return nil
}

// Teardown removes the local EndpointSlice and Service created for env.
func (d *LocalDeployer) Teardown(ctx context.Context, env *v1alpha1.Environment) error {
	targetNS := d.targetNamespace(env)
	svcName, _ := localServiceName(env)

	eps := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: targetNS,
		},
	}
	if err := d.Client.Delete(ctx, eps); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete endpointslice: %w", err)
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: targetNS,
		},
	}
	if err := d.Client.Delete(ctx, svc); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete local service: %w", err)
	}

	return nil
}

// Status reports the EndpointSlice/Service readiness for env, returning an empty slice once deleted during teardown.
func (d *LocalDeployer) Status(ctx context.Context, env *v1alpha1.Environment) ([]ServiceStatus, error) {
	targetNS := d.targetNamespace(env)
	svcName, serviceLabel := localServiceName(env)
	serviceField := serviceLabel
	if serviceField == "" {
		serviceField = svcName
	}

	eps := &discoveryv1.EndpointSlice{}
	epsErr := d.Client.Get(ctx, client.ObjectKey{Name: svcName, Namespace: targetNS}, eps)

	if !env.DeletionTimestamp.IsZero() {
		if epsErr != nil && !apierrors.IsNotFound(epsErr) {
			return nil, fmt.Errorf("failed to get endpointslice status: %w", epsErr)
		}
		svc := &corev1.Service{}
		svcErr := d.Client.Get(ctx, client.ObjectKey{Name: svcName, Namespace: targetNS}, svc)
		if svcErr != nil && !apierrors.IsNotFound(svcErr) {
			return nil, fmt.Errorf("failed to get service status: %w", svcErr)
		}
		if apierrors.IsNotFound(epsErr) && apierrors.IsNotFound(svcErr) {
			return nil, nil
		}
		return []ServiceStatus{{
			Name:       svcName,
			Service:    serviceField,
			SyncStatus: "Applied",
			Health:     "Terminating",
		}}, nil
	}

	status := ServiceStatus{
		Name:       svcName,
		Service:    serviceField,
		SyncStatus: "Applied",
	}

	if epsErr != nil {
		if apierrors.IsNotFound(epsErr) {
			status.Health = "Missing"
			return []ServiceStatus{status}, nil
		}
		return nil, fmt.Errorf("failed to get endpointslice status: %w", epsErr)
	}

	for _, ep := range eps.Endpoints {
		if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
			status.Health = "Healthy"
			return []ServiceStatus{status}, nil
		}
	}
	status.Health = "Missing"
	return []ServiceStatus{status}, nil
}
