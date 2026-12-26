package main

import (
	"context"
	"encoding/base64"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/cors"
	"golang.org/x/sync/errgroup"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	divergev1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/multicluster"
	"github.com/divergedev/diverge/internal/observability"
	"github.com/divergedev/diverge/internal/server"
	"github.com/divergedev/diverge/internal/server/auth"
	"github.com/divergedev/diverge/internal/server/streaming"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
)

var (
	scheme  = runtime.NewScheme()
	version = "dev" // Overridden via ldflags: -X main.version=...
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(divergev1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		addr               string
		metricsAddr        string
		tlsCertFile        string
		tlsKeyFile         string
		secureCookiesMode  string
		tokenCacheTTL      time.Duration
		maxStreams         int
		maxStreamsPerUser  int
		audiences          string
		corsAllowedOrigins string
		corsMaxAge         int
		shutdownTimeout    time.Duration
		dashboardEnabled   bool
		// OIDC SSO flags
		oidcIssuerURL         string
		oidcClientID          string
		oidcCLIClientID       string
		oidcMobileClientID    string
		oidcMobileRedirectURI string
		oidcUniversalLinkHost string
		oidcClientSecret      string
		oidcRedirectURL       string
		oidcScopes            string
		oidcProviderName      string
		oidcUsernameClaim     string
		oidcGroupsClaim       string
		oidcAllowedGroups     string
		oidcUsernamePrefix    string
		oidcGroupsPrefix      string
		// Session flags
		sessionSecret string
		sessionMaxAge time.Duration
		// Macaroon capability token auth
		macaroonRootKey string
		// Tunnel policy flags
		tunnelNamespaces            string
		defaultTunnelNamespace      string
		tunnelCreateServices        bool
		enableGammaTunnels          bool
		tunnelProxyAuthToken        string
		wakeAuthToken               string
		tunnelProxyAuthResolverOnly bool
		tunnelProxyServiceAddr      string
		tunnelSharedPreviewOwners   string
		resolverPort                int
		allowedCRDVerbs             string
		tunnelLegacyEnvSAR          bool
		disableTokenReview          bool
		maxEnvironmentTTL           time.Duration
		streamKeepaliveInterval     time.Duration
	)

	flag.StringVar(&addr, "addr", ":8443", "Main server listen address")
	flag.StringVar(&metricsAddr, "metrics-addr", ":9090", "Prometheus metrics endpoint address")
	flag.StringVar(&tlsCertFile, "tls-cert-file", "", "TLS certificate file (optional)")
	flag.StringVar(&tlsKeyFile, "tls-key-file", "", "TLS private key file (optional)")
	flag.StringVar(&secureCookiesMode, "secure-cookies", server.SecureCookiesAuto,
		"Set the Secure flag on session cookies: 'auto' (when this server terminates TLS, or the OIDC redirect URL is https), 'true', or 'false'")
	flag.DurationVar(&tokenCacheTTL, "token-cache-ttl", 5*time.Second, "TokenReview cache TTL")
	flag.IntVar(&maxStreams, "max-streams", 250, "Maximum concurrent streams (global)")
	flag.IntVar(&maxStreamsPerUser, "max-streams-per-user", 20, "Maximum concurrent streams per user")
	flag.StringVar(&audiences, "audiences", "diverge-server", "Comma-separated list of valid token audiences")
	// WARNING: Default "*" allows all origins. In production, set this to your
	// specific domain(s) to prevent unauthorized cross-origin access.
	flag.StringVar(&corsAllowedOrigins, "cors-allowed-origins", "*", "Comma-separated list of allowed CORS origins")
	flag.IntVar(&corsMaxAge, "cors-max-age", 86400, "CORS max age in seconds")
	flag.DurationVar(&shutdownTimeout, "shutdown-timeout", 25*time.Second, "Graceful shutdown timeout (should be < K8s terminationGracePeriodSeconds)")
	flag.BoolVar(&dashboardEnabled, "dashboard", true, "Enable the embedded web dashboard at /")
	// OIDC SSO
	flag.StringVar(&oidcIssuerURL, "oidc-issuer-url", "", "OIDC provider issuer URL (empty = SSO disabled)")
	flag.StringVar(&oidcClientID, "oidc-client-id", "", "OIDC client ID")
	flag.StringVar(&oidcCLIClientID, "oidc-cli-client-id", "", "Optional public PKCE client ID for CLI OIDC login (falls back to --oidc-client-id; or DIVERGE_OIDC_CLI_CLIENT_ID)")
	flag.StringVar(&oidcMobileClientID, "oidc-mobile-client-id", "", "Optional public PKCE client ID for mobile OIDC login (advertised via /auth/config; or DIVERGE_OIDC_MOBILE_CLIENT_ID)")
	flag.StringVar(&oidcMobileRedirectURI, "oidc-mobile-redirect-uri", "", "Optional Universal Link / App Link callback URI for mobile OIDC login (advertised via /auth/config as redirectUri; or DIVERGE_OIDC_MOBILE_REDIRECT_URI)")
	flag.StringVar(&oidcUniversalLinkHost, "oidc-universal-link-host", "", "Optional Universal Link / App Link host advertised via /auth/config (defaults to host of --oidc-mobile-redirect-uri; or DIVERGE_OIDC_UNIVERSAL_LINK_HOST)")
	flag.StringVar(&oidcClientSecret, "oidc-client-secret", "", "OIDC client secret (or set DIVERGE_OIDC_CLIENT_SECRET env)")
	flag.StringVar(&oidcRedirectURL, "oidc-redirect-url", "", "OIDC callback URL (e.g. https://diverge.example.com/auth/callback)")
	flag.StringVar(&oidcScopes, "oidc-scopes", "openid,profile,email,groups", "Comma-separated OIDC scopes")
	flag.StringVar(&oidcProviderName, "oidc-provider-name", "SSO", "Display name for the SSO button (e.g. Okta, Google)")
	flag.StringVar(&oidcUsernameClaim, "oidc-username-claim", "preferred_username", "OIDC JWT claim for username")
	flag.StringVar(&oidcGroupsClaim, "oidc-groups-claim", "groups", "OIDC JWT claim for groups")
	flag.StringVar(&oidcAllowedGroups, "oidc-allowed-groups", "", "Comma-separated list of allowed OIDC groups (empty = all)")
	flag.StringVar(&oidcUsernamePrefix, "oidc-username-prefix", auth.DefaultOIDCPrefix, "Prefix applied to OIDC/session usernames before K8s SAR ('-' disables)")
	flag.StringVar(&oidcGroupsPrefix, "oidc-groups-prefix", auth.DefaultOIDCPrefix, "Prefix applied to OIDC/session groups before K8s SAR ('-' disables)")
	// Session
	flag.StringVar(&sessionSecret, "session-secret", "", "HMAC signing key for session JWTs (base64-encoded, or set DIVERGE_SESSION_SECRET env)")
	flag.DurationVar(&sessionMaxAge, "session-max-age", 24*time.Hour, "Session cookie max age")
	flag.StringVar(&macaroonRootKey, "macaroon-root-key", "", "HMAC root key for AgentTask Macaroon capability tokens (or set DIVERGE_MACAROON_ROOT_KEY env)")
	// Tunnel policy
	flag.StringVar(&tunnelNamespaces, "tunnel-namespaces", "", "Optional comma-separated allowlist of namespaces for tunnels (empty = all allowed via SAR)")
	flag.StringVar(&defaultTunnelNamespace, "default-tunnel-namespace", "", "Default namespace when omitted by tunnel clients")
	flag.BoolVar(&tunnelCreateServices, "tunnel-create-services", true, "Create per-tunnel Kubernetes Services/EndpointSlices/Endpoints for v3 tunnels")
	flag.BoolVar(&enableGammaTunnels, "enable-gamma-tunnels", false, "Emit opt-in east-west GAMMA HTTPRoute resources for active tunnels when --tunnel-create-services=false (or DIVERGE_ENABLE_GAMMA_TUNNELS)")
	flag.StringVar(&tunnelProxyAuthToken, "tunnel-proxy-auth-token", "", "Optional shared secret checked via X-Diverge-Proxy-Token on :8081 (or DIVERGE_TUNNEL_PROXY_TOKEN)")
	flag.StringVar(&wakeAuthToken, "wake-auth-token", "", "Optional dedicated shared secret checked via X-Diverge-Proxy-Token on POST /internal/v1/wake/{env} (or DIVERGE_WAKE_AUTH_TOKEN)")
	flag.BoolVar(&tunnelProxyAuthResolverOnly, "tunnel-proxy-auth-resolver-only", false, "Check --tunnel-proxy-auth-token on PreviewResolverService only; allow data-plane tunnel requests on :8081 without it (or DIVERGE_TUNNEL_PROXY_TOKEN_RESOLVER_ONLY)")
	flag.StringVar(&tunnelProxyServiceAddr, "tunnel-proxy-service-addr", "", "Cluster-internal host:port of the tunnel proxy service returned to ConnectRPC callers (or DIVERGE_TUNNEL_PROXY_SERVICE_ADDR)")
	flag.StringVar(&tunnelSharedPreviewOwners, "shared-preview-owners", "", "Comma-separated owner usernames onto whose disjoint multi-service previews other users may attach unforced")
	flag.IntVar(&resolverPort, "resolver-port", 0, "Dedicated port for PreviewResolverService (0 = share :8081 tunnel proxy port; or DIVERGE_RESOLVER_PORT)")
	flag.StringVar(&allowedCRDVerbs, "allowed-crd-verbs", "", "Optional comma-separated allowlist of Kubernetes CRD verbs served via ConnectRPC/HTTP (empty = all; or DIVERGE_ALLOWED_CRD_VERBS)")
	flag.BoolVar(&tunnelLegacyEnvSAR, "tunnel-legacy-env-sar", true, "Fall back to divergedev.com/environments SAR when divergedev.com/tunnels is denied (or DIVERGE_TUNNEL_LEGACY_ENV_SAR)")
	flag.BoolVar(&disableTokenReview, "disable-token-review", false, "Disable Kubernetes TokenReview bearer authentication (requires OIDC or Macaroon auth; or DIVERGE_DISABLE_TOKEN_REVIEW)")
	flag.DurationVar(&maxEnvironmentTTL, "max-environment-ttl", 0, "Maximum cumulative Environment lifetime enforced on ExtendTTL (0 = unlimited; or DIVERGE_MAX_ENVIRONMENT_TTL)")
	flag.DurationVar(&streamKeepaliveInterval, "stream-keepalive-interval", server.DefaultStreamKeepaliveInterval, "Interval between empty keepalive frames on Watch and Log streams (0 disables; or DIVERGE_STREAM_KEEPALIVE_INTERVAL)")
	flag.Parse()

	explicitFlags := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) {
		explicitFlags[f.Name] = true
	})
	if !explicitFlags["oidc-username-prefix"] {
		if v, ok := os.LookupEnv("DIVERGE_OIDC_USERNAME_PREFIX"); ok {
			oidcUsernamePrefix = v
		}
	}
	if !explicitFlags["oidc-groups-prefix"] {
		if v, ok := os.LookupEnv("DIVERGE_OIDC_GROUPS_PREFIX"); ok {
			oidcGroupsPrefix = v
		}
	}
	if !explicitFlags["oidc-cli-client-id"] && oidcCLIClientID == "" {
		oidcCLIClientID = os.Getenv("DIVERGE_OIDC_CLI_CLIENT_ID")
	}
	if !explicitFlags["oidc-mobile-client-id"] && oidcMobileClientID == "" {
		oidcMobileClientID = os.Getenv("DIVERGE_OIDC_MOBILE_CLIENT_ID")
	}
	if !explicitFlags["oidc-mobile-redirect-uri"] && oidcMobileRedirectURI == "" {
		oidcMobileRedirectURI = os.Getenv("DIVERGE_OIDC_MOBILE_REDIRECT_URI")
	}
	if !explicitFlags["oidc-universal-link-host"] && oidcUniversalLinkHost == "" {
		oidcUniversalLinkHost = os.Getenv("DIVERGE_OIDC_UNIVERSAL_LINK_HOST")
	}
	if !explicitFlags["tunnel-namespaces"] && tunnelNamespaces == "" {
		tunnelNamespaces = os.Getenv("DIVERGE_TUNNEL_NAMESPACES")
	}
	if !explicitFlags["default-tunnel-namespace"] && defaultTunnelNamespace == "" {
		defaultTunnelNamespace = os.Getenv("DIVERGE_DEFAULT_TUNNEL_NAMESPACE")
	}
	if !explicitFlags["tunnel-create-services"] {
		if v := strings.TrimSpace(os.Getenv("DIVERGE_TUNNEL_CREATE_SERVICES")); v != "" {
			tunnelCreateServices = !strings.EqualFold(v, "false") && v != "0"
		}
	}
	if !explicitFlags["enable-gamma-tunnels"] {
		if v := strings.TrimSpace(os.Getenv("DIVERGE_ENABLE_GAMMA_TUNNELS")); v != "" {
			enableGammaTunnels = strings.EqualFold(v, "true") || v == "1"
		}
	}
	if !explicitFlags["tunnel-proxy-auth-token"] && tunnelProxyAuthToken == "" {
		tunnelProxyAuthToken = os.Getenv("DIVERGE_TUNNEL_PROXY_TOKEN")
	}
	tunnelProxyAuthToken = strings.TrimSpace(tunnelProxyAuthToken)
	if !explicitFlags["wake-auth-token"] && wakeAuthToken == "" {
		wakeAuthToken = os.Getenv("DIVERGE_WAKE_AUTH_TOKEN")
	}
	wakeAuthToken = strings.TrimSpace(wakeAuthToken)
	if !explicitFlags["tunnel-proxy-auth-resolver-only"] {
		if v := strings.TrimSpace(os.Getenv("DIVERGE_TUNNEL_PROXY_TOKEN_RESOLVER_ONLY")); v != "" {
			tunnelProxyAuthResolverOnly = strings.EqualFold(v, "true") || v == "1"
		}
	}
	if !explicitFlags["tunnel-proxy-service-addr"] && tunnelProxyServiceAddr == "" {
		tunnelProxyServiceAddr = os.Getenv("DIVERGE_TUNNEL_PROXY_SERVICE_ADDR")
	}
	tunnelProxyServiceAddr = strings.TrimSpace(tunnelProxyServiceAddr)
	if !explicitFlags["shared-preview-owners"] && tunnelSharedPreviewOwners == "" {
		tunnelSharedPreviewOwners = os.Getenv("DIVERGE_SHARED_PREVIEW_OWNERS")
	}
	var resolverPortEnvErr error
	if !explicitFlags["resolver-port"] {
		if v := strings.TrimSpace(os.Getenv("DIVERGE_RESOLVER_PORT")); v != "" {
			parsed, parseErr := strconv.Atoi(v)
			if parseErr != nil {
				resolverPortEnvErr = fmt.Errorf("invalid DIVERGE_RESOLVER_PORT %q: %w", v, parseErr)
			} else {
				resolverPort = parsed
			}
		}
	}
	if !explicitFlags["allowed-crd-verbs"] && allowedCRDVerbs == "" {
		allowedCRDVerbs = os.Getenv("DIVERGE_ALLOWED_CRD_VERBS")
	}
	if !explicitFlags["tunnel-legacy-env-sar"] {
		if v := strings.TrimSpace(os.Getenv("DIVERGE_TUNNEL_LEGACY_ENV_SAR")); v != "" {
			tunnelLegacyEnvSAR = !strings.EqualFold(v, "false") && v != "0"
		}
	}
	if !explicitFlags["disable-token-review"] {
		if v := strings.TrimSpace(os.Getenv("DIVERGE_DISABLE_TOKEN_REVIEW")); v != "" {
			disableTokenReview = strings.EqualFold(v, "true") || v == "1"
		}
	}
	var maxEnvTTLEnvErr error
	if !explicitFlags["max-environment-ttl"] {
		if v := strings.TrimSpace(os.Getenv("DIVERGE_MAX_ENVIRONMENT_TTL")); v != "" {
			parsed, parseErr := time.ParseDuration(v)
			if parseErr != nil {
				maxEnvTTLEnvErr = fmt.Errorf("invalid DIVERGE_MAX_ENVIRONMENT_TTL %q: %w", v, parseErr)
			} else {
				maxEnvironmentTTL = parsed
			}
		}
	}
	var streamKeepaliveEnvErr error
	if !explicitFlags["stream-keepalive-interval"] {
		if v := strings.TrimSpace(os.Getenv("DIVERGE_STREAM_KEEPALIVE_INTERVAL")); v != "" {
			parsed, parseErr := time.ParseDuration(v)
			if parseErr != nil {
				streamKeepaliveEnvErr = fmt.Errorf("invalid DIVERGE_STREAM_KEEPALIVE_INTERVAL %q: %w", v, parseErr)
			} else {
				streamKeepaliveInterval = parsed
			}
		}
	}

	// Structured logger
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	// Signal-driven graceful shutdown (moved up for tracing)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	shutdownTracing, err := observability.Setup(ctx, "diverge-server")
	if err != nil {
		logger.Error("failed to setup tracing", "error", err)
		os.Exit(1)
	}

	logger.Info("starting diverge-server",
		"addr", addr,
		"metrics_addr", metricsAddr,
		"resolver_port", resolverPort,
		"token_cache_ttl", tokenCacheTTL,
		"max_streams", maxStreams,
		"max_streams_per_user", maxStreamsPerUser,
		"stream_keepalive_interval", streamKeepaliveInterval,
	)

	if resolverPortEnvErr != nil {
		logger.Error("invalid resolver port", "error", resolverPortEnvErr)
		os.Exit(1)
	}
	if maxEnvTTLEnvErr != nil {
		logger.Error("invalid max environment ttl", "error", maxEnvTTLEnvErr)
		os.Exit(1)
	}
	if maxEnvironmentTTL < 0 {
		logger.Error("invalid max-environment-ttl: must be non-negative", "max_environment_ttl", maxEnvironmentTTL)
		os.Exit(1)
	}
	if streamKeepaliveEnvErr != nil {
		logger.Error("invalid stream keepalive interval", "error", streamKeepaliveEnvErr)
		os.Exit(1)
	}
	if streamKeepaliveInterval < 0 {
		logger.Error("invalid stream-keepalive-interval: must be non-negative", "stream_keepalive_interval", streamKeepaliveInterval)
		os.Exit(1)
	}
	crdVerbPolicy, err := server.ParseAllowedCRDVerbs(allowedCRDVerbs)
	if err != nil {
		logger.Error("invalid allowed-crd-verbs", "error", err)
		os.Exit(1)
	}
	if err := validateResolverPort(resolverPort, addr, metricsAddr); err != nil {
		logger.Error("invalid resolver port", "error", err, "resolver_port", resolverPort)
		os.Exit(1)
	}

	// Validate stream limits
	if maxStreamsPerUser <= 0 || maxStreamsPerUser > maxStreams {
		logger.Error("invalid stream limits: max-streams-per-user must be in (0, max-streams]",
			"max-streams", maxStreams, "max-streams-per-user", maxStreamsPerUser)
		os.Exit(1)
	}

	// Build in-cluster K8s config
	cfg := ctrl.GetConfigOrDie()

	// Create typed clientset (for TokenReview, SubjectAccessReview)
	k8sClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		logger.Error("failed to create kubernetes clientset", "error", err)
		os.Exit(1)
	}

	// Create controller-runtime client (for CRD operations).
	// We intentionally use client.New() (direct, uncached client) instead of
	// a cached client to avoid read-your-writes cache lag. This ensures API
	// clients always read the most up-to-date state immediately after mutations.
	crClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		logger.Error("failed to create controller-runtime client", "error", err)
		os.Exit(1)
	}

	// Initialize streaming components
	broadcasterMetrics := server.GetBroadcasterMetrics()
	informerMgr := streaming.NewInformerManager(logger, broadcasterMetrics)
	informerMgr.StartPolling(ctx, crClient, 2*time.Second)
	logStreamer := streaming.NewLogStreamer(k8sClient)

	// Create stream limiter (per-user + global quotas)
	streamLimiter := server.NewStreamLimiter(maxStreams, maxStreamsPerUser, server.GetStreamLimiterMetrics())
	server.SetStreamLimiterMax(maxStreams)

	// Auth setup
	tokenCache := auth.NewTokenCache(1024, tokenCacheTTL)
	var parsedAudiences []string
	for _, aud := range strings.Split(audiences, ",") {
		if trimmed := strings.TrimSpace(aud); trimmed != "" {
			parsedAudiences = append(parsedAudiences, trimmed)
		}
	}
	tokenReviewProvider := auth.NewTokenReviewProvider(k8sClient, parsedAudiences)

	authMetrics := server.NewAuthMetrics()
	auditLogger := server.NewAuditLogger(logger)

	// Session manager (for OIDC session JWTs)
	var signingKey []byte
	if sessionSecret != "" {
		var err error
		signingKey, err = base64.StdEncoding.DecodeString(sessionSecret)
		if err != nil {
			logger.Error("failed to decode session secret (must be base64)", "error", err)
			os.Exit(1)
		}
	} else if envSecret := os.Getenv("DIVERGE_SESSION_SECRET"); envSecret != "" {
		var err error
		signingKey, err = base64.StdEncoding.DecodeString(envSecret)
		if err != nil {
			logger.Error("failed to decode DIVERGE_SESSION_SECRET (must be base64)", "error", err)
			os.Exit(1)
		}
	}
	// If no key provided, SessionManager will auto-generate (ephemeral)
	sessionMgr, err := auth.NewSessionManager(auth.SessionConfig{
		SigningKey: signingKey,
		MaxAge:     sessionMaxAge,
	})
	if err != nil {
		logger.Error("failed to create session manager", "error", err)
		os.Exit(1)
	}

	// Build composite auth provider
	exemptPrefixes := buildExemptPrefixes(dashboardEnabled, oidcIssuerURL != "")

	// Resolve OIDC client secret from env if not set via flag
	if oidcClientSecret == "" {
		oidcClientSecret = os.Getenv("DIVERGE_OIDC_CLIENT_SECRET")
	}
	if macaroonRootKey == "" {
		macaroonRootKey = os.Getenv("DIVERGE_MACAROON_ROOT_KEY")
	}

	var macaroonProvider *pkgauth.MacaroonProvider
	var tokenStore pkgauth.TokenStore
	var macaroonAuthProvider *auth.MacaroonAuthProvider
	if macaroonRootKey != "" {
		if len(macaroonRootKey) < pkgauth.MinMacaroonRootKeyLen {
			logger.Error("macaroon root key is too short (must be at least 32 bytes)", "length", len(macaroonRootKey))
			os.Exit(1)
		}
		macaroonProvider = pkgauth.NewMacaroonProvider([]byte(macaroonRootKey))
		tokenStore = pkgauth.NewKubernetesSecretTokenStore(crClient, scheme).WithIndexOnly()
		macaroonAuthProvider = auth.NewMacaroonAuthProvider(
			macaroonProvider,
			tokenStore,
		).WithTaskActiveCheck(crClient)
		logger.Info("Macaroon capability token authentication enabled")
	}

	// OIDC SSO setup
	var oidcHandler *server.OIDCHandler
	var oidcProvider *auth.OIDCProvider
	if oidcIssuerURL != "" {
		logger.Info("OIDC SSO enabled", "issuer", oidcIssuerURL, "provider", oidcProviderName)

		var allowedGroups []string
		if oidcAllowedGroups != "" {
			for _, g := range strings.Split(oidcAllowedGroups, ",") {
				if trimmed := strings.TrimSpace(g); trimmed != "" {
					allowedGroups = append(allowedGroups, trimmed)
				}
			}
		}

		scopes := splitCSV(oidcScopes)

		// Create OIDC auth provider for JWT verification
		oidcProvider, err = auth.NewOIDCProvider(context.Background(), auth.OIDCProviderConfig{
			IssuerURL:      oidcIssuerURL,
			ClientID:       oidcClientID,
			CLIClientID:    oidcCLIClientID,
			MobileClientID: oidcMobileClientID,
			UsernameClaim:  oidcUsernameClaim,
			GroupsClaim:    oidcGroupsClaim,
			AllowedGroups:  allowedGroups,
			UsernamePrefix: oidcUsernamePrefix,
			GroupsPrefix:   oidcGroupsPrefix,
		}, sessionMgr, logger)
		if err != nil {
			logger.Error("failed to create OIDC provider", "error", err)
			os.Exit(1)
		}

		// Create OIDC HTTP handler
		cookieResolver := server.CookiePolicyResolver{
			Mode:       secureCookiesMode,
			TLSEnabled: tlsCertFile != "",
			PublicURL:  oidcRedirectURL,
		}
		cookiePolicy, secErr := cookieResolver.Resolve()
		if secErr != nil {
			logger.Error("invalid secure cookie configuration", "err", secErr)
			os.Exit(1)
		}
		if !cookiePolicy.Secure {
			logger.Warn("session cookies will not have the Secure flag",
				"hint", "set --secure-cookies=true when TLS is terminated in front of this server")
		}
		oidcHandler, err = server.NewOIDCHandler(server.OIDCHandlerConfig{
			IssuerURL:         oidcIssuerURL,
			ClientID:          oidcClientID,
			CLIClientID:       oidcCLIClientID,
			MobileClientID:    oidcMobileClientID,
			MobileRedirectURI: oidcMobileRedirectURI,
			UniversalLinkHost: oidcUniversalLinkHost,
			ClientSecret:      oidcClientSecret,
			RedirectURL:       oidcRedirectURL,
			Scopes:            scopes,
			ProviderName:      oidcProviderName,
			SessionManager:    sessionMgr,
			SessionMaxAge:     sessionMaxAge,
			SecureCookies:     cookiePolicy.Secure,
			UsernameClaim:     oidcUsernameClaim,
			GroupsClaim:       oidcGroupsClaim,
			AllowedGroups:     allowedGroups,
			Logger:            logger,
		})
		if err != nil {
			logger.Error("failed to create OIDC handler", "error", err)
			os.Exit(1)
		}
	} else {
		logger.Info("OIDC SSO disabled (no --oidc-issuer-url)")
	}

	authProvider, err := buildAuthProvider(logger, oidcProvider, macaroonAuthProvider, tokenReviewProvider, disableTokenReview)
	if err != nil {
		logger.Error("invalid authentication configuration", "error", err)
		os.Exit(1)
	}

	loginURL := ""
	if oidcIssuerURL != "" {
		loginURL = "/auth/login"
	}

	authMiddleware := auth.NewMiddleware(auth.MiddlewareConfig{
		Provider:    authProvider,
		Cache:       tokenCache,
		Logger:      logger,
		AuditLogger: auditLogger,
		Metrics: &auth.AuthMetrics{
			Latency:     authMetrics.Latency,
			CacheHits:   authMetrics.CacheHits,
			CacheMisses: authMetrics.CacheMisses,
			Attempts:    authMetrics.Attempts,
		},
		ExemptPaths:    []string{"/healthz", "/readyz"},
		ExemptPrefixes: exemptPrefixes,
		// Only meaningful when SSO is configured: a signed-out browser
		// navigation goes to sign-in instead of a bare 401 page. Every
		// session expires, so this is the routine path, not an edge.
		LoginURL: loginURL,
	})

	parsedTunnelNamespaces := splitCSV(tunnelNamespaces)
	parsedSharedOwners := splitCSV(tunnelSharedPreviewOwners)

	// Build the ConnectRPC mux
	mux, tunnelMgr := server.NewServeMux(server.ServeMuxConfig{
		Client:                  crClient,
		K8sClient:               k8sClient,
		ClusterClients:          multicluster.NewManager(crClient, k8sClient, cfg, scheme),
		InformerMgr:             informerMgr,
		LogStreamer:             logStreamer,
		StreamLimiter:           streamLimiter,
		Logger:                  logger,
		AuditLogger:             auditLogger,
		Version:                 version,
		DashboardEnabled:        dashboardEnabled,
		MacaroonVerifier:        macaroonProvider,
		TokenStore:              tokenStore,
		AllowedCRDVerbs:         crdVerbPolicy,
		MaxEnvironmentTTL:       maxEnvironmentTTL,
		StreamKeepaliveInterval: streamKeepaliveInterval,
		TunnelConfig: &server.TunnelManagerConfig{
			AllowedNamespaces:       parsedTunnelNamespaces,
			DefaultNamespace:        defaultTunnelNamespace,
			CreatePerTunnelServices: &tunnelCreateServices,
			EnableGammaTunnels:      enableGammaTunnels,
			TunnelProxyNamespace:    strings.TrimSpace(os.Getenv("POD_NAMESPACE")),
			ProxyAuthToken:          tunnelProxyAuthToken,
			WakeAuthToken:           wakeAuthToken,
			ProxyAuthResolverOnly:   tunnelProxyAuthResolverOnly,
			DedicatedResolverPort:   resolverPort > 0,
			ProxyServiceAddr:        tunnelProxyServiceAddr,
			SharedPreviewOwners:     parsedSharedOwners,
			LegacyEnvSAR:            &tunnelLegacyEnvSAR,
		},
	})

	if tunnelMgr != nil {
		gcNamespaces := resolveGCNamespaces(parsedTunnelNamespaces, defaultTunnelNamespace, os.Getenv("WATCH_NAMESPACE"))
		tunnelMgr.StartGC(ctx, gcNamespaces)
	}

	// Register OIDC auth routes (exempt from auth middleware)
	if oidcHandler != nil {
		oidcHandler.RegisterRoutes(mux)
	}

	// Health check (exempt from auth)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if tunnelMgr != nil && !tunnelMgr.IsReady() {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	// Protocol telemetry (records wire protocol + client SDK after auth)
	telemetryHandler := server.ProtocolTelemetryMiddleware(mux)

	// Wrap with auth middleware (runs before telemetry), allowing unauthenticated
	// GET/HEAD / when dashboard is enabled and OIDC is disabled.
	handler := wrapDashboardAuthHandler(authMiddleware(telemetryHandler), telemetryHandler, dashboardEnabled, loginURL)

	opts := newCORSOptions(corsAllowedOrigins, corsMaxAge)
	corsHandler := cors.New(opts)

	handler = corsHandler.Handler(handler)

	// Main server — do NOT bind signal context to BaseContext
	// as it would cancel in-flight requests immediately on SIGTERM,
	// bypassing graceful shutdown. Let Shutdown() handle draining.
	// NO ReadTimeout, and that is not a relaxation of a security control — it
	// is the difference between the tunnel working and not. ReadTimeout bounds
	// the WHOLE request including the body, and TunnelService/Tunnel is a
	// bidirectional stream whose request body never ends. A 30s ReadTimeout
	// therefore severed every tunnel at exactly 30 seconds — measured,
	// was_connected=30.31s then "deadline_exceeded: i/o timeout" then
	// reconnect, forever — which made previews usable only for sub-30s bursts
	// and left a dead window on every cycle.
	//
	// ReadHeaderTimeout still bounds the headers, so slowloris is still
	// refused; IdleTimeout still reaps idle keep-alive connections. What is
	// removed is only the deadline on a body that is a stream by design. The
	// dashboard's ordinary requests finish well inside IdleTimeout and are
	// unaffected.
	mainSrv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Without TLS there is no ALPN, so net/http alone never negotiates HTTP/2
	// and answers a prior-knowledge HTTP/2 preface with 505 HTTP Version Not
	// Supported. TunnelService/Tunnel is a bidirectional stream, which
	// connect-go refuses over HTTP/1.1 — so a plaintext deployment (the
	// chart's default; it sets no --tls-cert-file) could authenticate a tunnel
	// and then never establish one. Unencrypted HTTP/2 and HTTP/1.1 are served
	// side by side on the same listener, leaving the dashboard's browser
	// traffic untouched. With TLS the standard ALPN path already provides
	// HTTP/2, so the default protocol set is kept.
	//
	// Security note (CWE-319): Plaintext h2c is intended for local dev, port-forwarding,
	// or deployments behind a TLS-terminating reverse proxy / ingress. The client-side
	// tunnelAuthTransport explicitly restricts plaintext bearer token transmission to
	// loopback addresses only.
	if tlsCertFile == "" || tlsKeyFile == "" {
		mainSrv.Protocols = new(http.Protocols)
		mainSrv.Protocols.SetHTTP1(true)
		mainSrv.Protocols.SetUnencryptedHTTP2(true)
	}

	// Metrics server
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.HandlerFor(crmetrics.Registry, promhttp.HandlerOpts{}))
	metricsMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	metricsSrv := &http.Server{
		Addr:              metricsAddr,
		Handler:           metricsMux,
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
	}

	// Start tunnel proxy server on dedicated port (no auth, cluster-internal)
	tunnelProxySrv := server.NewTunnelProxyServer(tunnelMgr, server.TunnelProxyPort, logger)

	var resolverSrv *http.Server
	if resolverPort > 0 {
		resolverSrv = server.NewResolverServer(tunnelMgr, resolverPort, logger)
	}

	// Use errgroup to tie server lifecycles together
	g, gCtx := errgroup.WithContext(ctx)

	// Start main server
	g.Go(func() error {
		var listenErr error
		if tlsCertFile != "" && tlsKeyFile != "" {
			logger.Info("server listening with TLS", "addr", addr)
			listenErr = mainSrv.ListenAndServeTLS(tlsCertFile, tlsKeyFile)
		} else {
			logger.Warn("server listening in plaintext (no TLS); unencrypted HTTP/2 enabled for local/port-forward tunnel compatibility", "addr", addr)
			listenErr = mainSrv.ListenAndServe()
		}
		if listenErr != nil && listenErr != http.ErrServerClosed {
			return fmt.Errorf("server listen failed: %w", listenErr)
		}
		return nil
	})

	// Start metrics server
	g.Go(func() error {
		logger.Info("metrics server listening", "addr", metricsAddr)
		if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("metrics server listen failed: %w", err)
		}
		return nil
	})

	// Start tunnel proxy server
	g.Go(func() error {
		logger.Info("tunnel proxy listening", "port", server.TunnelProxyPort)
		if err := tunnelProxySrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("tunnel proxy listen failed: %w", err)
		}
		return nil
	})

	// Start dedicated PreviewResolverService server if configured
	if resolverSrv != nil {
		g.Go(func() error {
			logger.Info("resolver server listening", "port", resolverPort)
			if err := resolverSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				return fmt.Errorf("resolver server listen failed: %w", err)
			}
			return nil
		})
	}

	// Graceful shutdown goroutine
	g.Go(func() error {
		<-gCtx.Done()
		logger.Info("shutdown signal received, draining connections")

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer shutdownCancel()

		// 1. Close broadcasters and drain tunnels FIRST to unblock watch and tunnel handlers.
		// http.Server.Shutdown() waits for active handlers but does NOT
		// cancel their request contexts. Watch and tunnel handlers block on
		// channels/streams, so we must close and drain them first.
		informerMgr.Close()
		if tunnelMgr != nil {
			tunnelMgr.Shutdown(shutdownCtx)
		}

		// 2. Drain HTTP servers concurrently (sends GOAWAY, waits for handlers)
		var shutdownWg sync.WaitGroup
		servers := []*http.Server{mainSrv, metricsSrv, tunnelProxySrv}
		if resolverSrv != nil {
			servers = append(servers, resolverSrv)
		}
		for _, srv := range servers {
			shutdownWg.Add(1)
			go func(s *http.Server) {
				defer shutdownWg.Done()
				if err := s.Shutdown(shutdownCtx); err != nil {
					logger.Error("server shutdown error", "addr", s.Addr, "error", err)
				}
			}(srv)
		}
		shutdownWg.Wait()

		logger.Info("shutdown complete")
		return nil
	})

	errWait := g.Wait()

	tracingCtx, tracingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer tracingCancel()
	if err := shutdownTracing(tracingCtx); err != nil {
		logger.Error("tracing shutdown error", "error", err)
	}

	if errWait != nil {
		logger.Error("server exited with error", "error", errWait)
		os.Exit(1)
	}
}

func buildExemptPrefixes(dashboardEnabled, oidcEnabled bool) []string {
	prefixes := []string{"/api/v1/agenttask/meter"}
	if dashboardEnabled {
		prefixes = append(prefixes, "/assets/", "/login", "/favicon.ico")
	}
	if oidcEnabled {
		prefixes = append(prefixes, "/auth/")
	}
	return prefixes
}

func wrapDashboardAuthHandler(authedHandler, rawHandler http.Handler, dashboardEnabled bool, loginURL string) http.Handler {
	if !dashboardEnabled || loginURL != "" {
		return authedHandler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/" {
			rawHandler.ServeHTTP(w, r)
			return
		}
		authedHandler.ServeHTTP(w, r)
	})
}

func newCORSOptions(corsAllowedOrigins string, corsMaxAge int) cors.Options {
	rawOrigins := strings.Split(corsAllowedOrigins, ",")
	origins := make([]string, 0, len(rawOrigins))
	for _, o := range rawOrigins {
		trimmed := strings.TrimSpace(o)
		if trimmed != "" {
			origins = append(origins, trimmed)
		}
	}

	opts := cors.Options{
		AllowedMethods:   []string{"GET", "POST"},
		AllowedHeaders:   []string{"Authorization", "Content-Type", "Connect-Protocol-Version", "Connect-Timeout-Ms", "X-Grpc-Web", "X-User-Agent", "Grpc-Timeout"},
		ExposedHeaders:   []string{"Grpc-Status", "Grpc-Message", "Grpc-Status-Details-Bin"},
		AllowCredentials: false, // Disabling AllowCredentials prevents CSRF vulnerability with wildcard origins
		MaxAge:           corsMaxAge,
	}
	if len(origins) == 1 && origins[0] == "*" {
		opts.AllowOriginFunc = func(origin string) bool { return true }
	} else {
		opts.AllowedOrigins = origins
	}
	return opts
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// resolveGCNamespaces computes the namespaces swept by TunnelGC.
// When an explicit allowlist or WATCH_NAMESPACE is configured and defaultNamespace
// is non-empty, defaultNamespace is included so fallback-namespace tunnels are swept.
// When neither is configured, metav1.NamespaceAll ("") is returned so tunnels created
// in any SAR-authorized namespace are garbage-collected.
func resolveGCNamespaces(parsedTunnelNamespaces []string, defaultNamespace, watchNamespace string) []string {
	gcNamespaces := make([]string, 0, len(parsedTunnelNamespaces)+1)
	gcNamespaces = append(gcNamespaces, parsedTunnelNamespaces...)
	if len(gcNamespaces) == 0 {
		if trimmedWatch := strings.TrimSpace(watchNamespace); trimmedWatch != "" {
			gcNamespaces = splitCSV(trimmedWatch)
		}
	}
	if len(gcNamespaces) == 0 {
		return []string{metav1.NamespaceAll}
	}
	if def := strings.TrimSpace(defaultNamespace); def != "" && !slices.Contains(gcNamespaces, def) {
		gcNamespaces = append(gcNamespaces, def)
	}
	return gcNamespaces
}

func validateResolverPort(resolverPort int, addr, metricsAddr string) error {
	if resolverPort == 0 {
		return nil
	}
	if resolverPort < 1 || resolverPort > 65535 {
		return fmt.Errorf("--resolver-port must be 0 or between 1 and 65535, got %d", resolverPort)
	}
	if resolverPort == server.TunnelProxyPort {
		return fmt.Errorf("--resolver-port %d conflicts with tunnel proxy port %d", resolverPort, server.TunnelProxyPort)
	}
	for _, entry := range []struct {
		flag string
		val  string
	}{
		{flag: "--addr", val: addr},
		{flag: "--metrics-addr", val: metricsAddr},
	} {
		_, portStr, err := net.SplitHostPort(strings.TrimSpace(entry.val))
		if err != nil {
			continue
		}
		if p, parseErr := strconv.Atoi(portStr); parseErr == nil && p == resolverPort {
			return fmt.Errorf("--resolver-port %d conflicts with %s (%s)", resolverPort, entry.flag, entry.val)
		}
	}
	return nil
}

func buildAuthProvider(
	logger *slog.Logger,
	oidcProvider *auth.OIDCProvider,
	macaroonAuthProvider *auth.MacaroonAuthProvider,
	tokenReviewProvider auth.AuthProvider,
	disableTokenReview bool,
) (auth.AuthProvider, error) {
	if disableTokenReview && oidcProvider == nil && macaroonAuthProvider == nil {
		return nil, fmt.Errorf("--disable-token-review requires at least OIDC (--oidc-issuer-url) or Macaroon auth to be configured")
	}
	if oidcProvider != nil || macaroonAuthProvider != nil {
		composite := auth.NewCompositeProvider(logger)
		if oidcProvider != nil {
			composite.Add("oidc", oidcProvider)
		}
		if macaroonAuthProvider != nil {
			composite.Add("macaroon", macaroonAuthProvider)
		}
		if !disableTokenReview && tokenReviewProvider != nil {
			composite.Add("tokenreview", tokenReviewProvider)
		}
		return composite, nil
	}
	return tokenReviewProvider, nil
}
