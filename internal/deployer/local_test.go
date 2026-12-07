package deployer

import (
	"context"
	stderrors "errors"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/divergedev/diverge/api/v1alpha1"
)

func TestLocalDeployer_Deploy(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(withApplyMock()).Build()
	d := &LocalDeployer{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-svc",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				Endpoint: "100.100.100.100:8080",
			},
		},
	}

	err := d.Deploy(context.Background(), env)
	if err != nil {
		t.Fatalf("Deploy failed: %v", err)
	}

	// Verify ClusterIP Service
	svc := &corev1.Service{}
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-svc", Namespace: "default"}, svc)
	if err != nil {
		t.Fatalf("Failed to get service: %v", err)
	}
	if svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("Expected ServiceType ClusterIP, got %v", svc.Spec.Type)
	}
	if svc.Spec.ClusterIP == corev1.ClusterIPNone {
		t.Errorf("Expected ClusterIP not to be None, got %v", svc.Spec.ClusterIP)
	}

	// Verify EndpointSlice
	eps := &discoveryv1.EndpointSlice{}
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-svc", Namespace: "default"}, eps)
	if err != nil {
		t.Fatalf("Failed to get endpointslice: %v", err)
	}
	if len(eps.Endpoints) != 1 {
		t.Fatalf("Expected 1 endpoint, got %v", len(eps.Endpoints))
	}
	if eps.Endpoints[0].Addresses[0] != "100.100.100.100" {
		t.Errorf("Expected address 100.100.100.100, got %v", eps.Endpoints[0].Addresses[0])
	}
}

func TestLocalDeployer_Teardown(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(withApplyMock()).Build()
	d := &LocalDeployer{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-svc",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				Endpoint: "100.100.100.100:8080",
			},
		},
	}

	_ = d.Deploy(context.Background(), env)

	err := d.Teardown(context.Background(), env)
	if err != nil {
		t.Fatalf("Teardown failed: %v", err)
	}

	// Verify deletion
	eps := &discoveryv1.EndpointSlice{}
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-svc", Namespace: "default"}, eps)
	if !errors.IsNotFound(err) {
		t.Errorf("Expected EndpointSlice to be deleted, got err: %v", err)
	}
}

func TestLocalDeployer_Status(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(withApplyMock()).Build()
	d := &LocalDeployer{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-svc",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				Endpoint: "100.100.100.100:8080",
			},
		},
	}

	status, err := d.Status(context.Background(), env)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if status[0].Health != "Missing" {
		t.Errorf("Expected Missing, got %v", status[0].Health)
	}

	_ = d.Deploy(context.Background(), env)

	status, err = d.Status(context.Background(), env)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if status[0].Health != "Healthy" {
		t.Errorf("Expected Healthy, got %v", status[0].Health)
	}
}

func TestLocalDeployer_Deploy_Update(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(withApplyMock()).Build()
	d := &LocalDeployer{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-svc",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				Endpoint: "100.100.100.100:8080",
			},
		},
	}

	_ = d.Deploy(context.Background(), env)

	env.Spec.ServiceConfig.Endpoint = "100.100.100.200:8081"
	err := d.Deploy(context.Background(), env)
	if err != nil {
		t.Fatalf("Deploy update failed: %v", err)
	}

	eps := &discoveryv1.EndpointSlice{}
	_ = c.Get(context.Background(), client.ObjectKey{Name: "test-svc", Namespace: "default"}, eps)
	if eps.Endpoints[0].Addresses[0] != "100.100.100.200" {
		t.Errorf("Expected updated address 100.100.100.200, got %v", eps.Endpoints[0].Addresses[0])
	}
	if *eps.Ports[0].Port != 8081 {
		t.Errorf("Expected updated port 8081, got %v", *eps.Ports[0].Port)
	}
}

func TestLocalDeployer_TunnelMode(t *testing.T) {
	ready := true
	notReady := false

	t.Run("resolves ready tunnel server pod IPs, sets ClusterIP service and labels", func(t *testing.T) {
		serverSlice := &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "diverge-server-abc",
				Namespace: "diverge-system",
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "diverge-server",
				},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{
				{Addresses: []string{"10.0.0.2"}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}},
				{Addresses: []string{"10.0.0.9"}, Conditions: discoveryv1.EndpointConditions{Ready: &notReady}},
				{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: nil}},
			},
		}

		c := fake.NewClientBuilder().WithObjects(serverSlice).WithInterceptorFuncs(withApplyMock()).Build()
		d := &LocalDeployer{
			Client:              c,
			APIReader:           c,
			TunnelServerService: types.NamespacedName{Namespace: "diverge-system", Name: "diverge-server"},
			TunnelProxyPort:     8081,
		}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pr-42",
				Namespace: "hello-world",
			},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "hello-world",
					Port:        80,
					Protocol:    "grpc",
					Tunnel:      true,
				},
			},
		}

		if err := d.Deploy(context.Background(), env); err != nil {
			t.Fatalf("Deploy failed: %v", err)
		}

		svc := &corev1.Service{}
		if err := c.Get(context.Background(), client.ObjectKey{Name: "pr-42-hello-world", Namespace: "hello-world"}, svc); err != nil {
			t.Fatalf("Failed to get service: %v", err)
		}
		if svc.Spec.Type != corev1.ServiceTypeClusterIP {
			t.Fatalf("Expected ClusterIP service, got %v", svc.Spec.Type)
		}
		if svc.Labels["divergedev.com/managed-by"] != "diverge" ||
			svc.Labels["divergedev.com/environment"] != "pr-42" ||
			svc.Labels["divergedev.com/service"] != "hello-world" {
			t.Fatalf("Unexpected service labels: %v", svc.Labels)
		}
		if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 80 || svc.Spec.Ports[0].TargetPort.IntValue() != 8081 {
			t.Fatalf("Unexpected service ports: %+v", svc.Spec.Ports)
		}
		if svc.Spec.Ports[0].AppProtocol == nil || *svc.Spec.Ports[0].AppProtocol != "kubernetes.io/h2c" {
			t.Fatalf("Expected kubernetes.io/h2c appProtocol for grpc, got %v", svc.Spec.Ports[0].AppProtocol)
		}

		eps := &discoveryv1.EndpointSlice{}
		if err := c.Get(context.Background(), client.ObjectKey{Name: "pr-42-hello-world", Namespace: "hello-world"}, eps); err != nil {
			t.Fatalf("Failed to get endpointslice: %v", err)
		}
		if len(eps.Endpoints) != 2 {
			t.Fatalf("Expected 2 ready endpoints, got %d", len(eps.Endpoints))
		}
		if eps.Endpoints[0].Addresses[0] != "10.0.0.1" || eps.Endpoints[1].Addresses[0] != "10.0.0.2" {
			t.Fatalf("Expected sorted ready addresses [10.0.0.1, 10.0.0.2], got %+v", eps.Endpoints)
		}
		if len(eps.Ports) != 1 || eps.Ports[0].Port == nil || *eps.Ports[0].Port != 8081 {
			t.Fatalf("Expected endpointslice port 8081, got %+v", eps.Ports)
		}

		// Teardown status reports Terminating while resources exist, and empty once deleted.
		now := metav1.Now()
		env.DeletionTimestamp = &now
		statuses, err := d.Status(context.Background(), env)
		if err != nil {
			t.Fatalf("Status during deletion failed: %v", err)
		}
		if len(statuses) != 1 || statuses[0].Health != "Terminating" {
			t.Fatalf("Expected Terminating status while resources remain, got %+v", statuses)
		}

		if err := d.Teardown(context.Background(), env); err != nil {
			t.Fatalf("Teardown failed: %v", err)
		}
		statuses, err = d.Status(context.Background(), env)
		if err != nil {
			t.Fatalf("Status after teardown failed: %v", err)
		}
		if len(statuses) != 0 {
			t.Fatalf("Expected empty status after teardown, got %+v", statuses)
		}
	})

	t.Run("fails when tunnel server service is not configured", func(t *testing.T) {
		c := fake.NewClientBuilder().WithInterceptorFuncs(withApplyMock()).Build()
		d := &LocalDeployer{Client: c}
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-42", Namespace: "hello-world"},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{ServiceName: "api", Port: 8080, Tunnel: true},
			},
		}
		err := d.Deploy(context.Background(), env)
		if !stderrors.Is(err, ErrTunnelServerNotConfigured) {
			t.Fatalf("Expected ErrTunnelServerNotConfigured, got %v", err)
		}
	})

	t.Run("fails when no ready tunnel server endpoints exist", func(t *testing.T) {
		notReadySlice := &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "diverge-server-empty",
				Namespace: "diverge-system",
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "diverge-server",
				},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{
				{Addresses: []string{"10.0.0.9"}, Conditions: discoveryv1.EndpointConditions{Ready: &notReady}},
			},
		}
		c := fake.NewClientBuilder().WithObjects(notReadySlice).WithInterceptorFuncs(withApplyMock()).Build()
		d := &LocalDeployer{
			Client:              c,
			TunnelServerService: types.NamespacedName{Namespace: "diverge-system", Name: "diverge-server"},
		}
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-42", Namespace: "hello-world"},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{ServiceName: "api", Port: 8080, Tunnel: true},
			},
		}
		err := d.Deploy(context.Background(), env)
		if !stderrors.Is(err, ErrNoTunnelServerEndpoints) {
			t.Fatalf("Expected ErrNoTunnelServerEndpoints, got %v", err)
		}
	})

	t.Run("rejects tunnel combined with endpoint", func(t *testing.T) {
		c := fake.NewClientBuilder().WithInterceptorFuncs(withApplyMock()).Build()
		d := &LocalDeployer{
			Client:              c,
			TunnelServerService: types.NamespacedName{Namespace: "diverge-system", Name: "diverge-server"},
		}
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-42", Namespace: "hello-world"},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "api",
					Port:        8080,
					Tunnel:      true,
					Endpoint:    "100.64.0.1:8080",
				},
			},
		}
		err := d.Deploy(context.Background(), env)
		if !stderrors.Is(err, ErrInvalidEndpoint) {
			t.Fatalf("Expected ErrInvalidEndpoint, got %v", err)
		}
	})
}

func TestLocalDeployer_TunnelMode_HALeaseTargeting(t *testing.T) {
	ready := true
	notReady := false

	haServerSlice := func() *discoveryv1.EndpointSlice {
		return &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "diverge-server-ha",
				Namespace: "diverge-system",
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "diverge-server",
				},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{
				{
					Addresses:  []string{"10.0.0.1"},
					Conditions: discoveryv1.EndpointConditions{Ready: &ready},
					TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: "diverge-server-0"},
				},
				{
					Addresses:  []string{"10.0.0.2"},
					Conditions: discoveryv1.EndpointConditions{Ready: &ready},
					TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: "diverge-server-1"},
				},
				{
					Addresses:  []string{"10.0.0.3"},
					Conditions: discoveryv1.EndpointConditions{Ready: &notReady},
					TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: "diverge-server-2"},
				},
			},
		}
	}

	t.Run("routes exclusively to active lease holder pod and updates on failover", func(t *testing.T) {
		now := metav1.NewMicroTime(time.Now())
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Name:      TunnelLeaseName("pr-42", "api"),
				Namespace: "apps",
				Labels: map[string]string{
					"divergedev.com/tunnel":     "true",
					"divergedev.com/preview-id": "pr-42",
					"divergedev.com/service":    "api",
				},
			},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity:       k8sptr.To("diverge-server-1:tun-111"),
				LeaseDurationSeconds: k8sptr.To(int32(60)),
				RenewTime:            &now,
			},
		}

		c := fake.NewClientBuilder().WithObjects(haServerSlice(), lease).WithInterceptorFuncs(withApplyMock()).Build()
		d := &LocalDeployer{
			Client:              c,
			APIReader:           c,
			TunnelServerService: types.NamespacedName{Namespace: "diverge-system", Name: "diverge-server"},
			TunnelProxyPort:     8081,
		}
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "env-pr-42", Namespace: "apps"},
			Spec: v1alpha1.EnvironmentSpec{
				Routing: v1alpha1.EnvironmentRouting{HeaderValue: "pr-42"},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "api",
					Port:        8080,
					Tunnel:      true,
				},
			},
		}

		if err := d.Deploy(context.Background(), env); err != nil {
			t.Fatalf("Deploy failed: %v", err)
		}

		eps := &discoveryv1.EndpointSlice{}
		if err := c.Get(context.Background(), client.ObjectKey{Name: "env-pr-42-api", Namespace: "apps"}, eps); err != nil {
			t.Fatalf("Get endpointslice failed: %v", err)
		}
		if len(eps.Endpoints) != 1 || eps.Endpoints[0].Addresses[0] != "10.0.0.2" {
			t.Fatalf("Expected exclusive endpoint [10.0.0.2], got %+v", eps.Endpoints)
		}

		// Simulate tunnel reconnecting to diverge-server-0.
		lease.Spec.HolderIdentity = k8sptr.To("diverge-server-0:tun-222")
		if err := c.Update(context.Background(), lease); err != nil {
			t.Fatalf("Update lease failed: %v", err)
		}
		if err := d.Deploy(context.Background(), env); err != nil {
			t.Fatalf("Deploy after failover failed: %v", err)
		}
		if err := c.Get(context.Background(), client.ObjectKey{Name: "env-pr-42-api", Namespace: "apps"}, eps); err != nil {
			t.Fatalf("Get endpointslice after failover failed: %v", err)
		}
		if len(eps.Endpoints) != 1 || eps.Endpoints[0].Addresses[0] != "10.0.0.1" {
			t.Fatalf("Expected exclusive endpoint [10.0.0.1] after failover, got %+v", eps.Endpoints)
		}
	})

	t.Run("matches unnamed tunnel lease using env.Name fallback and created preview namespace", func(t *testing.T) {
		now := metav1.NewMicroTime(time.Now())
		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-99", Namespace: "apps"},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{Namespace: "create"},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					Port:   8080,
					Tunnel: true,
				},
			},
		}
		targetNS := env.PreviewNamespace()
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Name:      TunnelLeaseName("pr-99", ""),
				Namespace: targetNS,
				Labels: map[string]string{
					"divergedev.com/tunnel":     "true",
					"divergedev.com/preview-id": "pr-99",
				},
			},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity:       k8sptr.To("diverge-server-0:tun-unnamed"),
				LeaseDurationSeconds: k8sptr.To(int32(60)),
				RenewTime:            &now,
			},
		}

		c := fake.NewClientBuilder().WithObjects(haServerSlice(), lease).WithInterceptorFuncs(withApplyMock()).Build()
		d := &LocalDeployer{
			Client:              c,
			APIReader:           c,
			TunnelServerService: types.NamespacedName{Namespace: "diverge-system", Name: "diverge-server"},
		}
		if err := d.Deploy(context.Background(), env); err != nil {
			t.Fatalf("Deploy failed: %v", err)
		}

		eps := &discoveryv1.EndpointSlice{}
		if err := c.Get(context.Background(), client.ObjectKey{Name: "pr-99", Namespace: targetNS}, eps); err != nil {
			t.Fatalf("Get endpointslice failed: %v", err)
		}
		if len(eps.Endpoints) != 1 || eps.Endpoints[0].Addresses[0] != "10.0.0.1" {
			t.Fatalf("Expected exclusive endpoint [10.0.0.1], got %+v", eps.Endpoints)
		}
	})

	t.Run("falls back to all ready endpoints when lease is expired, pod not ready, or holder malformed", func(t *testing.T) {
		now := time.Now()
		expiredRenew := metav1.NewMicroTime(now.Add(-120 * time.Second))
		freshRenew := metav1.NewMicroTime(now)

		cases := []struct {
			name  string
			lease *coordinationv1.Lease
		}{
			{
				name: "expired lease",
				lease: &coordinationv1.Lease{
					ObjectMeta: metav1.ObjectMeta{
						Name:      TunnelLeaseName("pr-42", "api"),
						Namespace: "apps",
						Labels: map[string]string{
							"divergedev.com/tunnel":     "true",
							"divergedev.com/preview-id": "pr-42",
							"divergedev.com/service":    "api",
						},
					},
					Spec: coordinationv1.LeaseSpec{
						HolderIdentity:       k8sptr.To("diverge-server-1:tun-expired"),
						LeaseDurationSeconds: k8sptr.To(int32(60)),
						RenewTime:            &expiredRenew,
					},
				},
			},
			{
				name: "holder pod not ready in EndpointSlice",
				lease: &coordinationv1.Lease{
					ObjectMeta: metav1.ObjectMeta{
						Name:      TunnelLeaseName("pr-42", "api"),
						Namespace: "apps",
						Labels: map[string]string{
							"divergedev.com/tunnel":     "true",
							"divergedev.com/preview-id": "pr-42",
							"divergedev.com/service":    "api",
						},
					},
					Spec: coordinationv1.LeaseSpec{
						HolderIdentity:       k8sptr.To("diverge-server-2:tun-notready"),
						LeaseDurationSeconds: k8sptr.To(int32(60)),
						RenewTime:            &freshRenew,
					},
				},
			},
			{
				name: "holder pod absent from EndpointSlice",
				lease: &coordinationv1.Lease{
					ObjectMeta: metav1.ObjectMeta{
						Name:      TunnelLeaseName("pr-42", "api"),
						Namespace: "apps",
						Labels: map[string]string{
							"divergedev.com/tunnel":     "true",
							"divergedev.com/preview-id": "pr-42",
							"divergedev.com/service":    "api",
						},
					},
					Spec: coordinationv1.LeaseSpec{
						HolderIdentity:       k8sptr.To("diverge-server-99:tun-gone"),
						LeaseDurationSeconds: k8sptr.To(int32(60)),
						RenewTime:            &freshRenew,
					},
				},
			},
			{
				name: "malformed holderIdentity without tunnelID",
				lease: &coordinationv1.Lease{
					ObjectMeta: metav1.ObjectMeta{
						Name:      TunnelLeaseName("pr-42", "api"),
						Namespace: "apps",
						Labels: map[string]string{
							"divergedev.com/tunnel":     "true",
							"divergedev.com/preview-id": "pr-42",
							"divergedev.com/service":    "api",
						},
					},
					Spec: coordinationv1.LeaseSpec{
						HolderIdentity:       k8sptr.To("diverge-server-1"),
						LeaseDurationSeconds: k8sptr.To(int32(60)),
						RenewTime:            &freshRenew,
					},
				},
			},
			{
				name: "mismatched tunnel label",
				lease: &coordinationv1.Lease{
					ObjectMeta: metav1.ObjectMeta{
						Name:      TunnelLeaseName("pr-42", "api"),
						Namespace: "apps",
						Labels: map[string]string{
							"divergedev.com/tunnel":     "true",
							"divergedev.com/preview-id": "other-pr",
							"divergedev.com/service":    "api",
						},
					},
					Spec: coordinationv1.LeaseSpec{
						HolderIdentity:       k8sptr.To("diverge-server-1:tun-other"),
						LeaseDurationSeconds: k8sptr.To(int32(60)),
						RenewTime:            &freshRenew,
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c := fake.NewClientBuilder().WithObjects(haServerSlice(), tc.lease).WithInterceptorFuncs(withApplyMock()).Build()
				d := &LocalDeployer{
					Client:              c,
					APIReader:           c,
					TunnelServerService: types.NamespacedName{Namespace: "diverge-system", Name: "diverge-server"},
				}
				env := &v1alpha1.Environment{
					ObjectMeta: metav1.ObjectMeta{Name: "env-pr-42", Namespace: "apps"},
					Spec: v1alpha1.EnvironmentSpec{
						Routing: v1alpha1.EnvironmentRouting{HeaderValue: "pr-42"},
						ServiceConfig: &v1alpha1.ServicePreviewConfig{
							ServiceName: "api",
							Port:        8080,
							Tunnel:      true,
						},
					},
				}
				if err := d.Deploy(context.Background(), env); err != nil {
					t.Fatalf("Deploy failed: %v", err)
				}
				eps := &discoveryv1.EndpointSlice{}
				if err := c.Get(context.Background(), client.ObjectKey{Name: "env-pr-42-api", Namespace: "apps"}, eps); err != nil {
					t.Fatalf("Get endpointslice failed: %v", err)
				}
				if len(eps.Endpoints) != 2 || eps.Endpoints[0].Addresses[0] != "10.0.0.1" || eps.Endpoints[1].Addresses[0] != "10.0.0.2" {
					t.Fatalf("Expected fallback to all ready endpoints [10.0.0.1, 10.0.0.2], got %+v", eps.Endpoints)
				}
			})
		}
	})

	t.Run("TunnelLeaseName avoids collisions and enforces DNS-1123 length", func(t *testing.T) {
		if got := TunnelLeaseName("pr-42", ""); got != "diverge-tunnel-lease-pr-42" {
			t.Fatalf("Unexpected unnamed lease name: %s", got)
		}
		a := TunnelLeaseName("a-b", "c")
		b := TunnelLeaseName("a", "b-c")
		if a == b {
			t.Fatalf("Expected distinct hashed lease names for (a-b, c) and (a, b-c), got %s", a)
		}
		long := TunnelLeaseName("very-long-preview-identifier-exceeding-limit", "very-long-service-name")
		if len(long) > 63 {
			t.Fatalf("Expected lease name <= 63 chars, got %d (%s)", len(long), long)
		}
	})
}

func withApplyMock() interceptor.Funcs {
	return interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() == "application/apply-patch+yaml" {
				clone := obj.DeepCopyObject().(client.Object)
				err := c.Get(ctx, client.ObjectKeyFromObject(obj), clone)
				if err != nil {
					if errors.IsNotFound(err) {
						return c.Create(ctx, obj)
					}
					return err
				}
				obj.SetResourceVersion(clone.GetResourceVersion())
				return c.Update(ctx, obj)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}
}
