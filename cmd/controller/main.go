package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	webhookserver "sigs.k8s.io/controller-runtime/pkg/webhook"

	divergeiov1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/async"
	"github.com/divergedev/diverge/internal/changeset"
	"github.com/divergedev/diverge/internal/controller"
	"github.com/divergedev/diverge/internal/database"
	_ "github.com/divergedev/diverge/internal/database/cnpg"
	_ "github.com/divergedev/diverge/internal/database/cnpgtemplate"
	_ "github.com/divergedev/diverge/internal/database/dorisoverlay"
	_ "github.com/divergedev/diverge/internal/database/neon"
	"github.com/divergedev/diverge/internal/deployer"
	"github.com/divergedev/diverge/internal/events"
	"github.com/divergedev/diverge/internal/finops"
	_ "github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/multicluster"
	"github.com/divergedev/diverge/internal/notifier"
	"github.com/divergedev/diverge/internal/observability"
	"github.com/divergedev/diverge/internal/routing"
	_ "github.com/divergedev/diverge/internal/sandbox"
	divtesting "github.com/divergedev/diverge/internal/testing"
	"github.com/divergedev/diverge/internal/webhook"
	pkgauth "github.com/divergedev/diverge/pkg/auth"
	pkgdb "github.com/divergedev/diverge/pkg/database"
	pkgfeatures "github.com/divergedev/diverge/pkg/features"
	"github.com/divergedev/diverge/pkg/registry"
	pkgsandbox "github.com/divergedev/diverge/pkg/sandbox"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")

	// Set via ldflags: -X main.version=... -X main.commit=... -X main.date=...
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(divergeiov1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// main initializes and starts the Diverge controller manager, webhook handlers, and background reconcilers.
func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var webhookPort int
	var routingProvider string
	var deployProvider string
	var databaseProvider string
	var webhookSecretToken string
	var gitlabAllowedUsersRaw string
	var notifierProvider string
	var defaultNamespace string
	var asyncProvider string
	var featureProvider string
	var enableAgentSandbox bool
	var sandboxProvider string
	var enableGAMMA bool

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "The port the webhook server binds to.")
	flag.StringVar(&routingProvider, "routing-provider", "gateway", "The routing provider to use (gateway, istio, composite, noop, or comma-separated list like 'gateway,istio').")
	flag.StringVar(&deployProvider, "deploy-provider", "noop", "Deployment provider (argocd|argo-rollouts|noop|direct|knative)")
	flag.StringVar(&databaseProvider, "database-provider", "none", "Database provider (schema|cnpg|cnpg-template-db|doris-overlay|neon|snapshot|fresh|none)")
	flag.StringVar(&notifierProvider, "notifier-provider", "noop", "Notification provider (gitlab|github|noop)")
	flag.StringVar(&asyncProvider, "async-provider", "noop", "Async provisioning provider (noop, kafka, temporal, redis, valkey, webhook)")
	flag.StringVar(&featureProvider, "feature-provider", "configmap", "Feature flag provider (configmap, noop)")
	flag.BoolVar(&enableAgentSandbox, "enable-agent-sandbox", true, "Enable AgentTask controller and sandbox management")
	flag.StringVar(&sandboxProvider, "sandbox-provider", "agent-sandbox", "Default sandbox provider (agent-sandbox, noop)")
	flag.BoolVar(&enableGAMMA, "enable-gamma", false, "Enable GAMMA mesh routing for PreviewGroups (requires Istio Ambient or GAMMA-compatible mesh)")
	flag.StringVar(&webhookSecretToken, "webhook-secret-token", "", "The secret token for authenticating webhooks (prefer DIVERGE_WEBHOOK_SECRET env var).")
	flag.StringVar(&gitlabAllowedUsersRaw, "gitlab-allowed-users", "", "Comma-separated list of numeric GitLab user IDs authorized to execute /diverge MR slash commands (or set DIVERGE_GITLAB_ALLOWED_USERS).")
	flag.StringVar(&defaultNamespace, "default-namespace", "default", "Default namespace to create environments in")
	var enablePreviewGroups bool
	flag.BoolVar(&enablePreviewGroups, "enable-previewgroups", true, "Enable the cluster-scoped PreviewGroup reconciler (set false in strictly namespace-scoped RBAC deployments)")
	var enableEnvironments bool
	flag.BoolVar(&enableEnvironments, "enable-environments", true, "Enable the Environment reconciler (set false in AgentTask-only deployments)")
	var tunnelServerServiceRaw string
	var tunnelProxyPort int
	flag.StringVar(&tunnelServerServiceRaw, "tunnel-server-service", "", "Namespace/name of the diverge-server Service used to resolve pod IPs for tunnel-backed local previews (e.g. diverge-system/diverge-server)")
	flag.IntVar(&tunnelProxyPort, "tunnel-proxy-port", 8081, "Target port on diverge-server pods for tunnel-backed local previews")

	var kedaMinReplicas int64
	var kedaMaxReplicas int64
	var kedaCooldown int64
	flag.Int64Var(&kedaMinReplicas, "keda-min-replicas", 0, "Minimum replicas for KEDA scaling")
	flag.Int64Var(&kedaMaxReplicas, "keda-max-replicas", 3, "Maximum replicas for KEDA scaling")
	flag.Int64Var(&kedaCooldown, "keda-cooldown", 300, "Cooldown period in seconds for KEDA scaling")

	var (
		webhookMRModeRaw             string
		webhookRequireLabel          string
		webhookIgnoreDrafts          bool
		webhookIgnoreAuthorsRaw      string
		webhookAllowedMRUsersRaw     string
		webhookIgnoreBranchPrefixes  string
		webhookIgnoreMetadataUpdates bool
		webhookDefaultTTL            time.Duration
		webhookDefaultHibernateAfter time.Duration
		webhookDefaultExternalURL    string
		waitForServicesReady         bool
		defaultEnvTTL                time.Duration
		maxEnvLifetime               time.Duration
		maxEnvTTL                    time.Duration
		defaultHibernateAfter        time.Duration
		deleteAfterHibernated        time.Duration
		failedEnvTTL                 time.Duration
		defaultMaxActiveEnvs         int
		defaultMaxTotalEnvs          int
		defaultQuotaExceedPolicy     string
		unstartedLocalLeaseTTL       time.Duration
		maxPreviewGroups             int
		maxPreviewGroupsPerOwner     int
		maxPreviewGroupServices      int
		scmOrphanSweepInterval       time.Duration
		scmSweepMaxRequests          int
		expiryWarningWindow          time.Duration
		agentTaskDefaultTTLAftFin    int
		agentTaskDefaultMaxActive    int
		agentTaskOptInPreview        bool
		agentTaskAllowEnvMutations   bool
	)
	flag.StringVar(&webhookMRModeRaw, "webhook-mr-mode", "auto", "Webhook MR/PR creation policy (auto|non-draft|opt-in)")
	flag.StringVar(&webhookRequireLabel, "webhook-require-label", "", "Require this label on PR/MR to create previews via webhooks")
	flag.BoolVar(&webhookIgnoreDrafts, "webhook-ignore-drafts", false, "Ignore draft/WIP PR/MR events in webhooks")
	flag.StringVar(&webhookIgnoreAuthorsRaw, "webhook-ignore-authors", "", "Comma-separated PR/MR authors blocked from webhook auto-preview creation")
	flag.StringVar(&webhookAllowedMRUsersRaw, "webhook-allowed-mr-users", "", "Comma-separated PR/MR authors allowed for webhook auto-preview creation")
	flag.StringVar(&webhookIgnoreBranchPrefixes, "webhook-ignore-branch-prefixes", "", "Comma-separated source branch prefixes ignored by webhooks")
	flag.BoolVar(&webhookIgnoreMetadataUpdates, "webhook-ignore-metadata-updates", true, "Ignore GitLab MR update webhooks without code commits (oldrev empty)")
	flag.DurationVar(&webhookDefaultTTL, "webhook-default-ttl", 0, "Default TTL applied to webhook-created Environments/PreviewGroups when unset")
	flag.DurationVar(&webhookDefaultHibernateAfter, "webhook-default-hibernate-after", 0, "Default idle hibernation annotation applied to webhook-created Environments when unset")
	flag.StringVar(&webhookDefaultExternalURL, "webhook-default-external-url", "", "Default spec.routing.externalUrl applied to webhook-created Environments when .diverge.yaml omits routing.externalUrl")
	flag.BoolVar(&waitForServicesReady, "wait-for-services-ready", false, "Wait for deployer.Status to report all services Healthy before marking ServicesReady=True and Phase=Running")

	flag.DurationVar(&defaultEnvTTL, "default-environment-ttl", 0, "Default TTL enforced for Environments and PreviewGroups when spec TTL is unset")
	flag.DurationVar(&maxEnvLifetime, "max-environment-lifetime", 0, "Hard non-renewable maximum lifetime from CreatedAt for Environments and PreviewGroups")
	flag.DurationVar(&maxEnvTTL, "max-environment-ttl", 0, "Maximum Spec.Lifecycle.TTL accepted by Environment and PreviewGroup validating webhooks")
	flag.DurationVar(&defaultHibernateAfter, "default-hibernate-after", 0, "Default idle hibernation duration for Running Environments")
	flag.DurationVar(&deleteAfterHibernated, "delete-after-hibernated", 0, "Delete hibernated Environments after remaining hibernated for this duration")
	flag.DurationVar(&failedEnvTTL, "failed-environment-ttl", 0, "Delete Failed Environments and PreviewGroups after remaining failed for this duration")
	flag.IntVar(&defaultMaxActiveEnvs, "default-max-active-environments", 0, "Default per-namespace max active Environments when namespace annotation is unset")
	flag.IntVar(&defaultMaxTotalEnvs, "default-max-total-environments", 0, "Default per-namespace max total Environments when namespace annotation is unset")
	flag.StringVar(&defaultQuotaExceedPolicy, "default-quota-exceed-policy", "", "Default quota exceed policy (hibernate-oldest|reject) when namespace annotation is unset")
	flag.DurationVar(&unstartedLocalLeaseTTL, "unstarted-local-lease-ttl", 0, "Reap local PreviewGroups whose initial lease was never renewed after this duration")
	flag.IntVar(&maxPreviewGroups, "max-preview-groups", 0, "Cluster-wide maximum number of active PreviewGroups")
	flag.IntVar(&maxPreviewGroupsPerOwner, "max-preview-groups-per-owner", 0, "Maximum number of active PreviewGroups per non-empty spec.owner")
	flag.IntVar(&maxPreviewGroupServices, "max-preview-group-services", 0, "Maximum services allowed per PreviewGroup in validating webhook")
	flag.DurationVar(&scmOrphanSweepInterval, "scm-orphan-sweep-interval", 0, "Interval for leader-elected lifecycle & SCM orphan sweeper (0 disables unless periodic backstop needed)")
	flag.IntVar(&scmSweepMaxRequests, "scm-sweep-max-requests", 30, "Maximum SCM API requests per lifecycle sweep cycle")
	flag.DurationVar(&expiryWarningWindow, "lifecycle-expiry-warning-window", 0, "Post a pre-expiry MR/PR warning comment when an Environment is within this duration of expiry (0 disables)")

	flag.IntVar(&agentTaskDefaultTTLAftFin, "agenttask-default-ttl-after-finished", 0, "Default TTL in seconds after AgentTask finishes when spec.ttlSecondsAfterFinished is unset")
	flag.IntVar(&agentTaskDefaultMaxActive, "agenttask-default-max-active", 0, "Default per-namespace max active AgentTasks when namespace annotation is unset")
	flag.BoolVar(&agentTaskOptInPreview, "agenttask-opt-in-preview", false, "Only create linked preview Environments for AgentTasks with explicit spec.preview.enabled=true")
	flag.BoolVar(&agentTaskAllowEnvMutations, "agenttask-macaroon-allow-env-mutations", true, "Include environment/PreviewGroup mutation tools in default AgentTask macaroon tokens")

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	var tunnelServerSvc types.NamespacedName
	if raw := strings.TrimSpace(tunnelServerServiceRaw); raw != "" {
		ns, name, ok := strings.Cut(raw, "/")
		if !ok || strings.TrimSpace(ns) == "" || strings.TrimSpace(name) == "" || strings.Contains(name, "/") {
			setupLog.Error(fmt.Errorf("--tunnel-server-service must be <namespace>/<name>, got %q", tunnelServerServiceRaw), "invalid flag")
			os.Exit(1)
		}
		tunnelServerSvc = types.NamespacedName{Namespace: strings.TrimSpace(ns), Name: strings.TrimSpace(name)}
	}
	if tunnelProxyPort < 1 || tunnelProxyPort > 65535 {
		setupLog.Error(fmt.Errorf("--tunnel-proxy-port must be between 1 and 65535, got %d", tunnelProxyPort), "invalid flag")
		os.Exit(1)
	}

	if kedaMinReplicas < 0 {
		setupLog.Error(fmt.Errorf("--keda-min-replicas must be >= 0, got %d", kedaMinReplicas), "invalid flag")
		os.Exit(1)
	}
	if kedaMaxReplicas == 0 {
		kedaMaxReplicas = 3 // default
	}
	if kedaMaxReplicas < kedaMinReplicas {
		setupLog.Error(fmt.Errorf("--keda-max-replicas (%d) must be >= --keda-min-replicas (%d)", kedaMaxReplicas, kedaMinReplicas), "invalid flag")
		os.Exit(1)
	}
	if kedaCooldown < 0 {
		setupLog.Error(fmt.Errorf("--keda-cooldown must be >= 0, got %d", kedaCooldown), "invalid flag")
		os.Exit(1)
	}
	webhookMRMode, err := webhook.ParseMRWebhookMode(webhookMRModeRaw)
	if err != nil {
		setupLog.Error(err, "invalid --webhook-mr-mode flag")
		os.Exit(1)
	}

	// Version fallback for go install users
	if version == "dev" {
		if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
			version = bi.Main.Version
		}
	}
	setupLog.Info("starting diverge-controller", "version", version, "commit", commit, "date", date)

	// C2: Read secrets from environment variables (take precedence over flags)
	notifierToken := os.Getenv("DIVERGE_NOTIFIER_TOKEN")
	if envSecret := os.Getenv("DIVERGE_WEBHOOK_SECRET"); envSecret != "" {
		webhookSecretToken = envSecret
	}
	if envAllowed, ok := os.LookupEnv("DIVERGE_GITLAB_ALLOWED_USERS"); ok {
		gitlabAllowedUsersRaw = envAllowed
	}
	gitlabAllowedUsers := parseCSVList(gitlabAllowedUsersRaw)
	webhookPolicy := webhook.WebhookAdmissionPolicy{
		MRMode:                webhookMRMode,
		RequireLabel:          strings.TrimSpace(webhookRequireLabel),
		IgnoreDrafts:          webhookIgnoreDrafts,
		AllowedMRUsers:        parseCSVList(webhookAllowedMRUsersRaw),
		BlockedMRUsers:        parseCSVList(webhookIgnoreAuthorsRaw),
		IgnoreBranchPrefixes:  parseCSVList(webhookIgnoreBranchPrefixes),
		IgnoreMetadataUpdates: webhookIgnoreMetadataUpdates,
	}
	envLifecycleCfg := controller.EnvironmentLifecycleConfig{
		DefaultTTL:                   defaultEnvTTL,
		MaxLifetime:                  maxEnvLifetime,
		DefaultHibernateAfter:        defaultHibernateAfter,
		DeleteAfterHibernated:        deleteAfterHibernated,
		FailedTTL:                    failedEnvTTL,
		DefaultMaxActiveEnvironments: defaultMaxActiveEnvs,
		DefaultMaxTotalEnvironments:  defaultMaxTotalEnvs,
		DefaultQuotaExceedPolicy:     strings.TrimSpace(defaultQuotaExceedPolicy),
	}
	pgLifecycleCfg := controller.PreviewGroupLifecycleConfig{
		DefaultTTL:               defaultEnvTTL,
		MaxLifetime:              maxEnvLifetime,
		UnstartedLocalLeaseTTL:   unstartedLocalLeaseTTL,
		FailedTTL:                failedEnvTTL,
		MaxPreviewGroups:         maxPreviewGroups,
		MaxPreviewGroupsPerOwner: maxPreviewGroupsPerOwner,
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	ctx := ctrl.SetupSignalHandler()

	shutdownTracing, err := observability.Setup(ctx, "diverge-controller")
	if err != nil {
		setupLog.Error(err, "failed to setup tracing")
		os.Exit(1)
	}
	defer func() {
		if err := shutdownTracing(context.Background()); err != nil {
			setupLog.Error(err, "tracing shutdown error")
		}
	}()

	mgrOpts := ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "divergedev.com",
	}
	if webhookPort > 0 {
		mgrOpts.WebhookServer = webhookserver.NewServer(webhookserver.Options{Port: webhookPort})
	}
	var disableCacheFor []client.Object
	if !enablePreviewGroups {
		disableCacheFor = append(disableCacheFor, &divergeiov1alpha1.PreviewGroup{})
	}
	if !enableEnvironments {
		disableCacheFor = append(disableCacheFor, &divergeiov1alpha1.Environment{})
	}
	if len(disableCacheFor) > 0 {
		// Prevent starting unused informers when running scoped/AgentTask-only controller modes.
		mgrOpts.Client = client.Options{
			Cache: &client.CacheOptions{
				DisableFor: disableCacheFor,
			},
		}
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgrOpts)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	deps := registry.Deps{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Config:    mgr.GetConfig(),
		Scheme:    mgr.GetScheme(),
		Logger:    ctrl.Log,
	}
	clusterMgr := multicluster.NewManager(mgr.GetClient(), nil, mgr.GetConfig(), mgr.GetScheme())

	var routerImpl routing.Router
	routerImpl, err = routing.NewRouter(routingProvider, deps)
	if err != nil {
		setupLog.Error(err, "creating router", "provider", routingProvider)
		os.Exit(1)
	}

	// Wrap with metrics
	routerImpl = &routing.InstrumentedRouter{Inner: routerImpl, Mode: routingProvider}

	if databaseProvider == "" {
		databaseProvider = "none"
	}
	dbProviderImpl, err := pkgdb.Providers.Create(databaseProvider, deps)
	if err != nil {
		setupLog.Error(err, "creating database provider", "provider", databaseProvider)
		os.Exit(1)
	}
	if closer, ok := dbProviderImpl.(io.Closer); ok {
		defer func() {
			if closeErr := closer.Close(); closeErr != nil {
				setupLog.Error(closeErr, "closing database provider")
			}
		}()
	}

	// Wrap with metrics
	dbProviderImpl = &database.InstrumentedDatabaseProvider{Inner: dbProviderImpl, Mode: databaseProvider}
	detectorImpl := &changeset.GitChangeDetector{}

	if notifierProvider == "" {
		notifierProvider = "noop"
	}
	notifierImpl, err := notifier.Providers.Create(notifierProvider, deps)
	if err != nil {
		setupLog.Error(err, "creating notifier", "provider", notifierProvider)
		os.Exit(1)
	}

	statusReporterImpl, err := notifier.StatusProviders.Create(notifierProvider, deps)
	if err != nil {
		setupLog.Error(err, "creating status reporter", "provider", notifierProvider)
		os.Exit(1)
	}

	if deployProvider == "" {
		deployProvider = "noop"
	}
	deployerImpl, err := deployer.Providers.Create(deployProvider, deps)
	if err != nil {
		setupLog.Error(err, "creating deployer", "provider", deployProvider)
		os.Exit(1)
	}

	// Wrap with KEDA Deployer (detects CRD automatically)
	if deployProvider != "noop" {
		deployerImpl = &deployer.KEDADeployer{
			Inner:          deployerImpl,
			Client:         mgr.GetClient(),
			ClusterClients: clusterMgr,
			Config: deployer.KEDAConfig{
				MinReplicas: kedaMinReplicas,
				MaxReplicas: kedaMaxReplicas,
				Cooldown:    kedaCooldown,
			},
		}
	}

	// Normalize label for metrics
	if deployProvider == "" {
		deployProvider = "noop"
	}

	localDeployer := &deployer.LocalDeployer{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		TunnelServerService: tunnelServerSvc,
		TunnelProxyPort:     int32(tunnelProxyPort),
	}
	deployerImpl = &deployer.LocalRoutingDeployer{
		Primary: deployerImpl,
		Local:   localDeployer,
	}

	// Wrap with metrics
	deployerImpl = &deployer.InstrumentedDeployer{Inner: deployerImpl, Name: deployProvider}

	testRunnerImpl, err := divtesting.Providers.Create(notifierProvider, deps)
	if err != nil {
		setupLog.Error(err, "creating test runner", "provider", notifierProvider)
		os.Exit(1)
	}

	if asyncProvider == "" {
		asyncProvider = "noop"
	}
	asyncProviderImpl, err := async.Providers.Create(asyncProvider, deps)
	if err != nil {
		setupLog.Error(err, "creating async provisioner", "provider", asyncProvider)
		os.Exit(1)
	}

	if featureProvider == "" {
		featureProvider = "configmap"
	}
	featureProviderImpl, err := pkgfeatures.Providers.Create(featureProvider, deps)
	if err != nil {
		setupLog.Error(err, "creating feature provider", "provider", featureProvider)
		os.Exit(1)
	}

	if enableEnvironments {
		if err = (&controller.EnvironmentReconciler{
			Client:               mgr.GetClient(),
			APIReader:            mgr.GetAPIReader(),
			Scheme:               mgr.GetScheme(),
			Recorder:             events.NewRecorder(mgr.GetEventRecorder("diverge-controller")),
			Router:               routerImpl,
			DatabaseProvider:     dbProviderImpl,
			ChangeDetector:       detectorImpl,
			Notifier:             notifierImpl,
			StatusReporter:       statusReporterImpl,
			Deployer:             deployerImpl,
			TestRunner:           testRunnerImpl,
			AsyncProvisioner:     asyncProviderImpl,
			FeatureProvider:      featureProviderImpl,
			BudgetAlerter:        finops.NewBudgetAlertDispatcher("", nil),
			ClusterClients:       clusterMgr,
			TunnelServerService:  tunnelServerSvc,
			Lifecycle:            envLifecycleCfg,
			WaitForServicesReady: waitForServicesReady,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Environment")
			os.Exit(1)
		}
	} else {
		setupLog.Info("Environment reconciler disabled via --enable-environments=false")
	}

	if enablePreviewGroups {
		pgNotifierImpl, err := notifier.GroupProviders.Create(notifierProvider, deps)
		if err != nil {
			setupLog.Error(err, "creating preview group notifier", "provider", notifierProvider)
			os.Exit(1)
		}

		if err = (&controller.PreviewGroupReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			Recorder:         events.NewRecorder(mgr.GetEventRecorder("diverge-previewgroup")),
			Notifier:         pgNotifierImpl,
			StatusReporter:   statusReporterImpl,
			DatabaseProvider: dbProviderImpl,
			ClusterClients:   clusterMgr,
			EnableGAMMA:      enableGAMMA,
			Lifecycle:        pgLifecycleCfg,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "PreviewGroup")
			os.Exit(1)
		}
	} else {
		setupLog.Info("PreviewGroup reconciler disabled via --enable-previewgroups=false")
	}

	if enableAgentSandbox {
		var macaroonKey []byte
		if rawKey := os.Getenv("DIVERGE_MACAROON_ROOT_KEY"); rawKey != "" {
			if len(rawKey) < pkgauth.MinMacaroonRootKeyLen {
				setupLog.Error(fmt.Errorf("DIVERGE_MACAROON_ROOT_KEY must be at least %d bytes (got %d)", pkgauth.MinMacaroonRootKeyLen, len(rawKey)), "invalid macaroon root key")
				os.Exit(1)
			}
			macaroonKey = []byte(rawKey)
		} else {
			macaroonKey = make([]byte, pkgauth.MinMacaroonRootKeyLen)
			if _, err := rand.Read(macaroonKey); err != nil {
				setupLog.Error(err, "failed to generate macaroon root key")
				os.Exit(1)
			}
			setupLog.Info("generated ephemeral macaroon root key; set DIVERGE_MACAROON_ROOT_KEY for persistent token verification")
		}
		taskNotifier := resolveAgentTaskNotifier(notifierProvider, notifierToken, mgr.GetClient())
		if err = (&controller.AgentTaskReconciler{
			Client:                             mgr.GetClient(),
			Scheme:                             mgr.GetScheme(),
			Recorder:                           events.NewRecorder(mgr.GetEventRecorder("diverge-agenttask")),
			SandboxRegistry:                    pkgsandbox.Providers,
			TokenMinter:                        pkgauth.NewMacaroonProvider(macaroonKey),
			Notifier:                           taskNotifier,
			FeatureGate:                        &controller.StaticFeatureGate{Enabled: true},
			DefaultProvider:                    sandboxProvider,
			DefaultTTLSecondsAfterFinished:     int32(agentTaskDefaultTTLAftFin),
			DefaultMaxActiveTasks:              agentTaskDefaultMaxActive,
			MaxEnvironmentTTL:                  maxEnvTTL,
			OptInPreviewOnly:                   agentTaskOptInPreview,
			DisableDefaultMacaroonEnvMutations: !agentTaskAllowEnvMutations,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "AgentTask")
			os.Exit(1)
		}
	} else {
		setupLog.Info("AgentTask controller is disabled via --enable-agent-sandbox=false")
	}
	// +kubebuilder:scaffold:builder

	if scmOrphanSweepInterval > 0 || expiryWarningWindow > 0 {
		allCheckers := buildSCMChangeChecker(notifierProvider, notifierToken)
		var changeChecker notifier.SCMChangeChecker
		if scmOrphanSweepInterval > 0 {
			changeChecker = allCheckers
		}
		commentPoster, _ := allCheckers.(notifier.SCMCommentPoster)
		sweeper := &controller.LifecycleSweeper{
			Client:                 mgr.GetClient(),
			Recorder:               events.NewRecorder(mgr.GetEventRecorder("diverge-sweeper")),
			ChangeChecker:          changeChecker,
			CommentPoster:          commentPoster,
			Interval:               scmOrphanSweepInterval,
			ExpiryWarningWindow:    expiryWarningWindow,
			EnvLifecycle:           envLifecycleCfg,
			PGLifecycle:            pgLifecycleCfg,
			SCMMaxRequestsPerSweep: scmSweepMaxRequests,
		}
		if err := mgr.Add(sweeper); err != nil {
			setupLog.Error(err, "unable to register lifecycle sweeper")
			os.Exit(1)
		}
	}

	if webhookPort > 0 {
		if enableEnvironments {
			if err = divergeiov1alpha1.SetupEnvironmentWebhookWithOptions(mgr, divergeiov1alpha1.EnvironmentValidationOptions{
				MaxTTL: maxEnvTTL,
			}); err != nil {
				setupLog.Error(err, "unable to create webhook", "webhook", "Environment")
				os.Exit(1)
			}
		}
		if enablePreviewGroups {
			if err = divergeiov1alpha1.SetupPreviewGroupWebhookWithOptions(mgr, divergeiov1alpha1.PreviewGroupValidationOptions{
				MaxTTL:      maxEnvTTL,
				MaxServices: maxPreviewGroupServices,
			}); err != nil {
				setupLog.Error(err, "unable to create webhook", "webhook", "PreviewGroup")
				os.Exit(1)
			}
		}
		if err = divergeiov1alpha1.SetupAgentTaskWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "AgentTask")
			os.Exit(1)
		}

		// Setup webhook server for GitLab events
		webhookConfig := webhook.WebhookConfig{SecretToken: webhookSecretToken}
		skipWithoutConfig := deployer.RequiresServiceConfig(deployProvider)

		var glConfigFetcher webhook.ConfigFetcher
		var glCommenter webhook.CommentPoster
		if notifierProvider == "gitlab" && notifierToken != "" {
			glBaseURL := notifier.ResolveGitLabBaseURL()
			glConfigFetcher = &webhook.GitLabConfigFetcher{
				BaseURL:    glBaseURL,
				Token:      notifierToken,
				HTTPClient: &http.Client{Timeout: 15 * time.Second},
			}
			glCommenter = notifier.NewGitLabNotifier(glBaseURL, notifierToken)
		}
		if len(gitlabAllowedUsers) == 0 {
			setupLog.Info("WARNING: GitLab MR slash commands are disabled because no allowed user IDs are configured; set --gitlab-allowed-users or DIVERGE_GITLAB_ALLOWED_USERS")
		}
		mgr.GetWebhookServer().Register("/gitlab-webhook", &webhook.GitLabWebhookHandler{
			Client:                mgr.GetClient(),
			Config:                webhookConfig,
			ConfigFetcher:         glConfigFetcher,
			Commenter:             glCommenter,
			AllowedUsers:          gitlabAllowedUsers,
			DefaultNS:             defaultNamespace,
			SkipWithoutConfig:     skipWithoutConfig,
			DisablePreviewGroups:  !enablePreviewGroups,
			Policy:                webhookPolicy,
			DefaultTTL:            webhookDefaultTTL,
			DefaultHibernateAfter: webhookDefaultHibernateAfter,
			DefaultExternalURL:    strings.TrimSpace(webhookDefaultExternalURL),
		})

		if enablePreviewGroups && notifierProvider == "gitlab" && notifierToken != "" {
			mgr.GetWebhookServer().Register("/gitlab-previewgroup-webhook", &webhook.GitLabPreviewGroupWebhookHandler{
				Client:        mgr.GetClient(),
				Config:        webhookConfig,
				ConfigFetcher: glConfigFetcher,
				Policy:        webhookPolicy,
				DefaultTTL:    webhookDefaultTTL,
			})
		}

		var ghConfigFetcher webhook.ConfigFetcher
		var ghCommenter webhook.CommentPoster
		if notifierProvider == "github" && notifierToken != "" {
			ghBaseURL := notifier.ResolveGitHubBaseURL()
			ghConfigFetcher = &webhook.GitHubConfigFetcher{
				BaseURL:    ghBaseURL,
				Token:      notifierToken,
				HTTPClient: &http.Client{Timeout: 15 * time.Second},
			}
			ghCommenter = notifier.NewGitHubNotifier(ghBaseURL, notifierToken)
		}
		if skipWithoutConfig && glConfigFetcher == nil && ghConfigFetcher == nil {
			setupLog.Info("WARNING: direct serviceconfig deployer requires .diverge.yaml, but no Git provider token is configured; set --notifier-provider (gitlab|github) and DIVERGE_NOTIFIER_TOKEN so webhooks can fetch .diverge.yaml")
		}
		mgr.GetWebhookServer().Register("/github-webhook", &webhook.GitHubWebhookHandler{
			Client:                mgr.GetClient(),
			Config:                webhookConfig,
			ConfigFetcher:         ghConfigFetcher,
			Commenter:             ghCommenter,
			DefaultNS:             defaultNamespace,
			SkipWithoutConfig:     skipWithoutConfig,
			DisablePreviewGroups:  !enablePreviewGroups,
			Policy:                webhookPolicy,
			DefaultTTL:            webhookDefaultTTL,
			DefaultHibernateAfter: webhookDefaultHibernateAfter,
			DefaultExternalURL:    strings.TrimSpace(webhookDefaultExternalURL),
		})
	} else {
		setupLog.Info("Webhook server disabled via --webhook-port<=0")
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func resolveAgentTaskNotifier(provider, explicitToken string, k8sClient client.Client) controller.TaskNotifier {
	var token, baseURL string
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "github":
		token = firstNonEmpty(explicitToken, os.Getenv("DIVERGE_NOTIFIER_TOKEN"), os.Getenv("GITHUB_TOKEN"))
		baseURL = notifier.ResolveGitHubBaseURL()
	case "gitlab":
		token = firstNonEmpty(explicitToken, os.Getenv("DIVERGE_NOTIFIER_TOKEN"), os.Getenv("DIVERGE_GITLAB_TOKEN"), os.Getenv("GITLAB_TOKEN"))
		baseURL = notifier.ResolveGitLabBaseURL()
	default:
		token = explicitToken
		baseURL = strings.TrimSpace(os.Getenv("DIVERGE_NOTIFIER_BASE_URL"))
	}
	if tn := notifier.NewTaskNotifier(provider, token, baseURL, k8sClient); tn != nil {
		return tn
	}
	return &controller.NoopTaskNotifier{}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parseCSVList(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func buildSCMChangeChecker(provider, explicitToken string) notifier.SCMChangeChecker {
	normalizedProvider := strings.ToLower(strings.TrimSpace(provider))
	checkers := make(map[string]notifier.SCMChangeChecker)
	glToken := firstNonEmpty(
		func() string {
			if normalizedProvider == "gitlab" {
				return explicitToken
			}
			return ""
		}(),
		os.Getenv("DIVERGE_GITLAB_TOKEN"),
		os.Getenv("GITLAB_TOKEN"),
	)
	if glToken == "" && normalizedProvider == "gitlab" {
		glToken = strings.TrimSpace(os.Getenv("DIVERGE_NOTIFIER_TOKEN"))
	}
	if glToken != "" {
		glBaseURL := firstNonEmpty(os.Getenv("GITLAB_API_URL"), os.Getenv("GITLAB_URL"))
		if normalizedProvider == "gitlab" {
			glBaseURL = notifier.ResolveGitLabBaseURL()
		}
		checkers["gitlab"] = notifier.NewGitLabNotifier(glBaseURL, glToken)
	}

	ghToken := firstNonEmpty(
		func() string {
			if normalizedProvider == "github" {
				return explicitToken
			}
			return ""
		}(),
		os.Getenv("GITHUB_TOKEN"),
	)
	if ghToken == "" && normalizedProvider == "github" {
		ghToken = strings.TrimSpace(os.Getenv("DIVERGE_NOTIFIER_TOKEN"))
	}
	if ghToken != "" {
		ghBaseURL := strings.TrimSpace(os.Getenv("GITHUB_API_URL"))
		if normalizedProvider == "github" {
			ghBaseURL = notifier.ResolveGitHubBaseURL()
		}
		checkers["github"] = notifier.NewGitHubNotifier(ghBaseURL, ghToken)
	}

	if len(checkers) == 0 {
		return nil
	}
	return notifier.NewCompositeChangeChecker(checkers)
}
