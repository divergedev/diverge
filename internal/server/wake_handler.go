package server

import (
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/previewgroup"
)

const (
	// WakePathPrefix is the cluster-internal HTTP path prefix for waking hibernated environments.
	WakePathPrefix = "/internal/v1/wake/"
	// defaultWakeCooldown deduplicates burst wake requests per (namespace, name).
	defaultWakeCooldown = 15 * time.Second
	// defaultWakeMaxEntries bounds in-memory cooldown state so it cannot grow unbounded.
	defaultWakeMaxEntries = 4096
)

type wakeKey struct {
	namespace    string
	name         string
	uid          string
	hibernatedAt string
}

type wakeReservation uint8

const (
	wakeReserved wakeReservation = iota
	wakeDeduplicated
	wakeAtCapacity
)

// WakeResponse is the JSON payload returned by POST /internal/v1/wake/{env}.
type WakeResponse struct {
	Environment  string `json:"environment"`
	Namespace    string `json:"namespace"`
	Status       string `json:"status"`
	Deduplicated bool   `json:"deduplicated,omitempty"`
}

type wakeCooldownTracker struct {
	cooldown   time.Duration
	maxEntries int
	nowFn      func() time.Time

	mu        sync.Mutex
	lastWake  map[wakeKey]time.Time
	lastPrune time.Time
}

func newWakeCooldownTracker(cooldown time.Duration, maxEntries int, nowFn func() time.Time) *wakeCooldownTracker {
	if cooldown <= 0 {
		cooldown = defaultWakeCooldown
	}
	if maxEntries <= 0 {
		maxEntries = defaultWakeMaxEntries
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &wakeCooldownTracker{
		cooldown:   cooldown,
		maxEntries: maxEntries,
		nowFn:      nowFn,
		lastWake:   make(map[wakeKey]time.Time),
	}
}

func (t *wakeCooldownTracker) now() time.Time {
	if t != nil && t.nowFn != nil {
		return t.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (t *wakeCooldownTracker) reserve(key wakeKey, now time.Time) wakeReservation {
	cooldown := t.cooldown
	if cooldown <= 0 {
		cooldown = defaultWakeCooldown
	}
	maxEntries := t.maxEntries
	if maxEntries <= 0 {
		maxEntries = defaultWakeMaxEntries
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.lastWake == nil {
		t.lastWake = make(map[wakeKey]time.Time)
	}

	if last, exists := t.lastWake[key]; exists && now.Sub(last) < cooldown {
		return wakeDeduplicated
	}

	// Periodically prune expired entries to keep memory bounded even under steady churn.
	if len(t.lastWake) > 0 && (len(t.lastWake) >= maxEntries || now.Sub(t.lastPrune) >= cooldown) {
		for k, ts := range t.lastWake {
			if now.Sub(ts) >= cooldown {
				delete(t.lastWake, k)
			}
		}
		t.lastPrune = now
	}

	// Fail closed if every slot is occupied by an active cooldown reservation.
	if _, exists := t.lastWake[key]; !exists && len(t.lastWake) >= maxEntries {
		return wakeAtCapacity
	}

	t.lastWake[key] = now
	return wakeReserved
}

func (t *wakeCooldownTracker) release(key wakeKey, reservedAt time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur, exists := t.lastWake[key]; exists && cur.Equal(reservedAt) {
		delete(t.lastWake, key)
	}
}

// WakeHandler serves POST /internal/v1/wake/{env}[?namespace=<ns>] on the internal proxy listener.
// Authentication is always fail-closed: an unset/empty expected token rejects every request.
type WakeHandler struct {
	client           client.Client
	token            []byte
	logger           *slog.Logger
	auditLogger      *AuditLogger
	namespaceAllowed func(string) bool
	cooldown         time.Duration
	maxEntries       int
	nowFn            func() time.Time

	mu        sync.Mutex
	lastWake  map[wakeKey]time.Time
	lastPrune time.Time
}

// WithNamespaceFilter configures an optional namespace allowlist predicate enforced on wake lookups.
func (h *WakeHandler) WithNamespaceFilter(fn func(string) bool) *WakeHandler {
	h.namespaceAllowed = fn
	return h
}

func (h *WakeHandler) isNamespaceAllowed(ns string) bool {
	if h.namespaceAllowed == nil {
		return true
	}
	return h.namespaceAllowed(ns)
}

// NewWakeHandler creates a WakeHandler guarded by X-Diverge-Proxy-Token.
func NewWakeHandler(c client.Client, expectedToken string, logger *slog.Logger, auditLogger *AuditLogger) *WakeHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &WakeHandler{
		client:      c,
		token:       []byte(strings.TrimSpace(expectedToken)),
		logger:      logger,
		auditLogger: auditLogger,
		cooldown:    defaultWakeCooldown,
		maxEntries:  defaultWakeMaxEntries,
		nowFn:       func() time.Time { return time.Now().UTC() },
		lastWake:    make(map[wakeKey]time.Time),
	}
}

func isWakePath(rawPath string) bool {
	cleanedPath := path.Clean(rawPath)
	return strings.HasPrefix(rawPath, WakePathPrefix) || strings.HasPrefix(cleanedPath, WakePathPrefix)
}

func (h *WakeHandler) now() time.Time {
	if h.nowFn != nil {
		return h.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (h *WakeHandler) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (h *WakeHandler) writeError(w http.ResponseWriter, status int, msg string) {
	h.writeJSON(w, status, map[string]string{"error": msg})
}

func (h *WakeHandler) authenticate(w http.ResponseWriter, r *http.Request) bool {
	if len(h.token) == 0 {
		h.logger.Warn("wake request rejected: proxy auth token is not configured",
			"remote_addr", r.RemoteAddr,
			"method", r.Method,
			"path", r.URL.Path,
		)
		if h.auditLogger != nil {
			h.auditLogger.LogAuth(r.Context(), "auth.failure", nil, r, slog.String("reason", "proxy_token_unconfigured"))
		}
		h.writeError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}

	vals := r.Header.Values("X-Diverge-Proxy-Token")
	if len(vals) != 1 || subtle.ConstantTimeCompare([]byte(vals[0]), h.token) != 1 {
		h.logger.Warn("wake request rejected: invalid or duplicate proxy token",
			"remote_addr", r.RemoteAddr,
			"method", r.Method,
			"path", r.URL.Path,
			"header_count", len(vals),
		)
		if h.auditLogger != nil {
			h.auditLogger.LogAuth(r.Context(), "auth.failure", nil, r, slog.String("reason", "invalid_proxy_token"))
		}
		h.writeError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}

	r.Header.Del("X-Diverge-Proxy-Token")
	return true
}

// reserveWake checks and atomically records a wake timestamp for key under the cooldown window.
// It fails closed with wakeAtCapacity rather than evicting active reservations when full.
func (h *WakeHandler) reserveWake(key wakeKey, now time.Time) wakeReservation {
	h.mu.Lock()
	defer h.mu.Unlock()
	tracker := wakeCooldownTracker{
		cooldown:   h.cooldown,
		maxEntries: h.maxEntries,
		lastWake:   h.lastWake,
		lastPrune:  h.lastPrune,
	}
	res := tracker.reserve(key, now)
	h.lastWake = tracker.lastWake
	h.lastPrune = tracker.lastPrune
	return res
}

// releaseWake removes a reservation if it still matches reservedAt so failed updates can be retried.
func (h *WakeHandler) releaseWake(key wakeKey, reservedAt time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur, exists := h.lastWake[key]; exists && cur.Equal(reservedAt) {
		delete(h.lastWake, key)
	}
}

func (h *WakeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authenticate(w, r) {
		return
	}

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	if !strings.HasPrefix(r.URL.Path, WakePathPrefix) {
		h.writeError(w, http.StatusBadRequest, "invalid wake path")
		return
	}

	envName := strings.TrimPrefix(r.URL.Path, WakePathPrefix)
	if err := ValidateDNS1123Label(envName, "env"); err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	var namespace string
	if q.Has("namespace") {
		nsVals := q["namespace"]
		if len(nsVals) > 1 {
			h.writeError(w, http.StatusBadRequest, "duplicate namespace query parameter")
			return
		}
		namespace = strings.TrimSpace(nsVals[0])
		if err := ValidateDNS1123Label(namespace, "namespace"); err != nil {
			h.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !h.isNamespaceAllowed(namespace) {
			h.writeError(w, http.StatusForbidden, "namespace not allowed")
			return
		}
	}

	if h.client == nil {
		h.writeError(w, http.StatusServiceUnavailable, "environment client unavailable")
		return
	}

	ctx := r.Context()
	var env v1alpha1.Environment
	if namespace != "" {
		if err := h.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: envName}, &env); err != nil {
			if apierrors.IsNotFound(err) {
				h.writeError(w, http.StatusNotFound, "environment not found")
				return
			}
			h.logger.Error("failed to get environment for wake", "environment", envName, "namespace", namespace, "error", err)
			h.writeError(w, http.StatusInternalServerError, "failed to look up environment")
			return
		}
	} else {
		var envList v1alpha1.EnvironmentList
		if err := h.client.List(ctx, &envList); err != nil {
			h.logger.Error("failed to list environments for wake", "environment", envName, "error", err)
			h.writeError(w, http.StatusInternalServerError, "failed to look up environment")
			return
		}
		var matches []v1alpha1.Environment
		for i := range envList.Items {
			if envList.Items[i].Name == envName && h.isNamespaceAllowed(envList.Items[i].Namespace) {
				matches = append(matches, envList.Items[i])
			}
		}
		switch len(matches) {
		case 0:
			h.writeError(w, http.StatusNotFound, "environment not found")
			return
		case 1:
			env = matches[0]
		default:
			h.writeError(w, http.StatusConflict, "environment exists in multiple namespaces; specify ?namespace=<ns>")
			return
		}
	}

	if env.Annotations[metrics.AnnotationHibernated] != "true" {
		h.writeJSON(w, http.StatusOK, WakeResponse{
			Environment: env.Name,
			Namespace:   env.Namespace,
			Status:      "awake",
		})
		return
	}

	if strings.TrimSpace(env.Annotations[previewgroup.AnnotationAttachedPreviewGroup]) != "" {
		h.writeError(w, http.StatusConflict, "environment is attached to a PreviewGroup and cannot be woken standalone")
		return
	}

	now := h.now()
	key := wakeKey{
		namespace:    env.Namespace,
		name:         env.Name,
		uid:          string(env.UID),
		hibernatedAt: strings.TrimSpace(env.Annotations[metrics.AnnotationHibernatedAt]),
	}
	switch h.reserveWake(key, now) {
	case wakeDeduplicated:
		h.logger.Debug("wake request deduplicated within cooldown window",
			"environment", env.Name,
			"namespace", env.Namespace,
			"cooldown", h.cooldown,
		)
		h.writeJSON(w, http.StatusAccepted, WakeResponse{
			Environment:  env.Name,
			Namespace:    env.Namespace,
			Status:       "waking",
			Deduplicated: true,
		})
		return
	case wakeAtCapacity:
		h.logger.Warn("wake request rejected: cooldown tracker at capacity",
			"environment", env.Name,
			"namespace", env.Namespace,
			"max_entries", h.maxEntries,
		)
		cooldownSecs := int(h.cooldown.Seconds())
		if cooldownSecs <= 0 {
			cooldownSecs = int(defaultWakeCooldown.Seconds())
		}
		w.Header().Set("Retry-After", strconv.Itoa(cooldownSecs))
		h.writeError(w, http.StatusTooManyRequests, "wake cooldown tracker at capacity, please retry")
		return
	}

	delete(env.Annotations, metrics.AnnotationHibernated)
	if env.Annotations == nil {
		env.Annotations = make(map[string]string)
	}
	env.Annotations[metrics.AnnotationLastTrafficAt] = now.Format(time.RFC3339)
	env.Annotations = metrics.RecordEnvironmentWake(env.Annotations, now)

	if err := h.client.Update(ctx, &env); err != nil {
		h.releaseWake(key, now)
		if apierrors.IsConflict(err) {
			h.logger.Warn("conflict waking environment", "environment", env.Name, "namespace", env.Namespace, "error", err)
			h.writeError(w, http.StatusConflict, "environment was modified, please retry")
			return
		}
		h.logger.Error("failed to update environment to wake", "environment", env.Name, "namespace", env.Namespace, "error", err)
		h.writeError(w, http.StatusInternalServerError, "failed to wake environment")
		return
	}

	if h.auditLogger != nil {
		h.auditLogger.LogMutation(ctx, "resource.woken", "environment", env.Name, env.Namespace)
	}
	h.logger.Info("environment wake triggered", "environment", env.Name, "namespace", env.Namespace)

	h.writeJSON(w, http.StatusAccepted, WakeResponse{
		Environment: env.Name,
		Namespace:   env.Namespace,
		Status:      "waking",
	})
}
