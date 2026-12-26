// Package proxy implements the Diverge reverse proxy for subdomain-based
// routing of requests to preview environments.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/divergedev/diverge/api/v1alpha1"
)

// ResponseHeaderEnvironment is the HTTP response header that identifies which
// preview environment served the request.
const ResponseHeaderEnvironment = "X-Diverge-Environment"

// PreviewCookieName is the name of the HTTP cookie used to store the active
// preview environment when accessing the apex preview domain.
const PreviewCookieName = "diverge_env"

// PreviewQueryParam is the query parameter used to set or clear the preview
// environment cookie on any request (`?_diverge_env=<env>` or `?_diverge_env=clear`).
const PreviewQueryParam = "_diverge_env"

// ErrEnvironmentNotFound is returned when an environment cannot be found.
var ErrEnvironmentNotFound = errors.New("environment not found")

// Config holds proxy configuration
type Config struct {
	// BaseURL is the upstream URL (e.g., https://app.staging.example.com)
	BaseURL string
	// HeaderKey is the header to inject (default: x-diverge-env)
	HeaderKey string
	// PreviewDomain is the wildcard domain (e.g., preview.example.com)
	PreviewDomain string
	// Port to listen on
	Port int
	// HideEnvironmentList hides active environments on 404
	HideEnvironmentList bool
	// DisableToolbar disables automatic injection of the floating DevToolbar into HTML responses
	DisableToolbar bool
	// WakeTrigger optionally wakes hibernated environments on GET/HEAD preview requests.
	WakeTrigger WakeTrigger
}

type wakeCall struct {
	done chan struct{}
	res  WakeResult
	err  error
}

// Server is the Magic URL reverse proxy server
type Server struct {
	config    Config
	envLister EnvironmentLister
	proxy     *httputil.ReverseProxy
	readiness ReadinessChecker

	wakeMu       sync.Mutex
	wakeInFlight map[string]*wakeCall
	wakeCooldown map[string]time.Time
	wakeNowFn    func() time.Time
}

// EnvironmentLister resolves environment names from the K8s API
type EnvironmentLister interface {
	GetEnvironment(ctx context.Context, name string) (*EnvironmentInfo, error)
	ListEnvironments(ctx context.Context) ([]EnvironmentInfo, error)
}

// ReadinessChecker is optionally implemented by an EnvironmentLister to
// indicate whether its internal cache has synced with the Kubernetes API.
type ReadinessChecker interface {
	HasSynced() bool
}

// EnvironmentInfo holds metadata about a resolved preview environment,
// including its deployment phase and upstream target URL.
type EnvironmentInfo struct {
	Name                 string `json:"name"`
	Namespace            string `json:"namespace,omitempty"`
	Phase                string `json:"phase"`
	URL                  string `json:"url,omitempty"`
	BaseURL              string `json:"baseURL,omitempty"`
	HeaderKey            string `json:"headerKey,omitempty"`
	Hibernated           bool   `json:"hibernated,omitempty"`
	AttachedPreviewGroup bool   `json:"attachedPreviewGroup,omitempty"`
}

// NewServer creates a new reverse proxy Server. It parses the BaseURL from cfg,
// configures an httputil.ReverseProxy director, and defaults the header key to
// "x-diverge-env" if not set. If lister implements ReadinessChecker, readiness
// probes will reflect cache sync state.
func NewServer(cfg Config, lister EnvironmentLister) (*Server, error) {
	targetURL, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL: %w", err)
	}

	s := &Server{
		config:       cfg,
		envLister:    lister,
		wakeInFlight: make(map[string]*wakeCall),
		wakeCooldown: make(map[string]time.Time),
		wakeNowFn:    func() time.Time { return time.Now().UTC() },
	}
	if s.config.HeaderKey == "" {
		s.config.HeaderKey = "x-diverge-env"
	}
	s.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(targetURL)
			r.Out.Host = targetURL.Host
			if envName := r.In.Header.Get(s.config.HeaderKey); envName != "" {
				r.Out.Header.Set(s.config.HeaderKey, envName)
			}
		},
	}
	if !s.config.DisableToolbar {
		s.proxy.ModifyResponse = s.injectToolbarModifyResponse
	}
	if r, ok := lister.(ReadinessChecker); ok {
		s.readiness = r
	}
	return s, nil
}

// ServeHTTP handles incoming HTTP requests. It serves health and readiness
// probes, validates the host against the preview domain, resolves the target
// environment, and either renders a status page or proxies to the upstream.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Health checks bypass domain validation
	if r.URL.Path == "/-/healthz" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return
	}
	if r.URL.Path == "/-/readyz" {
		if s.readiness != nil && !s.readiness.HasSynced() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("cache not synced"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return
	}
	if r.URL.Path == "/-/toolbar.js" {
		s.serveToolbarScript(w, r)
		return
	}
	if r.URL.Path == "/-/api/context" {
		s.serveToolbarContext(w, r)
		return
	}

	host := r.Host
	if strings.Contains(host, ":") {
		host = strings.Split(host, ":")[0]
	}

	if host != s.config.PreviewDomain && !strings.HasSuffix(host, "."+s.config.PreviewDomain) {
		http.Error(w, "Invalid domain", http.StatusBadRequest)
		return
	}

	if r.URL.Path == "/-/api/wake-status" {
		s.serveWakeStatus(w, r, host)
		return
	}

	qEnv := r.URL.Query().Get(PreviewQueryParam)
	if qEnv == "" && r.URL.Path == "/-/select" {
		qEnv = r.URL.Query().Get("env")
	}
	if qEnv == "clear" || qEnv == "reset" || (r.URL.Path == "/-/select" && (r.URL.Query().Get("clear") != "" || r.URL.Query().Get("reset") != "")) {
		if host != s.config.PreviewDomain {
			http.Redirect(w, r, apexSelectionURL(r, s.config.PreviewDomain), http.StatusFound)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     PreviewCookieName,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   isHTTPSRequest(r),
		})
		http.Redirect(w, r, cleanRedirectTarget(r), http.StatusFound)
		return
	}
	if qEnv != "" {
		if !isValidPreviewEnvName(qEnv) {
			http.Error(w, "Invalid preview environment name", http.StatusBadRequest)
			return
		}
		if host != s.config.PreviewDomain {
			http.Redirect(w, r, apexSelectionURL(r, s.config.PreviewDomain), http.StatusFound)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     PreviewCookieName,
			Value:    qEnv,
			Path:     "/",
			MaxAge:   86400,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   isHTTPSRequest(r),
		})
		http.Redirect(w, r, cleanRedirectTarget(r), http.StatusFound)
		return
	}

	envName := extractEnvName(host, s.config.PreviewDomain)
	if envName == "" {
		if c, err := r.Cookie(PreviewCookieName); err == nil && isValidPreviewEnvName(c.Value) {
			envName = c.Value
		}
	}
	if envName == "" {
		if hdr := r.Header.Get(s.config.HeaderKey); isValidPreviewEnvName(hdr) {
			envName = hdr
		}
	}
	if envName == "" {
		http.Error(w, "Environment name not found in domain", http.StatusBadRequest)
		return
	}

	envInfo, err := s.envLister.GetEnvironment(r.Context(), envName)
	if err != nil {
		if errors.Is(err, ErrEnvironmentNotFound) {
			envs, _ := s.envLister.ListEnvironments(r.Context())
			renderNotFound(w, envName, envs, s.config.HideEnvironmentList, apexHostWithPort(r.Host, s.config.PreviewDomain))
			return
		}
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}

	if envInfo.Hibernated {
		s.handleHibernated(w, r, envInfo)
		return
	}

	switch envInfo.Phase {
	case string(v1alpha1.PhaseDeploying), string(v1alpha1.PhasePending), string(v1alpha1.PhaseMigrating):
		renderLoading(w, envInfo)
		return
	case string(v1alpha1.PhaseFailed):
		renderError(w, envInfo, "Deployment failed")
		return
	case string(v1alpha1.PhaseRunning):
		sanitizeConnectionHeader(r.Header, s.config.HeaderKey)
		r.Header.Set(s.config.HeaderKey, envInfo.Name)
		w.Header().Set(ResponseHeaderEnvironment, envInfo.Name)
		s.proxy.ServeHTTP(w, r)
		return
	default:
		renderError(w, envInfo, "Unknown phase: "+envInfo.Phase)
		return
	}
}

const proxyWakeCooldown = 5 * time.Second

func (s *Server) wakeNow() time.Time {
	if s.wakeNowFn != nil {
		return s.wakeNowFn().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) wakeKey(namespace, name string) string {
	return namespace + "/" + name
}

func (s *Server) isWakeInProgress(namespace, name string) bool {
	key := s.wakeKey(namespace, name)
	now := s.wakeNow()
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if _, ok := s.wakeInFlight[key]; ok {
		return true
	}
	if ts, ok := s.wakeCooldown[key]; ok && now.Sub(ts) < proxyWakeCooldown {
		return true
	}
	return false
}

func (s *Server) triggerWake(ctx context.Context, namespace, name string) (WakeResult, error) {
	key := s.wakeKey(namespace, name)
	now := s.wakeNow()

	s.wakeMu.Lock()
	if s.wakeInFlight == nil {
		s.wakeInFlight = make(map[string]*wakeCall)
	}
	if s.wakeCooldown == nil {
		s.wakeCooldown = make(map[string]time.Time)
	}
	if ts, ok := s.wakeCooldown[key]; ok && now.Sub(ts) < proxyWakeCooldown {
		s.wakeMu.Unlock()
		return WakeResult{Status: "waking", Deduplicated: true}, nil
	}
	if existing, ok := s.wakeInFlight[key]; ok {
		s.wakeMu.Unlock()
		select {
		case <-existing.done:
			return WakeResult{Status: existing.res.Status, Deduplicated: true}, existing.err
		case <-ctx.Done():
			return WakeResult{}, ctx.Err()
		}
	}
	call := &wakeCall{done: make(chan struct{})}
	s.wakeInFlight[key] = call
	s.wakeMu.Unlock()

	wakeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultWakeTimeout)
	defer cancel()

	res, err := s.config.WakeTrigger.Wake(wakeCtx, namespace, name)
	if err == nil && res.Status == "" {
		res.Status = "waking"
	}

	s.wakeMu.Lock()
	call.res = res
	call.err = err
	delete(s.wakeInFlight, key)
	if err == nil {
		s.wakeCooldown[key] = s.wakeNow()
		for k, ts := range s.wakeCooldown {
			if s.wakeNow().Sub(ts) >= proxyWakeCooldown {
				delete(s.wakeCooldown, k)
			}
		}
	}
	close(call.done)
	s.wakeMu.Unlock()

	return res, err
}

func acceptsHTML(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

func writeProxyJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) serveWakeStatus(w http.ResponseWriter, r *http.Request, host string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeProxyJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	envName := strings.TrimSpace(r.URL.Query().Get("env"))
	if envName == "" {
		envName = extractEnvName(host, s.config.PreviewDomain)
	}
	if !isValidPreviewEnvName(envName) {
		writeProxyJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid environment name"})
		return
	}
	envInfo, err := s.envLister.GetEnvironment(r.Context(), envName)
	if err != nil {
		status := "unavailable"
		writeProxyJSON(w, http.StatusOK, map[string]string{
			"environment": envName,
			"status":      status,
		})
		return
	}
	var state string
	if envInfo.Hibernated {
		if s.isWakeInProgress(envInfo.Namespace, envInfo.Name) {
			state = "waking"
		} else {
			state = "hibernated"
		}
	} else {
		switch envInfo.Phase {
		case string(v1alpha1.PhaseRunning):
			state = "awake"
		case string(v1alpha1.PhasePending), string(v1alpha1.PhaseDeploying), string(v1alpha1.PhaseMigrating):
			state = "waking"
		default:
			state = "unavailable"
		}
	}
	writeProxyJSON(w, http.StatusOK, map[string]string{
		"environment": envInfo.Name,
		"status":      state,
		"phase":       envInfo.Phase,
	})
}

func (s *Server) handleHibernated(w http.ResponseWriter, r *http.Request, envInfo *EnvironmentInfo) {
	if envInfo.AttachedPreviewGroup {
		msg := "environment is attached to a PreviewGroup and cannot be woken standalone"
		if acceptsHTML(r) {
			renderStatusError(w, http.StatusConflict, envInfo, msg)
			return
		}
		writeProxyJSON(w, http.StatusConflict, map[string]string{
			"environment": envInfo.Name,
			"status":      "conflict",
			"error":       msg,
		})
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Retry-After", "5")
		writeProxyJSON(w, http.StatusServiceUnavailable, map[string]string{
			"environment": envInfo.Name,
			"status":      "hibernated",
			"error":       "environment is hibernated; send a GET request or wake via API",
		})
		return
	}

	if s.config.WakeTrigger == nil {
		w.Header().Set("Retry-After", "5")
		msg := "environment is hibernated and wake-on-HTTP is not configured"
		if acceptsHTML(r) {
			renderStatusError(w, http.StatusServiceUnavailable, envInfo, msg)
			return
		}
		writeProxyJSON(w, http.StatusServiceUnavailable, map[string]string{
			"environment": envInfo.Name,
			"status":      "hibernated",
			"error":       msg,
		})
		return
	}

	res, err := s.triggerWake(r.Context(), envInfo.Namespace, envInfo.Name)
	if err != nil {
		w.Header().Set("Retry-After", "5")
		msg := "failed to wake environment"
		if acceptsHTML(r) {
			renderStatusError(w, http.StatusServiceUnavailable, envInfo, msg)
			return
		}
		writeProxyJSON(w, http.StatusServiceUnavailable, map[string]string{
			"environment": envInfo.Name,
			"status":      "unavailable",
			"error":       msg,
		})
		return
	}

	if acceptsHTML(r) {
		renderWaking(w, envInfo)
		return
	}
	w.Header().Set("Retry-After", "5")
	payload := map[string]any{
		"environment": envInfo.Name,
		"status":      res.Status,
	}
	if res.Deduplicated {
		payload["deduplicated"] = true
	}
	writeProxyJSON(w, http.StatusServiceUnavailable, payload)
}

func extractEnvName(host, previewDomain string) string {
	envName := strings.TrimSuffix(host, "."+previewDomain)
	if envName == host || envName == "" {
		return ""
	}
	return envName
}

func isValidPreviewEnvName(name string) bool {
	if len(name) < 1 || len(name) > 63 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if (i == 0 || i == len(name)-1) && !isAlphaNum {
			return false
		}
		if !isAlphaNum && c != '-' {
			return false
		}
	}
	return true
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return true
	}
	return r.URL != nil && strings.EqualFold(r.URL.Scheme, "https")
}

func apexHostWithPort(reqHost, previewDomain string) string {
	if previewDomain == "" {
		return ""
	}
	if strings.Contains(reqHost, ":") {
		parts := strings.SplitN(reqHost, ":", 2)
		if parts[1] != "" {
			return previewDomain + ":" + parts[1]
		}
	}
	return previewDomain
}

func apexSelectionURL(r *http.Request, previewDomain string) string {
	scheme := "http"
	if isHTTPSRequest(r) {
		scheme = "https"
	}
	escapedPath := r.URL.EscapedPath()
	if r.URL.Path == "" || strings.HasPrefix(r.URL.Path, "//") || escapedPath == "" || strings.HasPrefix(escapedPath, "//") {
		escapedPath = "/"
	}
	if r.URL.RawQuery != "" {
		return scheme + "://" + apexHostWithPort(r.Host, previewDomain) + escapedPath + "?" + r.URL.RawQuery
	}
	return scheme + "://" + apexHostWithPort(r.Host, previewDomain) + escapedPath
}

func cleanRedirectTarget(r *http.Request) string {
	escapedPath := r.URL.EscapedPath()
	if r.URL.Path == "" || r.URL.Path == "/-/select" || strings.HasPrefix(r.URL.Path, "//") || escapedPath == "" || strings.HasPrefix(escapedPath, "//") {
		escapedPath = "/"
	}
	q := r.URL.Query()
	q.Del(PreviewQueryParam)
	if r.URL.Path == "/-/select" {
		q.Del("env")
		q.Del("clear")
		q.Del("reset")
	}
	encoded := q.Encode()
	if encoded != "" {
		return escapedPath + "?" + encoded
	}
	return escapedPath
}
