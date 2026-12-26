package server

import (
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/divergedev/diverge/api/gen/diverge/v1alpha1/divergev1alpha1connect"
	"github.com/divergedev/diverge/internal/multicluster"
	"github.com/divergedev/diverge/internal/server/dashboard"
	"github.com/divergedev/diverge/internal/server/streaming"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
)

// DefaultStreamKeepaliveInterval is the default interval between empty
// keepalive frames sent on long-lived Watch and Log streams to keep reverse
// proxies and load balancers from closing idle connections.
const DefaultStreamKeepaliveInterval = 25 * time.Second

// newKeepaliveTicker returns a channel that ticks every d and a stop function
// that must be deferred. When d <= 0, it returns (nil, func(){}) so select
// cases on the returned channel are disabled without allocating a ticker.
func newKeepaliveTicker(d time.Duration) (<-chan time.Time, func()) {
	if d <= 0 {
		return nil, func() {}
	}
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// ServeMuxConfig holds all dependencies for the ConnectRPC server mux.
type ServeMuxConfig struct {
	Client                  client.Client
	K8sClient               kubernetes.Interface
	ClusterClients          multicluster.Resolver
	InformerMgr             *streaming.InformerManager
	LogStreamer             *streaming.LogStreamer
	StreamLimiter           *StreamLimiter
	Logger                  *slog.Logger
	AuditLogger             *AuditLogger
	Version                 string
	DashboardEnabled        bool
	MacaroonVerifier        *pkgauth.MacaroonProvider
	TokenStore              pkgauth.TokenStore
	TunnelConfig            *TunnelManagerConfig
	AllowedCRDVerbs         CRDVerbPolicy
	MaxEnvironmentTTL       time.Duration
	StreamKeepaliveInterval time.Duration
}

// NewServeMux creates the ConnectRPC service mux with all handlers registered.
// Auth is NOT applied here — it is applied at the net/http middleware layer.
func NewServeMux(cfg ServeMuxConfig) (*http.ServeMux, *TunnelManager) {
	// Default nil dependencies to prevent panics
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.AuditLogger == nil {
		cfg.AuditLogger = NewAuditLogger(cfg.Logger)
	}
	if cfg.StreamLimiter == nil {
		cfg.StreamLimiter = NewStreamLimiter(250, 20) // Sensible defaults for medium teams
	}

	mux := http.NewServeMux()

	otelInterceptor, err := otelconnect.NewInterceptor()
	if err != nil {
		cfg.Logger.Warn("failed to create otel interceptor, continuing without tracing", "error", err)
	}

	interceptorList := []connect.Interceptor{NewMetricsInterceptor()}
	if otelInterceptor != nil {
		interceptorList = append([]connect.Interceptor{otelInterceptor}, interceptorList...)
	}
	interceptors := connect.WithInterceptors(interceptorList...)

	envService := NewEnvironmentService(cfg.Client, cfg.K8sClient, cfg.InformerMgr, cfg.LogStreamer, cfg.StreamLimiter, cfg.Logger, cfg.AuditLogger)
	if es, ok := envService.(*EnvironmentService); ok {
		if cfg.ClusterClients != nil {
			es.clusterClients = cfg.ClusterClients
		}
		es.allowedCRDVerbs = cfg.AllowedCRDVerbs
		es.maxEnvironmentTTL = cfg.MaxEnvironmentTTL
		es.streamKeepaliveInterval = cfg.StreamKeepaliveInterval
	}
	envPath, envHandler := divergev1alpha1connect.NewEnvironmentServiceHandler(envService, interceptors)
	mux.Handle(envPath, envHandler)

	pgService := NewPreviewGroupService(cfg.Client, cfg.K8sClient, cfg.InformerMgr, cfg.StreamLimiter, cfg.Logger, cfg.AuditLogger)
	if pgs, ok := pgService.(*PreviewGroupService); ok {
		pgs.allowedCRDVerbs = cfg.AllowedCRDVerbs
		pgs.streamKeepaliveInterval = cfg.StreamKeepaliveInterval
	}
	pgPath, pgHandler := divergev1alpha1connect.NewPreviewGroupServiceHandler(pgService, interceptors)
	mux.Handle(pgPath, pgHandler)

	clusterService := NewClusterService(cfg.Client, cfg.K8sClient, cfg.Logger, cfg.AuditLogger, cfg.Version)
	clusterPath, clusterHandler := divergev1alpha1connect.NewClusterServiceHandler(clusterService, interceptors)
	mux.Handle(clusterPath, clusterHandler)

	authService := NewAuthService(cfg.K8sClient, cfg.Logger, cfg.AuditLogger)
	authPath, authHandler := divergev1alpha1connect.NewAuthServiceHandler(authService, interceptors)
	mux.Handle(authPath, authHandler)

	var tunnelCfg TunnelManagerConfig
	if cfg.TunnelConfig != nil {
		tunnelCfg = *cfg.TunnelConfig
	}
	if tunnelCfg.CRDClient == nil {
		tunnelCfg.CRDClient = cfg.Client
	}
	if tunnelCfg.K8sClient == nil {
		tunnelCfg.K8sClient = cfg.K8sClient
	}
	if tunnelCfg.Logger == nil {
		tunnelCfg.Logger = cfg.Logger
	}
	if tunnelCfg.AuditLogger == nil {
		tunnelCfg.AuditLogger = cfg.AuditLogger
	}
	if tunnelCfg.StreamLimiter == nil {
		tunnelCfg.StreamLimiter = cfg.StreamLimiter
	}
	if tunnelCfg.InformerMgr == nil {
		tunnelCfg.InformerMgr = cfg.InformerMgr
	}
	tunnelMgr := NewTunnelManagerWithConfig(tunnelCfg)
	tunnelPath, tunnelHandler := divergev1alpha1connect.NewTunnelServiceHandler(tunnelMgr, interceptors)
	mux.Handle(tunnelPath, tunnelHandler)
	// NOTE: Tunnel proxy handler is on a SEPARATE port (8081), not this mux.
	// See NewTunnelProxyServer() for the dedicated proxy listener.

	taskService := NewAgentTaskService(cfg.Client, cfg.K8sClient, cfg.LogStreamer, cfg.StreamLimiter, cfg.Logger, cfg.AuditLogger)
	taskService.allowedCRDVerbs = cfg.AllowedCRDVerbs
	taskService.streamKeepaliveInterval = cfg.StreamKeepaliveInterval
	taskPath, taskHandler := divergev1alpha1connect.NewAgentTaskServiceHandler(taskService, interceptors)
	mux.Handle(taskPath, taskHandler)

	meterHandler := NewLLMMeterHandler(cfg.Client, cfg.MacaroonVerifier, cfg.TokenStore, cfg.Logger)
	meterHandler.allowedCRDVerbs = cfg.AllowedCRDVerbs
	mux.Handle("/api/v1/agenttask/meter", meterHandler)

	verifyReplayHandler := NewVerifyReplayHandler(cfg.Client, cfg.K8sClient, cfg.Logger, cfg.AuditLogger)
	verifyReplayHandler.allowedCRDVerbs = cfg.AllowedCRDVerbs
	mux.HandleFunc("/api/v1/environments/verify", verifyReplayHandler.HandleVerify)
	mux.HandleFunc("/api/v1/environments/replay", verifyReplayHandler.HandleReplay)

	mcpHandler := NewMCPHandler(MCPHandlerConfig{
		Client:          cfg.Client,
		K8sClient:       cfg.K8sClient,
		EnvService:      envService,
		PGService:       pgService,
		TaskService:     taskService,
		EnvHTTPHandler:  envHandler,
		TaskHTTPHandler: taskHandler,
		TunnelMgr:       tunnelMgr,
		Logger:          cfg.Logger,
		AuditLogger:     cfg.AuditLogger,
		AllowedCRDVerbs: cfg.AllowedCRDVerbs,
		Version:         cfg.Version,
	})
	mux.Handle("/mcp", mcpHandler)

	// Serve the embedded web dashboard at root when enabled.
	// Go 1.22+ ServeMux uses most-specific-match routing, so the ConnectRPC
	// service paths (e.g., /diverge.v1alpha1.EnvironmentService/) registered
	// above always take priority over this catch-all "/" handler.
	if cfg.DashboardEnabled {
		cfg.Logger.Info("dashboard enabled, serving web UI at /")
		mux.Handle("/", dashboard.SPAHandler(dashboard.Assets))
	}

	return mux, tunnelMgr
}
