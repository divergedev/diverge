package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pb "github.com/divergedev/diverge/api/gen/diverge/v1alpha1"
	"github.com/divergedev/diverge/api/gen/diverge/v1alpha1/divergev1alpha1connect"
	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/dlp"
	"github.com/divergedev/diverge/internal/previewgroup"
	"github.com/divergedev/diverge/internal/server/auth"
	"github.com/divergedev/diverge/pkg/verification"
)

const (
	// MCPProtocolVersion is the MCP Streamable HTTP protocol version served at /mcp.
	MCPProtocolVersion = "2025-06-18"
	// MCPLabelCreatedVia identifies resources created via the /mcp endpoint.
	MCPLabelCreatedVia = "divergedev.com/created-via"
	// MCPLabelCaller identifies the hashed caller identity that created a resource via /mcp.
	MCPLabelCaller = "divergedev.com/caller"
	// MCPCreatedViaValue is the label value assigned to MCP-created previews.
	MCPCreatedViaValue = "mcp"
	// MCPAnnotationOwner stores the authenticated username that owns a preview resource.
	MCPAnnotationOwner = "divergedev.com/owner"

	// MCPMaxTTL is the hard TTL ceiling enforced for MCP-created and MCP-extended previews.
	MCPMaxTTL = 4 * time.Hour
	// MCPDefaultTTL is used when diverge_create_preview omits ttl.
	MCPDefaultTTL = 2 * time.Hour
	// MCPMaxActivePerCaller caps active non-deleting/non-failed MCP-created previews per caller.
	MCPMaxActivePerCaller = 2
	// MCPMaxLogBytes is the hard output size cap (64 KiB) for diverge_tail_logs.
	MCPMaxLogBytes = 64 * 1024
	// mcpMaxRawLogReadBytes bounds raw bytes buffered before DLP redaction and 64 KiB truncation.
	mcpMaxRawLogReadBytes = MCPMaxLogBytes * 2
	// MCPMaxRequestBytes caps incoming JSON-RPC request payloads on POST /mcp.
	MCPMaxRequestBytes = 1 << 20 // 1 MiB
	// mcpDefaultTailLines is the default line count requested by diverge_tail_logs.
	mcpDefaultTailLines = 200
	// mcpMaxTailLines is the upper bound for tail_lines in diverge_tail_logs.
	mcpMaxTailLines = 1000
)

var allowedVerificationProbes = map[string]bool{
	"hook-retry":     true,
	"http-probe":     true,
	"heisensim":      true,
	"playwright-e2e": true,
}

var forbiddenVerificationArgs = map[string]bool{
	"command":    true,
	"cmd":        true,
	"shell":      true,
	"script":     true,
	"exec":       true,
	"args":       true,
	"url":        true,
	"target_url": true,
	"endpoint":   true,
	"host":       true,
}

// MCPHandlerConfig configures the Streamable HTTP MCP handler at /mcp.
type MCPHandlerConfig struct {
	Client          client.Client
	K8sClient       kubernetes.Interface
	EnvService      divergev1alpha1connect.EnvironmentServiceHandler
	PGService       divergev1alpha1connect.PreviewGroupServiceHandler
	TaskService     divergev1alpha1connect.AgentTaskServiceHandler
	EnvHTTPHandler  http.Handler
	TaskHTTPHandler http.Handler
	TunnelMgr       *TunnelManager
	Logger          *slog.Logger
	AuditLogger     *AuditLogger
	AllowedCRDVerbs CRDVerbPolicy
	Version         string
}

// MCPHandler implements a fail-closed Streamable HTTP JSON-RPC 2.0 MCP endpoint at POST /mcp
// exposing exactly 6 curated tools backed by the in-process ConnectRPC services.
type MCPHandler struct {
	client          client.Client
	k8sClient       kubernetes.Interface
	envSvc          divergev1alpha1connect.EnvironmentServiceHandler
	pgSvc           divergev1alpha1connect.PreviewGroupServiceHandler
	taskSvc         divergev1alpha1connect.AgentTaskServiceHandler
	envClient       divergev1alpha1connect.EnvironmentServiceClient
	taskClient      divergev1alpha1connect.AgentTaskServiceClient
	tunnelMgr       *TunnelManager
	logger          *slog.Logger
	auditLogger     *AuditLogger
	allowedCRDVerbs CRDVerbPolicy
	version         string

	// createMu serializes per-caller active-preview quota checks inside a single server process.
	// Multi-replica deployments must enforce cross-replica quota externally (the shipped chart defaults to 1 replica).
	createMu sync.Mutex

	// probeTargetValidator overrides the operator-allowlist SSRF check in unit tests only.
	probeTargetValidator func(rawURL string) error
}

type mcpMutationPolicyContextKey struct{}

// mcpMutationPolicy carries the object identity, ownership assertion, and TTL ceiling verified
// by MCP into the underlying ConnectRPC service methods so checks happen inside the mutation path.
type mcpMutationPolicy struct {
	expectedUID             types.UID
	expectedResourceVersion string
	expectedOwnerUsername   string
	expectedCallerHash      string
	maxTTLFromAnchor        time.Duration
}

func withMCPMutationPolicy(ctx context.Context, policy mcpMutationPolicy) context.Context {
	return context.WithValue(ctx, mcpMutationPolicyContextKey{}, policy)
}

func mcpMutationPolicyFromContext(ctx context.Context) (mcpMutationPolicy, bool) {
	if ctx == nil {
		return mcpMutationPolicy{}, false
	}
	p, ok := ctx.Value(mcpMutationPolicyContextKey{}).(mcpMutationPolicy)
	return p, ok
}

// NewMCPHandler constructs an MCPHandler wired to the provided in-process services.
func NewMCPHandler(cfg MCPHandlerConfig) *MCPHandler {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	auditLogger := cfg.AuditLogger
	if auditLogger == nil {
		auditLogger = NewAuditLogger(logger)
	}
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = "dev"
	}

	h := &MCPHandler{
		client:          cfg.Client,
		k8sClient:       cfg.K8sClient,
		envSvc:          cfg.EnvService,
		pgSvc:           cfg.PGService,
		taskSvc:         cfg.TaskService,
		tunnelMgr:       cfg.TunnelMgr,
		logger:          logger,
		auditLogger:     auditLogger,
		allowedCRDVerbs: cfg.AllowedCRDVerbs,
		version:         version,
	}

	localMux := http.NewServeMux()
	hasEnvRoute := false
	hasTaskRoute := false
	if cfg.EnvHTTPHandler != nil {
		localMux.Handle("/"+divergev1alpha1connect.EnvironmentServiceName+"/", cfg.EnvHTTPHandler)
		hasEnvRoute = true
	} else if cfg.EnvService != nil {
		p, handler := divergev1alpha1connect.NewEnvironmentServiceHandler(cfg.EnvService)
		localMux.Handle(p, handler)
		hasEnvRoute = true
	}
	if cfg.TaskHTTPHandler != nil {
		localMux.Handle("/"+divergev1alpha1connect.AgentTaskServiceName+"/", cfg.TaskHTTPHandler)
		hasTaskRoute = true
	} else if cfg.TaskService != nil {
		p, handler := divergev1alpha1connect.NewAgentTaskServiceHandler(cfg.TaskService)
		localMux.Handle(p, handler)
		hasTaskRoute = true
	}

	inProcHTTP := &http.Client{
		Transport: &inProcessRoundTripper{handler: localMux},
	}
	const inProcBaseURL = "http://in-process.local"
	if hasEnvRoute {
		h.envClient = divergev1alpha1connect.NewEnvironmentServiceClient(inProcHTTP, inProcBaseURL)
	}
	if hasTaskRoute {
		h.taskClient = divergev1alpha1connect.NewAgentTaskServiceClient(inProcHTTP, inProcBaseURL)
	}
	return h
}

// mcpCallerHash returns a stable 16-hex-character SHA-256 prefix for caller label tagging.
func mcpCallerHash(username string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(username)))
	return hex.EncodeToString(sum[:])[:16]
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

type mcpToolResult struct {
	Content []mcpTextContent `json:"content"`
	IsError bool             `json:"isError,omitempty"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (h *MCPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Fail-closed principal enforcement even if invoked without outer auth middleware.
	user, ok := auth.UserInfoFromContext(r.Context())
	if !ok || user == nil || strings.TrimSpace(user.Username) == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !user.ExpiresAt.IsZero() && !user.ExpiresAt.After(time.Now()) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	mediaType, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaErr != nil || mediaType != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "content type must be application/json")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, MCPMaxRequestBytes+1))
	if err != nil {
		writeJSONRPCError(w, nil, -32700, "failed to read request body")
		return
	}
	if len(body) > MCPMaxRequestBytes {
		writeJSONRPCError(w, nil, -32600, "request payload exceeds 1 MiB limit")
		return
	}

	var req jsonRPCRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONRPCError(w, nil, -32700, "parse error")
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		writeJSONRPCError(w, normalizeRPCID(req.ID), -32600, "invalid request")
		return
	}

	// Streamable HTTP notifications return 202 Accepted with an empty body.
	if req.Method == "notifications/initialized" || (len(req.ID) == 0 && strings.HasPrefix(req.Method, "notifications/")) {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	id := normalizeRPCID(req.ID)
	switch req.Method {
	case "initialize":
		writeJSONRPCResult(w, id, map[string]any{
			"protocolVersion": MCPProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{
					"listChanged": false,
				},
			},
			"serverInfo": map[string]any{
				"name":    "diverge-mcp",
				"version": h.version,
			},
		})
	case "tools/list":
		writeJSONRPCResult(w, id, map[string]any{
			"tools": curatedMCPTools(),
		})
	case "tools/call":
		h.handleToolCall(r.Context(), w, id, user, req.Params)
	case "ping":
		writeJSONRPCResult(w, id, map[string]any{})
	default:
		writeJSONRPCError(w, id, -32601, fmt.Sprintf("method not found: %s", req.Method))
	}
}

func curatedMCPTools() []mcpToolDefinition {
	return []mcpToolDefinition{
		{
			Name:        "diverge_create_preview",
			Description: "Create an ephemeral preview Environment or PreviewGroup with a hard <= 4h TTL ceiling, max 2 active MCP-created previews per caller, and caller provenance labels.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind":          map[string]any{"type": "string", "enum": []string{"environment", "preview_group"}, "default": "environment"},
					"name":          map[string]any{"type": "string", "description": "DNS-1123 preview resource name."},
					"namespace":     map[string]any{"type": "string", "default": "default", "description": "Target Kubernetes namespace."},
					"ttl":           map[string]any{"type": "string", "default": "2h", "description": "Preview TTL duration (must be > 0 and <= 4h)."},
					"environment":   map[string]any{"type": "object", "description": "Optional Environment resource fields."},
					"preview_group": map[string]any{"type": "object", "description": "Optional PreviewGroup resource fields."},
				},
				"required": []string{"name"},
			},
			Annotations: map[string]any{
				"title":           "Create Preview",
				"readOnlyHint":    false,
				"destructiveHint": false,
				"idempotentHint":  false,
			},
		},
		{
			Name:        "diverge_get_preview_status",
			Description: "Inspect status for an Environment (including hook jobs) or a PreviewGroup.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind":      map[string]any{"type": "string", "enum": []string{"environment", "preview_group"}, "default": "environment"},
					"name":      map[string]any{"type": "string", "description": "Preview resource name."},
					"namespace": map[string]any{"type": "string", "default": "default", "description": "Kubernetes namespace."},
				},
				"required": []string{"name"},
			},
			Annotations: map[string]any{
				"title":           "Get Preview Status",
				"readOnlyHint":    true,
				"destructiveHint": false,
				"idempotentHint":  true,
			},
		},
		{
			Name:        "diverge_tail_logs",
			Description: "Fetch a bounded (<= 64 KiB), DLP-redacted log snapshot from an Environment or AgentTask.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind":         map[string]any{"type": "string", "enum": []string{"environment", "task"}, "default": "environment"},
					"name":         map[string]any{"type": "string", "description": "Environment or AgentTask name."},
					"namespace":    map[string]any{"type": "string", "default": "default", "description": "Kubernetes namespace."},
					"service_name": map[string]any{"type": "string", "description": "Optional service name filter for environment logs."},
					"hook_type":    map[string]any{"type": "string", "description": "Optional hook type filter (migration or postdeploy)."},
					"container":    map[string]any{"type": "string", "description": "Optional container name."},
					"tail_lines":   map[string]any{"type": "integer", "minimum": 1, "maximum": mcpMaxTailLines, "default": mcpDefaultTailLines},
				},
				"required": []string{"name"},
			},
			Annotations: map[string]any{
				"title":           "Tail Logs",
				"readOnlyHint":    true,
				"destructiveHint": false,
				"idempotentHint":  true,
			},
		},
		{
			Name:        "diverge_run_verification",
			Description: "Trigger an allowlisted verification probe (hook-retry, http-probe, heisensim, or playwright-e2e). Arbitrary shell execution and arbitrary target URLs are forbidden.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"probe_type":       map[string]any{"type": "string", "enum": []string{"hook-retry", "http-probe", "heisensim", "playwright-e2e"}},
					"name":             map[string]any{"type": "string", "description": "Environment name."},
					"namespace":        map[string]any{"type": "string", "default": "default", "description": "Kubernetes namespace."},
					"hook_type":        map[string]any{"type": "string", "enum": []string{"migration", "postdeploy"}, "description": "Required when probe_type is hook-retry."},
					"path":             map[string]any{"type": "string", "default": "/", "description": "Relative HTTP path starting with / when probe_type is http-probe."},
					"requests":         map[string]any{"type": "integer", "default": 1, "minimum": 1, "maximum": verification.MaxHTTPProbeRequests, "description": "Bounded request count for http-probe."},
					"heisensim_config": map[string]any{"type": "string", "description": "TOML heisensim SLO config required when probe_type is heisensim."},
					"metrics": map[string]any{
						"type":        "object",
						"description": "Observed metrics for heisensim evaluation when samples is omitted.",
						"properties": map[string]any{
							"availability_pct":   map[string]any{"type": "number"},
							"p99_ms":             map[string]any{"type": "integer"},
							"consecutive_errors": map[string]any{"type": "integer"},
						},
					},
					"samples": map[string]any{
						"type":        "array",
						"description": "Observed probe samples for heisensim evaluation.",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"success":     map[string]any{"type": "boolean"},
								"status_code": map[string]any{"type": "integer"},
								"latency_ms":  map[string]any{"type": "integer"},
								"error":       map[string]any{"type": "string"},
							},
						},
					},
				},
				"required": []string{"probe_type", "name"},
			},
			Annotations: map[string]any{
				"title":           "Run Verification Probe",
				"readOnlyHint":    false,
				"destructiveHint": false,
				"idempotentHint":  false,
			},
		},
		{
			Name:        "diverge_list_tunnels",
			Description: "List active tunnels visible to the caller, including lease, idle, conflict, and entryUrl metadata.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"namespace":  map[string]any{"type": "string", "description": "Optional namespace filter."},
					"preview_id": map[string]any{"type": "string", "description": "Optional preview ID filter."},
					"service":    map[string]any{"type": "string", "description": "Optional service name filter."},
				},
			},
			Annotations: map[string]any{
				"title":           "List Tunnels",
				"readOnlyHint":    true,
				"destructiveHint": false,
				"idempotentHint":  true,
			},
		},
		{
			Name:        "diverge_extend_or_delete_preview",
			Description: "Extend TTL (environment only, capped at <= 4h from creation anchor) or delete a caller-owned Environment or PreviewGroup. Cross-owner mutations are rejected.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":    map[string]any{"type": "string", "enum": []string{"extend", "delete"}},
					"kind":      map[string]any{"type": "string", "enum": []string{"environment", "preview_group"}, "default": "environment", "description": "Resource kind. Note: action=extend is supported for environment only."},
					"name":      map[string]any{"type": "string", "description": "Preview resource name."},
					"namespace": map[string]any{"type": "string", "default": "default", "description": "Kubernetes namespace."},
					"extend_by": map[string]any{"type": "string", "description": "Duration to extend TTL (required for action=extend, environment only; resulting TTL from creation anchor must be <= 4h)."},
				},
				"required": []string{"action", "name"},
			},
			Annotations: map[string]any{
				"title":           "Extend or Delete Preview",
				"readOnlyHint":    false,
				"destructiveHint": true,
				"idempotentHint":  false,
			},
		},
	}
}

func (h *MCPHandler) handleToolCall(ctx context.Context, w http.ResponseWriter, id json.RawMessage, user *auth.UserInfo, rawParams json.RawMessage) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		writeJSONRPCError(w, id, -32602, "invalid tools/call params")
		return
	}
	args := params.Arguments
	if len(bytes.TrimSpace(args)) == 0 || bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
		args = []byte("{}")
	}

	var result mcpToolResult
	switch params.Name {
	case "diverge_create_preview":
		result = h.toolCreatePreview(ctx, user, args)
	case "diverge_get_preview_status":
		result = h.toolGetPreviewStatus(ctx, args)
	case "diverge_tail_logs":
		result = h.toolTailLogs(ctx, args)
	case "diverge_run_verification":
		result = h.toolRunVerification(ctx, args)
	case "diverge_list_tunnels":
		result = h.toolListTunnels(ctx, args)
	case "diverge_extend_or_delete_preview":
		result = h.toolExtendOrDeletePreview(ctx, user, args)
	default:
		writeJSONRPCError(w, id, -32602, fmt.Sprintf("unknown tool: %s", params.Name))
		return
	}

	writeJSONRPCResult(w, id, result)
}

func (h *MCPHandler) toolCreatePreview(ctx context.Context, user *auth.UserInfo, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		Kind         string          `json:"kind"`
		Name         string          `json:"name"`
		Namespace    string          `json:"namespace"`
		TTL          string          `json:"ttl"`
		Environment  json.RawMessage `json:"environment"`
		PreviewGroup json.RawMessage `json:"preview_group"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpErrorJSON("invalid_arguments", fmt.Sprintf("invalid arguments: %v", err))
	}

	kind := normalizePreviewKind(args.Kind)
	if kind == "" {
		return mcpErrorJSON("invalid_kind", "kind must be environment or preview_group")
	}
	name := strings.TrimSpace(args.Name)
	if err := ValidateDNS1123Label(name, "name"); err != nil {
		return mcpErrorJSON("invalid_name", err.Error())
	}
	namespace := strings.TrimSpace(args.Namespace)
	if namespace == "" {
		namespace = "default"
	}
	if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
		return mcpErrorJSON("invalid_namespace", err.Error())
	}

	ttl, err := parseBoundedMCPTTL(args.TTL, true)
	if err != nil {
		return mcpErrorJSON("invalid_ttl", err.Error())
	}

	callerHash := mcpCallerHash(user.Username)
	resource := "environments"
	if kind == "preview_group" {
		resource = "previewgroups"
	}

	// Enforce RBAC before counting existing previews so unauthorized callers learn nothing.
	if err := EnforceCRDVerb(ctx, h.auditLogger, h.allowedCRDVerbs, "create", namespace, resource); err != nil {
		return mcpErrorJSON("permission_denied", err.Error())
	}
	if err := AuthorizeAction(ctx, h.k8sClient, h.auditLogger, "create", namespace, resource); err != nil {
		return mcpErrorJSON("permission_denied", err.Error())
	}

	if kind == "environment" {
		if h.envSvc == nil {
			return mcpErrorJSON("unavailable", "environment service is not configured")
		}
		var env pb.Environment
		if len(bytes.TrimSpace(args.Environment)) > 0 && !bytes.Equal(bytes.TrimSpace(args.Environment), []byte("null")) {
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(args.Environment, &env); err != nil {
				return mcpErrorJSON("invalid_environment", fmt.Sprintf("invalid environment payload: %v", err))
			}
		}
		if env.Spec != nil && env.Spec.Lifecycle != nil && env.Spec.Lifecycle.Ttl != nil {
			specTTL := env.Spec.Lifecycle.Ttl.AsDuration()
			if specTTL <= 0 || specTTL > MCPMaxTTL {
				return mcpErrorJSON("invalid_ttl", fmt.Sprintf("environment.spec.lifecycle.ttl must be > 0 and <= %s", MCPMaxTTL))
			}
			if strings.TrimSpace(args.TTL) == "" {
				ttl = specTTL
			}
		}
		env.Name = name
		env.Namespace = namespace
		if env.Spec == nil {
			env.Spec = &pb.EnvironmentSpec{}
		}
		if env.Spec.Lifecycle == nil {
			env.Spec.Lifecycle = &pb.EnvironmentLifecycle{}
		}
		env.Spec.Lifecycle.Ttl = durationpb.New(ttl)
		if env.Labels == nil {
			env.Labels = make(map[string]string)
		}
		env.Labels[MCPLabelCreatedVia] = MCPCreatedViaValue
		env.Labels[MCPLabelCaller] = callerHash
		if env.Annotations == nil {
			env.Annotations = make(map[string]string)
		}
		if _, hasRenewed := env.Annotations[previewgroup.AnnotationTTLRenewedAt]; hasRenewed {
			return mcpErrorJSON("invalid_annotation", fmt.Sprintf("caller-supplied annotation %q is not allowed on MCP-created previews", previewgroup.AnnotationTTLRenewedAt))
		}
		env.Annotations[MCPAnnotationOwner] = user.Username

		h.createMu.Lock()
		defer h.createMu.Unlock()

		activeCount, err := h.countActiveMCPPreviews(ctx, callerHash)
		if err != nil {
			return mcpErrorJSON("quota_check_failed", err.Error())
		}
		if activeCount >= MCPMaxActivePerCaller {
			return mcpErrorJSON("quota_exceeded", fmt.Sprintf("caller already has %d active MCP-created previews (max %d)", activeCount, MCPMaxActivePerCaller))
		}

		resp, err := h.envSvc.CreateEnvironment(ctx, connect.NewRequest(&pb.CreateEnvironmentRequest{
			Namespace:   namespace,
			Environment: &env,
		}))
		if err != nil {
			return mcpErrorJSON("create_failed", err.Error())
		}
		return mcpProtoResultJSON(map[string]any{
			"kind":       kind,
			"name":       name,
			"namespace":  namespace,
			"ttl":        ttl.String(),
			"createdVia": MCPCreatedViaValue,
			"caller":     callerHash,
		}, "environment", resp.Msg.GetEnvironment())
	}

	if h.pgSvc == nil {
		return mcpErrorJSON("unavailable", "preview group service is not configured")
	}
	var pg pb.PreviewGroup
	if len(bytes.TrimSpace(args.PreviewGroup)) > 0 && !bytes.Equal(bytes.TrimSpace(args.PreviewGroup), []byte("null")) {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(args.PreviewGroup, &pg); err != nil {
			return mcpErrorJSON("invalid_preview_group", fmt.Sprintf("invalid preview_group payload: %v", err))
		}
	}
	if pg.Spec != nil && pg.Spec.Lifecycle != nil && pg.Spec.Lifecycle.Ttl != nil {
		specTTL := pg.Spec.Lifecycle.Ttl.AsDuration()
		if specTTL <= 0 || specTTL > MCPMaxTTL {
			return mcpErrorJSON("invalid_ttl", fmt.Sprintf("preview_group.spec.lifecycle.ttl must be > 0 and <= %s", MCPMaxTTL))
		}
		if strings.TrimSpace(args.TTL) == "" {
			ttl = specTTL
		}
	}
	pg.Name = name
	pg.Namespace = namespace
	if pg.Spec == nil {
		pg.Spec = &pb.PreviewGroupSpec{}
	}
	if pg.Spec.Lifecycle == nil {
		pg.Spec.Lifecycle = &pb.PreviewGroupLifecycle{}
	}
	pg.Spec.Lifecycle.Ttl = durationpb.New(ttl)
	if pg.Labels == nil {
		pg.Labels = make(map[string]string)
	}
	pg.Labels[MCPLabelCreatedVia] = MCPCreatedViaValue
	pg.Labels[MCPLabelCaller] = callerHash
	if pg.Annotations == nil {
		pg.Annotations = make(map[string]string)
	}
	if _, hasRenewed := pg.Annotations[previewgroup.AnnotationTTLRenewedAt]; hasRenewed {
		return mcpErrorJSON("invalid_annotation", fmt.Sprintf("caller-supplied annotation %q is not allowed on MCP-created previews", previewgroup.AnnotationTTLRenewedAt))
	}
	pg.Spec.Owner = user.Username
	pg.Annotations[MCPAnnotationOwner] = user.Username

	h.createMu.Lock()
	defer h.createMu.Unlock()

	activeCount, err := h.countActiveMCPPreviews(ctx, callerHash)
	if err != nil {
		return mcpErrorJSON("quota_check_failed", err.Error())
	}
	if activeCount >= MCPMaxActivePerCaller {
		return mcpErrorJSON("quota_exceeded", fmt.Sprintf("caller already has %d active MCP-created previews (max %d)", activeCount, MCPMaxActivePerCaller))
	}

	resp, err := h.pgSvc.CreatePreviewGroup(ctx, connect.NewRequest(&pb.CreatePreviewGroupRequest{
		Namespace:    namespace,
		PreviewGroup: &pg,
	}))
	if err != nil {
		return mcpErrorJSON("create_failed", err.Error())
	}
	return mcpProtoResultJSON(map[string]any{
		"kind":       kind,
		"name":       name,
		"namespace":  namespace,
		"ttl":        ttl.String(),
		"createdVia": MCPCreatedViaValue,
		"caller":     callerHash,
	}, "previewGroup", resp.Msg.GetPreviewGroup())
}

func (h *MCPHandler) countActiveMCPPreviews(ctx context.Context, callerHash string) (int, error) {
	if h.client == nil {
		return 0, errors.New("cluster client not configured")
	}
	selector := labels.SelectorFromSet(labels.Set{
		MCPLabelCreatedVia: MCPCreatedViaValue,
		MCPLabelCaller:     callerHash,
	})
	count := 0

	var envList v1alpha1.EnvironmentList
	if err := h.client.List(ctx, &envList, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return 0, fmt.Errorf("failed to list active MCP environments: %w", err)
	}
	for i := range envList.Items {
		env := &envList.Items[i]
		if env.DeletionTimestamp != nil || strings.EqualFold(string(env.Status.Phase), "Failed") {
			continue
		}
		count++
	}

	var pgList v1alpha1.PreviewGroupList
	if err := h.client.List(ctx, &pgList, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return 0, fmt.Errorf("failed to list active MCP preview groups: %w", err)
	}
	for i := range pgList.Items {
		pg := &pgList.Items[i]
		if pg.DeletionTimestamp != nil || strings.EqualFold(string(pg.Status.Phase), "Failed") {
			continue
		}
		count++
	}
	return count, nil
}

func (h *MCPHandler) toolGetPreviewStatus(ctx context.Context, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpErrorJSON("invalid_arguments", fmt.Sprintf("invalid arguments: %v", err))
	}
	kind := normalizePreviewKind(args.Kind)
	if kind == "" {
		return mcpErrorJSON("invalid_kind", "kind must be environment or preview_group")
	}
	name := strings.TrimSpace(args.Name)
	namespace := strings.TrimSpace(args.Namespace)
	if namespace == "" {
		namespace = "default"
	}

	if kind == "environment" {
		if h.envSvc == nil {
			return mcpErrorJSON("unavailable", "environment service is not configured")
		}
		envResp, err := h.envSvc.GetEnvironment(ctx, connect.NewRequest(&pb.GetEnvironmentRequest{
			Name:      name,
			Namespace: namespace,
		}))
		if err != nil {
			return mcpErrorJSON("get_failed", err.Error())
		}
		out := map[string]any{
			"kind":      kind,
			"name":      name,
			"namespace": namespace,
		}
		if hookResp, hookErr := h.envSvc.ListHookJobs(ctx, connect.NewRequest(&pb.ListHookJobsRequest{
			EnvironmentName: name,
			Namespace:       namespace,
		})); hookErr == nil {
			rawJobs := make([]json.RawMessage, 0, len(hookResp.Msg.GetJobs()))
			for _, job := range hookResp.Msg.GetJobs() {
				b, mErr := (protojson.MarshalOptions{}).Marshal(job)
				if mErr == nil {
					rawJobs = append(rawJobs, json.RawMessage(b))
				}
			}
			out["hookJobs"] = rawJobs
		} else {
			out["hookJobsError"] = hookErr.Error()
		}
		return mcpProtoResultJSON(out, "environment", envResp.Msg.GetEnvironment())
	}

	if h.pgSvc == nil {
		return mcpErrorJSON("unavailable", "preview group service is not configured")
	}
	pgResp, err := h.pgSvc.GetPreviewGroup(ctx, connect.NewRequest(&pb.GetPreviewGroupRequest{
		Name:      name,
		Namespace: namespace,
	}))
	if err != nil {
		return mcpErrorJSON("get_failed", err.Error())
	}
	return mcpProtoResultJSON(map[string]any{
		"kind":      kind,
		"name":      name,
		"namespace": namespace,
	}, "previewGroup", pgResp.Msg.GetPreviewGroup())
}

func (h *MCPHandler) toolTailLogs(ctx context.Context, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		Kind        string `json:"kind"`
		Name        string `json:"name"`
		Namespace   string `json:"namespace"`
		ServiceName string `json:"service_name"`
		HookType    string `json:"hook_type"`
		Container   string `json:"container"`
		TailLines   int64  `json:"tail_lines"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpErrorJSON("invalid_arguments", fmt.Sprintf("invalid arguments: %v", err))
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	if kind == "" {
		kind = "environment"
	}
	if kind != "environment" && kind != "task" {
		return mcpErrorJSON("invalid_kind", "kind must be environment or task")
	}
	name := strings.TrimSpace(args.Name)
	if err := ValidateDNS1123Label(name, "name"); err != nil {
		return mcpErrorJSON("invalid_name", err.Error())
	}
	namespace := strings.TrimSpace(args.Namespace)
	if namespace == "" {
		namespace = "default"
	}
	if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
		return mcpErrorJSON("invalid_namespace", err.Error())
	}
	tailLines := args.TailLines
	if tailLines <= 0 {
		tailLines = mcpDefaultTailLines
	}
	if tailLines > mcpMaxTailLines {
		tailLines = mcpMaxTailLines
	}

	streamCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var buf bytes.Buffer
	truncated := false
	appendBounded := func(chunk string) bool {
		remaining := mcpMaxRawLogReadBytes - buf.Len()
		if remaining <= 0 {
			truncated = true
			return false
		}
		if len(chunk) > remaining {
			buf.WriteString(chunk[:remaining])
			truncated = true
			return false
		}
		buf.WriteString(chunk)
		return true
	}

	if kind == "environment" {
		if h.envClient == nil {
			return mcpErrorJSON("unavailable", "environment log streaming is not configured")
		}
		stream, err := h.envClient.StreamLogs(streamCtx, connect.NewRequest(&pb.StreamLogsRequest{
			EnvironmentName: name,
			Namespace:       namespace,
			ServiceName:     strings.TrimSpace(args.ServiceName),
			HookType:        strings.TrimSpace(args.HookType),
			Container:       strings.TrimSpace(args.Container),
			Follow:          false,
			TailLines:       tailLines,
			Timestamps:      true,
		}))
		if err != nil {
			return mcpErrorJSON("stream_failed", err.Error())
		}
		defer func() {
			_ = stream.Close()
		}()

		for stream.Receive() {
			msg := stream.Msg()
			if msg == nil || msg.Content == "" {
				continue
			}
			line := msg.Content
			if msg.PodName != "" {
				line = fmt.Sprintf("[%s] %s", msg.PodName, line)
			}
			if !strings.HasSuffix(line, "\n") {
				line += "\n"
			}
			if !appendBounded(line) {
				cancel()
				break
			}
		}
		if err := stream.Err(); err != nil && !truncated && !errors.Is(err, context.Canceled) {
			return mcpErrorJSON("stream_failed", err.Error())
		}
	} else {
		if h.taskClient == nil {
			return mcpErrorJSON("unavailable", "agent task log streaming is not configured")
		}
		stream, err := h.taskClient.StreamTaskLogs(streamCtx, connect.NewRequest(&pb.StreamTaskLogsRequest{
			Name:      name,
			Namespace: namespace,
			Follow:    false,
			TailLines: tailLines,
		}))
		if err != nil {
			return mcpErrorJSON("stream_failed", err.Error())
		}
		defer func() {
			_ = stream.Close()
		}()

		for stream.Receive() {
			msg := stream.Msg()
			if msg == nil || len(msg.Chunk) == 0 {
				continue
			}
			if !appendBounded(string(msg.Chunk)) {
				cancel()
				break
			}
		}
		if err := stream.Err(); err != nil && !truncated && !errors.Is(err, context.Canceled) {
			return mcpErrorJSON("stream_failed", err.Error())
		}
	}

	raw := buf.String()
	redactedText := dlp.RedactText(raw)
	wasRedacted := redactedText != raw
	if len(redactedText) > MCPMaxLogBytes {
		redactedText = truncateUTF8Bytes(redactedText, MCPMaxLogBytes)
		truncated = true
	}

	return mcpSuccessJSON(map[string]any{
		"kind":      kind,
		"name":      name,
		"namespace": namespace,
		"logs":      redactedText,
		"bytes":     len(redactedText),
		"truncated": truncated,
		"redacted":  wasRedacted,
	})
}

func (h *MCPHandler) toolRunVerification(ctx context.Context, rawArgs json.RawMessage) mcpToolResult {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawArgs, &rawMap); err != nil {
		return mcpErrorJSON("invalid_arguments", fmt.Sprintf("invalid arguments: %v", err))
	}
	for k := range rawMap {
		if forbiddenVerificationArgs[strings.ToLower(strings.TrimSpace(k))] {
			return mcpErrorJSON("disallowed_argument", fmt.Sprintf("argument %q is forbidden; arbitrary shell/command execution is not allowed", k))
		}
	}

	var args struct {
		ProbeType       string `json:"probe_type"`
		Name            string `json:"name"`
		Namespace       string `json:"namespace"`
		HookType        string `json:"hook_type"`
		Path            string `json:"path"`
		Requests        int    `json:"requests"`
		HeisensimConfig string `json:"heisensim_config"`
		Metrics         *struct {
			AvailabilityPct   *float64 `json:"availability_pct"`
			P99Ms             *int64   `json:"p99_ms"`
			ConsecutiveErrors *int     `json:"consecutive_errors"`
		} `json:"metrics"`
		Samples []struct {
			Success    *bool  `json:"success"`
			StatusCode int    `json:"status_code"`
			LatencyMs  *int64 `json:"latency_ms"`
			Error      string `json:"error"`
		} `json:"samples"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpErrorJSON("invalid_arguments", fmt.Sprintf("invalid arguments: %v", err))
	}

	probeType := strings.ToLower(strings.TrimSpace(args.ProbeType))
	if !allowedVerificationProbes[probeType] {
		return mcpSuccessOrErrorJSON(true, map[string]any{
			"error":             "disallowed_probe_type",
			"probeType":         probeType,
			"allowedProbeTypes": []string{"hook-retry", "http-probe", "heisensim", "playwright-e2e"},
			"message":           fmt.Sprintf("probe_type %q is not allowlisted", probeType),
		})
	}

	name := strings.TrimSpace(args.Name)
	if err := ValidateDNS1123Label(name, "name"); err != nil {
		return mcpErrorJSON("invalid_name", err.Error())
	}
	namespace := strings.TrimSpace(args.Namespace)
	if namespace == "" {
		namespace = "default"
	}
	if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
		return mcpErrorJSON("invalid_namespace", err.Error())
	}

	switch probeType {
	case "playwright-e2e":
		return mcpSuccessOrErrorJSON(true, map[string]any{
			"error":     "probe_runner_unimplemented",
			"probeType": probeType,
			"name":      name,
			"namespace": namespace,
			"status":    "unimplemented",
			"message":   fmt.Sprintf("probe runner %q is allowlisted but not yet enabled on this server", probeType),
		})
	case "http-probe":
		return h.runMCPHTTPProbe(ctx, name, namespace, args.Path, args.Requests)
	case "heisensim":
		var samples []verification.ProbeSample
		for i, s := range args.Samples {
			if s.Success == nil {
				return mcpErrorJSON("invalid_samples", fmt.Sprintf("samples[%d].success is required", i))
			}
			if s.LatencyMs == nil {
				return mcpErrorJSON("invalid_samples", fmt.Sprintf("samples[%d].latency_ms is required", i))
			}
			samples = append(samples, verification.ProbeSample{
				Success:    *s.Success,
				StatusCode: s.StatusCode,
				LatencyMs:  *s.LatencyMs,
				Error:      s.Error,
			})
		}
		var obs *mcpHeisensimMetrics
		if args.Metrics != nil {
			if args.Metrics.AvailabilityPct == nil || args.Metrics.P99Ms == nil || args.Metrics.ConsecutiveErrors == nil {
				return mcpErrorJSON("invalid_metrics", "metrics requires availability_pct, p99_ms, and consecutive_errors")
			}
			obs = &mcpHeisensimMetrics{
				AvailabilityPct:   *args.Metrics.AvailabilityPct,
				P99Ms:             *args.Metrics.P99Ms,
				ConsecutiveErrors: *args.Metrics.ConsecutiveErrors,
			}
		}
		return h.runMCPHeisensimProbe(ctx, name, namespace, args.HeisensimConfig, samples, obs)
	}

	if h.envSvc == nil {
		return mcpErrorJSON("unavailable", "environment service is not configured")
	}
	hookType := strings.ToLower(strings.TrimSpace(args.HookType))
	if hookType != "migration" && hookType != "postdeploy" {
		return mcpErrorJSON("invalid_hook_type", "hook_type must be migration or postdeploy for hook-retry")
	}

	resp, err := h.envSvc.RetryHook(ctx, connect.NewRequest(&pb.RetryHookRequest{
		EnvironmentName: name,
		Namespace:       namespace,
		HookType:        hookType,
	}))
	if err != nil {
		return mcpErrorJSON("probe_failed", err.Error())
	}
	return mcpProtoResultJSON(map[string]any{
		"probeType": probeType,
		"name":      name,
		"namespace": namespace,
		"hookType":  hookType,
		"status":    "triggered",
	}, "job", resp.Msg.GetJob())
}

func (h *MCPHandler) runMCPHTTPProbe(ctx context.Context, name, namespace, rawPath string, requests int) mcpToolResult {
	if err := EnforceCRDVerb(ctx, h.auditLogger, h.allowedCRDVerbs, "get", namespace, "environments"); err != nil {
		return mcpErrorJSON("permission_denied", err.Error())
	}
	if h.envSvc == nil {
		return mcpErrorJSON("unavailable", "environment service is not configured")
	}
	probePath, err := validateMCPProbePath(rawPath)
	if err != nil {
		return mcpErrorJSON("invalid_path", err.Error())
	}

	envResp, err := h.envSvc.GetEnvironment(ctx, connect.NewRequest(&pb.GetEnvironmentRequest{
		Name:      name,
		Namespace: namespace,
	}))
	if err != nil {
		return mcpErrorJSON("not_found", err.Error())
	}
	envObj := envResp.Msg.GetEnvironment()
	baseRaw := strings.TrimSpace(envObj.GetStatus().GetUrl())
	if baseRaw == "" {
		return mcpErrorJSON("preview_url_unavailable", fmt.Sprintf("environment %s/%s does not have a ready preview URL", namespace, name))
	}
	baseURL, err := url.Parse(baseRaw)
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" || baseURL.User != nil {
		return mcpErrorJSON("invalid_preview_url", "environment preview URL must be a valid http(s) URL without userinfo")
	}

	// Preserve query parameters on status.url while applying the validated relative probe path.
	target := *baseURL
	target.Path = probePath
	target.Fragment = ""
	targetURL := target.String()

	// Enforce destination policy independently of Environment.Status.URL (operator allowlist only).
	if h.probeTargetValidator != nil {
		if err := h.probeTargetValidator(targetURL); err != nil {
			return mcpErrorJSON("disallowed_target", err.Error())
		}
	} else {
		operatorHosts := collectAllowedEnvHosts(nil)
		if err := validateServerTargetHost(targetURL, operatorHosts); err != nil {
			return mcpErrorJSON("disallowed_target", err.Error())
		}
	}

	// Bind header-routed previews so probes never silently verify the baseline workload.
	var probeHeaders map[string]string
	routing := envObj.GetSpec().GetRouting()
	if strings.EqualFold(strings.TrimSpace(routing.GetMode()), "header") {
		hk := strings.TrimSpace(routing.GetHeaderKey())
		hv := strings.TrimSpace(routing.GetHeaderValue())
		if hk == "" || hv == "" {
			return mcpErrorJSON("preview_routing_unresolvable", fmt.Sprintf("header-routed environment %s/%s is missing routing header key or value", namespace, name))
		}
		probeHeaders = map[string]string{hk: hv}
	}

	proof, err := verification.RunHTTPProbe(ctx, verification.HTTPProbeConfig{
		URL:      targetURL,
		Headers:  probeHeaders,
		Requests: requests,
	})
	if err != nil {
		return mcpErrorJSON("probe_failed", err.Error())
	}
	return mcpSuccessOrErrorJSON(false, map[string]any{
		"probeType":         string(proof.ProbeKind),
		"name":              name,
		"namespace":         namespace,
		"passed":            proof.Passed,
		"totalRequests":     proof.TotalRequests,
		"successCount":      proof.SuccessCount,
		"failureCount":      proof.FailureCount,
		"availabilityPct":   proof.AvailabilityPct,
		"p99Ms":             proof.P99Ms,
		"consecutiveErrors": proof.ConsecutiveErrors,
		"failureSummary":    proof.FailureSummary,
	})
}

type mcpHeisensimMetrics struct {
	AvailabilityPct   float64
	P99Ms             int64
	ConsecutiveErrors int
}

func (h *MCPHandler) runMCPHeisensimProbe(ctx context.Context, name, namespace, rawConfig string, samples []verification.ProbeSample, obs *mcpHeisensimMetrics) mcpToolResult {
	if err := EnforceCRDVerb(ctx, h.auditLogger, h.allowedCRDVerbs, "get", namespace, "environments"); err != nil {
		return mcpErrorJSON("permission_denied", err.Error())
	}
	// Enforce the same namespace/token RBAC boundary as http-probe via GetEnvironment.
	if h.envSvc == nil {
		return mcpErrorJSON("unavailable", "environment service is not configured")
	}
	if _, err := h.envSvc.GetEnvironment(ctx, connect.NewRequest(&pb.GetEnvironmentRequest{
		Name:      name,
		Namespace: namespace,
	})); err != nil {
		return mcpErrorJSON("not_found", err.Error())
	}
	if strings.TrimSpace(rawConfig) == "" {
		return mcpErrorJSON("invalid_config", "heisensim_config is required for heisensim probes")
	}
	slo, err := verification.ParseHeisensimConfig([]byte(rawConfig))
	if err != nil {
		return mcpErrorJSON("invalid_config", err.Error())
	}

	if len(samples) == 0 && obs != nil {
		if obs.AvailabilityPct < 0 || obs.AvailabilityPct > 100 || obs.P99Ms < 0 || obs.ConsecutiveErrors < 0 {
			return mcpErrorJSON("invalid_metrics", "metrics must have availability_pct in [0,100], p99_ms >= 0, and consecutive_errors >= 0")
		}
		proof := verification.VerificationProof{
			ProbeKind:         verification.ProbeKindHeisensim,
			ConfigSHA256:      slo.ConfigSHA256,
			AvailabilityPct:   obs.AvailabilityPct,
			P99Ms:             obs.P99Ms,
			ConsecutiveErrors: obs.ConsecutiveErrors,
		}
		var reasons []string
		if slo.MinAvailabilityPct > 0 && obs.AvailabilityPct < slo.MinAvailabilityPct {
			reasons = append(reasons, fmt.Sprintf("availability %.2f%% below minimum %.2f%%", obs.AvailabilityPct, slo.MinAvailabilityPct))
		}
		if slo.MaxP99Ms > 0 && obs.P99Ms > slo.MaxP99Ms {
			reasons = append(reasons, fmt.Sprintf("p99 latency %dms exceeds maximum %dms", obs.P99Ms, slo.MaxP99Ms))
		}
		if obs.ConsecutiveErrors > slo.MaxConsecutiveErrors {
			reasons = append(reasons, fmt.Sprintf("consecutive errors %d exceeds maximum %d", obs.ConsecutiveErrors, slo.MaxConsecutiveErrors))
		}
		if len(reasons) == 0 {
			proof.Passed = true
		} else {
			summary := dlp.RedactText(strings.Join(reasons, "; "))
			if len(summary) > verification.MaxFailureSummaryBytes {
				cut := verification.MaxFailureSummaryBytes
				for cut > 0 && !utf8.RuneStart(summary[cut]) {
					cut--
				}
				summary = summary[:cut]
			}
			proof.FailureSummary = summary
		}
		return mcpSuccessOrErrorJSON(false, map[string]any{
			"probeType":         string(proof.ProbeKind),
			"name":              name,
			"namespace":         namespace,
			"passed":            proof.Passed,
			"configSha256":      proof.ConfigSHA256,
			"availabilityPct":   proof.AvailabilityPct,
			"p99Ms":             proof.P99Ms,
			"consecutiveErrors": proof.ConsecutiveErrors,
			"failureSummary":    proof.FailureSummary,
		})
	}

	proof := verification.EvaluateHeisensimSLO(slo, samples)
	return mcpSuccessOrErrorJSON(false, map[string]any{
		"probeType":         string(proof.ProbeKind),
		"name":              name,
		"namespace":         namespace,
		"passed":            proof.Passed,
		"configSha256":      proof.ConfigSHA256,
		"totalRequests":     proof.TotalRequests,
		"successCount":      proof.SuccessCount,
		"failureCount":      proof.FailureCount,
		"availabilityPct":   proof.AvailabilityPct,
		"p99Ms":             proof.P99Ms,
		"consecutiveErrors": proof.ConsecutiveErrors,
		"failureSummary":    proof.FailureSummary,
	})
}

func validateMCPProbePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "/", nil
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "", fmt.Errorf("path must start with a single '/'")
	}
	if strings.ContainsAny(p, "?#%") || strings.Contains(p, "://") || strings.Contains(p, "@") || strings.Contains(p, "..") || strings.Contains(p, "\\") {
		return "", fmt.Errorf("path must not contain query, fragment, percent-escape, scheme, userinfo, backslashes, or traversal segments")
	}
	if strings.IndexFunc(p, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) != -1 {
		return "", fmt.Errorf("path must not contain whitespace or control characters")
	}
	return p, nil
}

func (h *MCPHandler) toolListTunnels(ctx context.Context, rawArgs json.RawMessage) mcpToolResult {
	if h.tunnelMgr == nil {
		return mcpErrorJSON("unavailable", "tunnel manager is not configured")
	}
	var args struct {
		Namespace string `json:"namespace"`
		PreviewID string `json:"preview_id"`
		Service   string `json:"service"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpErrorJSON("invalid_arguments", fmt.Sprintf("invalid arguments: %v", err))
	}

	resp, err := h.tunnelMgr.ListTunnels(ctx, connect.NewRequest(&pb.ListTunnelsRequest{
		Namespace: strings.TrimSpace(args.Namespace),
		PreviewId: strings.TrimSpace(args.PreviewID),
		Service:   strings.TrimSpace(args.Service),
	}))
	if err != nil {
		return mcpErrorJSON("list_tunnels_failed", err.Error())
	}

	tunnels := resp.Msg.GetTunnels()
	counts := make(map[string]int, len(tunnels))
	for _, t := range tunnels {
		key := t.GetNamespace() + "/" + t.GetPreviewId() + "/" + t.GetService()
		counts[key]++
	}

	type tunnelEntry struct {
		TunnelID        string            `json:"tunnelId"`
		Namespace       string            `json:"namespace"`
		PreviewID       string            `json:"previewId"`
		Service         string            `json:"service"`
		Port            int32             `json:"port"`
		Owner           string            `json:"owner"`
		HolderPod       string            `json:"holderPod,omitempty"`
		LeaseExpiresAt  string            `json:"leaseExpiresAt,omitempty"`
		StartedAt       string            `json:"startedAt,omitempty"`
		LastHeartbeatAt string            `json:"lastHeartbeatAt,omitempty"`
		IdleSeconds     int64             `json:"idleSeconds"`
		Conflict        bool              `json:"conflict"`
		EntryURL        string            `json:"entryUrl,omitempty"`
		Metadata        map[string]string `json:"metadata,omitempty"`
	}

	entries := make([]tunnelEntry, 0, len(tunnels))
	for _, t := range tunnels {
		key := t.GetNamespace() + "/" + t.GetPreviewId() + "/" + t.GetService()
		entry := tunnelEntry{
			TunnelID:    t.GetTunnelId(),
			Namespace:   t.GetNamespace(),
			PreviewID:   t.GetPreviewId(),
			Service:     t.GetService(),
			Port:        t.GetPort(),
			Owner:       t.GetOwner(),
			HolderPod:   t.GetHolderPod(),
			IdleSeconds: t.GetIdleSeconds(),
			Conflict:    counts[key] > 1,
			EntryURL:    t.GetEntryUrl(),
			Metadata:    t.GetMetadata(),
		}
		if t.GetExpiresAt() != nil {
			entry.LeaseExpiresAt = t.GetExpiresAt().AsTime().UTC().Format(time.RFC3339)
		}
		if t.GetStartedAt() != nil {
			entry.StartedAt = t.GetStartedAt().AsTime().UTC().Format(time.RFC3339)
		}
		if t.GetLastHeartbeatAt() != nil {
			entry.LastHeartbeatAt = t.GetLastHeartbeatAt().AsTime().UTC().Format(time.RFC3339)
		}
		entries = append(entries, entry)
	}

	return mcpSuccessJSON(map[string]any{
		"tunnels": entries,
		"count":   len(entries),
	})
}

func (h *MCPHandler) toolExtendOrDeletePreview(ctx context.Context, user *auth.UserInfo, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		Action    string `json:"action"`
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		ExtendBy  string `json:"extend_by"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpErrorJSON("invalid_arguments", fmt.Sprintf("invalid arguments: %v", err))
	}

	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action != "extend" && action != "delete" {
		return mcpErrorJSON("invalid_action", "action must be extend or delete")
	}
	kind := normalizePreviewKind(args.Kind)
	if kind == "" {
		return mcpErrorJSON("invalid_kind", "kind must be environment or preview_group")
	}
	name := strings.TrimSpace(args.Name)
	if err := ValidateDNS1123Label(name, "name"); err != nil {
		return mcpErrorJSON("invalid_name", err.Error())
	}
	namespace := strings.TrimSpace(args.Namespace)
	if namespace == "" {
		namespace = "default"
	}
	if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
		return mcpErrorJSON("invalid_namespace", err.Error())
	}

	if action == "extend" && kind == "preview_group" {
		return mcpErrorJSON("unsupported_action", "extend is only supported for environment resources")
	}

	var extendBy time.Duration
	if action == "extend" {
		d, err := parseBoundedMCPTTL(args.ExtendBy, false)
		if err != nil {
			return mcpErrorJSON("invalid_extend_by", err.Error())
		}
		extendBy = d
	}

	verb := "delete"
	if action == "extend" {
		verb = "update"
	}
	resource := "environments"
	if kind == "preview_group" {
		resource = "previewgroups"
	}

	if err := EnforceCRDVerb(ctx, h.auditLogger, h.allowedCRDVerbs, verb, namespace, resource); err != nil {
		return mcpErrorJSON("permission_denied", err.Error())
	}
	if err := AuthorizeAction(ctx, h.k8sClient, h.auditLogger, verb, namespace, resource); err != nil {
		return mcpErrorJSON("permission_denied", err.Error())
	}
	if h.client == nil {
		return mcpErrorJSON("unavailable", "cluster client not configured")
	}

	callerHash := mcpCallerHash(user.Username)
	if kind == "environment" {
		if h.envSvc == nil {
			return mcpErrorJSON("unavailable", "environment service is not configured")
		}
		var env v1alpha1.Environment
		if err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, &env); err != nil {
			if apierrors.IsNotFound(err) {
				return mcpErrorJSON("not_found", fmt.Sprintf("environment %s/%s not found", namespace, name))
			}
			return mcpErrorJSON("lookup_failed", SanitizeK8sError(h.logger, err).Error())
		}
		if !isCallerOwner(user.Username, callerHash, "", env.Annotations, env.Labels) {
			h.auditLogger.LogAuthz(ctx, "authz.denied", user, verb, resource, namespace)
			return mcpErrorJSON("permission_denied", "permission denied: caller does not own this resource")
		}

		policyCtx := withMCPMutationPolicy(ctx, mcpMutationPolicy{
			expectedUID:             env.UID,
			expectedResourceVersion: env.ResourceVersion,
			expectedOwnerUsername:   user.Username,
			expectedCallerHash:      callerHash,
			maxTTLFromAnchor:        MCPMaxTTL,
		})

		if action == "extend" {
			now := time.Now()
			expiresAt := now
			if env.Status.ExpiresAt != nil && env.Status.ExpiresAt.After(now) {
				expiresAt = env.Status.ExpiresAt.Time
			}
			anchor := previewgroup.EffectiveTTLAnchor(env.Status.CreatedAt, env.Annotations)
			if anchor.IsZero() {
				anchor = env.CreationTimestamp.Time
			}
			newExpiry := expiresAt.Add(extendBy)
			if (!anchor.IsZero() && newExpiry.Sub(anchor) > MCPMaxTTL) || newExpiry.Sub(now) > MCPMaxTTL {
				return mcpErrorJSON("invalid_extend_by", fmt.Sprintf("requested extension exceeds maximum MCP TTL ceiling (%s from creation)", MCPMaxTTL))
			}
			resp, err := h.envSvc.ExtendTTL(policyCtx, connect.NewRequest(&pb.ExtendTTLRequest{
				Name:      name,
				Namespace: namespace,
				ExtendBy:  durationpb.New(extendBy),
			}))
			if err != nil {
				return mcpErrorJSON("extend_failed", err.Error())
			}
			return mcpProtoResultJSON(map[string]any{
				"action":    action,
				"kind":      kind,
				"name":      name,
				"namespace": namespace,
				"extendBy":  extendBy.String(),
			}, "environment", resp.Msg.GetEnvironment())
		}

		if _, err := h.envSvc.DeleteEnvironment(policyCtx, connect.NewRequest(&pb.DeleteEnvironmentRequest{
			Name:      name,
			Namespace: namespace,
		})); err != nil {
			return mcpErrorJSON("delete_failed", err.Error())
		}
		return mcpSuccessJSON(map[string]any{
			"action":    action,
			"kind":      kind,
			"name":      name,
			"namespace": namespace,
			"deleted":   true,
		})
	}

	if h.pgSvc == nil {
		return mcpErrorJSON("unavailable", "preview group service is not configured")
	}
	var pg v1alpha1.PreviewGroup
	if err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, &pg); err != nil {
		if apierrors.IsNotFound(err) {
			if err2 := h.client.Get(ctx, client.ObjectKey{Name: name}, &pg); err2 != nil {
				if apierrors.IsNotFound(err2) {
					return mcpErrorJSON("not_found", fmt.Sprintf("preview group %s not found", name))
				}
				return mcpErrorJSON("lookup_failed", SanitizeK8sError(h.logger, err2).Error())
			}
		} else {
			return mcpErrorJSON("lookup_failed", SanitizeK8sError(h.logger, err).Error())
		}
	}
	if !isCallerOwner(user.Username, callerHash, pg.Spec.Owner, pg.Annotations, pg.Labels) {
		h.auditLogger.LogAuthz(ctx, "authz.denied", user, verb, resource, namespace)
		return mcpErrorJSON("permission_denied", "permission denied: caller does not own this resource")
	}
	pgPolicyCtx := withMCPMutationPolicy(ctx, mcpMutationPolicy{
		expectedUID:             pg.UID,
		expectedResourceVersion: pg.ResourceVersion,
		expectedOwnerUsername:   user.Username,
		expectedCallerHash:      callerHash,
	})
	delReq := connect.NewRequest(&pb.DeletePreviewGroupRequest{
		Name:      name,
		Namespace: namespace,
	})
	if pg.ResourceVersion != "" {
		delReq.Header().Set(IfMatchHeader, pg.ResourceVersion)
	}
	if _, err := h.pgSvc.DeletePreviewGroup(pgPolicyCtx, delReq); err != nil {
		return mcpErrorJSON("delete_failed", err.Error())
	}
	return mcpSuccessJSON(map[string]any{
		"action":    action,
		"kind":      kind,
		"name":      name,
		"namespace": namespace,
		"deleted":   true,
	})
}

func isCallerOwner(username, callerHash, statusOwner string, annotations, resourceLabels map[string]string) bool {
	if owner := strings.TrimSpace(statusOwner); owner != "" {
		return owner == username
	}
	if owner := strings.TrimSpace(annotations[MCPAnnotationOwner]); owner != "" {
		return owner == username
	}
	if caller := strings.TrimSpace(resourceLabels[MCPLabelCaller]); caller != "" {
		return caller == callerHash
	}
	return false
}

func normalizePreviewKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "environment", "env":
		return "environment"
	case "preview_group", "previewgroup":
		return "preview_group"
	default:
		return ""
	}
}

func parseBoundedMCPTTL(raw string, allowDefault bool) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if allowDefault {
			return MCPDefaultTTL, nil
		}
		return 0, errors.New("duration is required")
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", trimmed, err)
	}
	if d <= 0 {
		return 0, errors.New("duration must be positive")
	}
	if d > MCPMaxTTL {
		return 0, fmt.Errorf("duration %s exceeds maximum allowed TTL (%s)", d, MCPMaxTTL)
	}
	return d, nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	out := s[:maxBytes]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out
}

func normalizeRPCID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func writeJSONRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      normalizeRPCID(id),
		Result:  result,
	})
}

func writeJSONRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      normalizeRPCID(id),
		Error: &jsonRPCError{
			Code:    code,
			Message: message,
		},
	})
}

func mcpSuccessJSON(payload any) mcpToolResult {
	return mcpSuccessOrErrorJSON(false, payload)
}

func mcpErrorJSON(code, message string) mcpToolResult {
	return mcpSuccessOrErrorJSON(true, map[string]any{
		"error":   code,
		"message": message,
	})
}

func mcpSuccessOrErrorJSON(isError bool, payload any) mcpToolResult {
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{"error":"marshal_failed","message":"failed to encode tool response"}`)
		isError = true
	}
	return mcpToolResult{
		IsError: isError,
		Content: []mcpTextContent{{Type: "text", Text: string(b)}},
	}
}

func mcpProtoResultJSON(fields map[string]any, protoKey string, msg proto.Message) mcpToolResult {
	if msg != nil {
		b, err := (protojson.MarshalOptions{}).Marshal(msg)
		if err == nil {
			fields[protoKey] = json.RawMessage(b)
		}
	}
	return mcpSuccessJSON(fields)
}

// inProcessRoundTripper invokes an http.Handler directly over an io.Pipe without opening a socket,
// preserving request context (including auth.UserInfo) across streaming ConnectRPC calls.
type inProcessRoundTripper struct {
	handler http.Handler
}

func (rt *inProcessRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	pr, pw := io.Pipe()
	rw := newPipeResponseWriter(pw)

	go func() {
		defer func() {
			rw.ensureHeaderSent()
			_ = pw.Close()
		}()
		rt.handler.ServeHTTP(rw, req)
	}()

	select {
	case <-rw.headerReady:
		return &http.Response{
			StatusCode:    rw.statusCode(),
			Status:        fmt.Sprintf("%d %s", rw.statusCode(), http.StatusText(rw.statusCode())),
			Header:        rw.clonedHeaders(),
			Body:          pr,
			ContentLength: -1,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Request:       req,
		}, nil
	case <-req.Context().Done():
		_ = pr.CloseWithError(req.Context().Err())
		return nil, req.Context().Err()
	}
}

type pipeResponseWriter struct {
	mu          sync.Mutex
	header      http.Header
	snapHeader  http.Header
	code        int
	wroteHeader bool
	headerReady chan struct{}
	once        sync.Once
	pw          *io.PipeWriter
}

func newPipeResponseWriter(pw *io.PipeWriter) *pipeResponseWriter {
	return &pipeResponseWriter{
		header:      make(http.Header),
		code:        http.StatusOK,
		headerReady: make(chan struct{}),
		pw:          pw,
	}
}

func (w *pipeResponseWriter) Header() http.Header {
	return w.header
}

func (w *pipeResponseWriter) WriteHeader(statusCode int) {
	w.mu.Lock()
	if !w.wroteHeader {
		w.code = statusCode
		w.wroteHeader = true
		w.snapHeader = w.header.Clone()
		w.once.Do(func() { close(w.headerReady) })
	}
	w.mu.Unlock()
}

func (w *pipeResponseWriter) ensureHeaderSent() {
	w.WriteHeader(http.StatusOK)
}

func (w *pipeResponseWriter) Write(p []byte) (int, error) {
	w.ensureHeaderSent()
	return w.pw.Write(p)
}

func (w *pipeResponseWriter) Flush() {
	w.ensureHeaderSent()
}

func (w *pipeResponseWriter) statusCode() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.code
}

func (w *pipeResponseWriter) clonedHeaders() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.snapHeader == nil {
		return make(http.Header)
	}
	return w.snapHeader.Clone()
}
