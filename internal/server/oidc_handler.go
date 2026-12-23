package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/divergedev/diverge/internal/server/auth"
)

// OIDCHandlerConfig configures the OIDC authentication HTTP handlers.
type OIDCHandlerConfig struct {
	// IssuerURL is the OIDC provider's issuer URL.
	IssuerURL string
	// ClientID is the OIDC client ID.
	ClientID string
	// CLIClientID is an optional public PKCE client ID published via /auth/config for CLI login.
	// Falls back to ClientID when empty.
	CLIClientID string
	// MobileClientID is an optional public PKCE client ID published via /auth/config as mobileClientId.
	MobileClientID string
	// MobileRedirectURI is an optional Universal Link / App Link callback URI published via /auth/config as redirectUri
	// (e.g. https://diverge.example.com/auth/mobile/callback).
	MobileRedirectURI string
	// UniversalLinkHost is an optional Universal Link / App Link host published via /auth/config as universalLinkHost.
	// Defaults to the host of MobileRedirectURI when MobileRedirectURI is set.
	UniversalLinkHost string
	// ClientSecret is the OIDC client secret.
	ClientSecret string
	// RedirectURL is the callback URL (e.g. https://diverge.example.com/auth/callback).
	RedirectURL string
	// Scopes are the OIDC scopes to request.
	Scopes []string
	// ProviderName is the display name shown on the login button (e.g. "Okta", "Google").
	ProviderName string
	// SessionManager mints and verifies session JWTs.
	SessionManager *auth.SessionManager
	// SessionMaxAge is the cookie max age. Defaults to 24 hours.
	SessionMaxAge time.Duration
	// SecureCookies sets the Secure flag on cookies. Should be true in production.
	SecureCookies bool
	// UsernameClaim is the JWT claim used for the username.
	UsernameClaim string
	// GroupsClaim is the JWT claim used for group membership.
	GroupsClaim string
	// AllowedGroups restricts login to users whose groups intersect this list.
	// Empty list means all authenticated users are allowed.
	AllowedGroups []string
	// Logger for request logging.
	Logger *slog.Logger
}

// OIDCHandler implements the OIDC authorization code flow endpoints.
type OIDCHandler struct {
	config            OIDCHandlerConfig
	provider          *oidc.Provider
	oauth2Config      oauth2.Config
	verifier          *oidc.IDTokenVerifier
	sessionManager    *auth.SessionManager
	sessionMaxAge     time.Duration
	secureCookies     bool
	usernameClaim     string
	groupsClaim       string
	allowedGroups     []string
	providerName      string
	issuerURL         string
	cliClientID       string
	mobileClientID    string
	mobileRedirectURI string
	universalLinkHost string
	scopes            []string
	logger            *slog.Logger
}

// NewOIDCHandler creates a new OIDC handler. It performs OIDC discovery on startup.
func NewOIDCHandler(cfg OIDCHandlerConfig) (*OIDCHandler, error) {
	ctx := oidc.ClientContext(context.Background(), http.DefaultClient)
	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery failed for %q: %w", cfg.IssuerURL, err)
	}

	scopes := normalizeOIDCScopes(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, "profile", "email", "groups"}
	}

	sessionMaxAge := cfg.SessionMaxAge
	if sessionMaxAge == 0 {
		sessionMaxAge = 24 * time.Hour
	}

	usernameClaim := cfg.UsernameClaim
	if usernameClaim == "" {
		usernameClaim = "preferred_username"
	}
	groupsClaim := cfg.GroupsClaim
	if groupsClaim == "" {
		groupsClaim = "groups"
	}

	providerName := cfg.ProviderName
	if providerName == "" {
		providerName = "SSO"
	}

	cliClientID := strings.TrimSpace(cfg.CLIClientID)
	if cliClientID == "" {
		cliClientID = strings.TrimSpace(cfg.ClientID)
	}

	mobileClientID := strings.TrimSpace(cfg.MobileClientID)
	var mobileRedirectURI, derivedHost string
	if raw := strings.TrimSpace(cfg.MobileRedirectURI); raw != "" {
		var err error
		mobileRedirectURI, derivedHost, err = validateMobileRedirectURI(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid mobile redirect URI: %w", err)
		}
	}
	universalLinkHost := strings.ToLower(strings.TrimSpace(cfg.UniversalLinkHost))
	if universalLinkHost == "" {
		universalLinkHost = derivedHost
	}

	return &OIDCHandler{
		config:   cfg,
		provider: provider,
		oauth2Config: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  cfg.RedirectURL,
			Endpoint:     provider.Endpoint(),
			Scopes:       scopes,
		},
		verifier:          provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		sessionManager:    cfg.SessionManager,
		sessionMaxAge:     sessionMaxAge,
		secureCookies:     cfg.SecureCookies,
		usernameClaim:     usernameClaim,
		groupsClaim:       groupsClaim,
		allowedGroups:     cfg.AllowedGroups,
		providerName:      providerName,
		issuerURL:         strings.TrimSpace(cfg.IssuerURL),
		cliClientID:       cliClientID,
		mobileClientID:    mobileClientID,
		mobileRedirectURI: mobileRedirectURI,
		universalLinkHost: universalLinkHost,
		scopes:            scopes,
		logger:            cfg.Logger,
	}, nil
}

func normalizeOIDCScopes(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// validateMobileRedirectURI validates a configured mobile OAuth callback URI and returns
// the trimmed URI verbatim (preserving RFC 6749 exact matching) and its lowercase host
// (including port if present).
func validateMobileRedirectURI(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", fmt.Errorf("mobile redirect URI is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("parse %q: %w", trimmed, err)
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", "", fmt.Errorf("mobile redirect URI %q must include a host", trimmed)
	}
	if u.User != nil {
		return "", "", fmt.Errorf("mobile redirect URI must not contain embedded credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", fmt.Errorf("mobile redirect URI must not contain query parameters or fragments")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && (scheme != "http" || !isLoopbackHostname(u.Hostname())) {
		return "", "", fmt.Errorf("mobile redirect URI must use https (http allowed only for loopback hosts)")
	}
	return trimmed, strings.ToLower(u.Host), nil
}

// sanitizeReturnURL ensures a return URL is a safe relative path and prevents open redirects.
func sanitizeReturnURL(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.ContainsAny(raw, "\\\t\r\n") {
		return "/"
	}
	if u, err := url.Parse(raw); err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return raw
}

// RegisterRoutes registers the OIDC auth endpoints on the given mux.
func (h *OIDCHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", h.HandleLogin)
	mux.HandleFunc("GET /auth/callback", h.HandleCallback)
	mux.HandleFunc("POST /auth/logout", h.HandleLogout)
	mux.HandleFunc("GET /auth/config", h.HandleConfig)
}

// HandleLogin initiates the OIDC authorization code flow.
func (h *OIDCHandler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	// Generate CSRF state
	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		if h.logger != nil {
			h.logger.Error("failed to generate state", "error", err)
		}
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	state := base64.RawURLEncoding.EncodeToString(stateBytes)

	// Store sanitized return URL in state cookie
	returnURL := sanitizeReturnURL(r.URL.Query().Get("return_url"))

	// Set state cookie (SameSite=Lax allows top-level cross-site IdP redirects to deliver state)
	http.SetCookie(w, &http.Cookie{
		Name:     "diverge_oauthstate",
		Value:    state,
		Path:     "/auth/callback",
		MaxAge:   300, // 5 minutes
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})

	// Store return URL in a separate cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "diverge_returnurl",
		Value:    returnURL,
		Path:     "/auth/callback",
		MaxAge:   300,
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})

	// Redirect to OIDC provider
	authURL := h.oauth2Config.AuthCodeURL(state)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// HandleCallback processes the OIDC provider's authorization code callback.
func (h *OIDCHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	// Check for errors from the IdP
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		errDesc := r.URL.Query().Get("error_description")
		if h.logger != nil {
			h.logger.Warn("oidc callback error", "error", errParam, "description", errDesc)
		}
		h.renderCallbackError(w, http.StatusBadRequest, fmt.Sprintf("%s: %s", errParam, errDesc))
		return
	}

	// Verify CSRF state
	stateCookie, err := r.Cookie("diverge_oauthstate")
	if err != nil {
		h.renderCallbackError(w, http.StatusBadRequest, "Missing OAuth state cookie. Please try logging in again.")
		return
	}

	state := r.URL.Query().Get("state")
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(stateCookie.Value)) != 1 {
		h.renderCallbackError(w, http.StatusBadRequest, "Invalid OAuth state. This may be a CSRF attack. Please try again.")
		return
	}

	// Exchange authorization code for tokens
	code := r.URL.Query().Get("code")
	if code == "" {
		h.renderCallbackError(w, http.StatusBadRequest, "Missing authorization code. Please try again.")
		return
	}

	oauth2Token, err := h.oauth2Config.Exchange(r.Context(), code)
	if err != nil {
		if h.logger != nil {
			h.logger.Error("oidc code exchange failed", "error", err)
		}
		h.renderCallbackError(w, http.StatusBadRequest, fmt.Sprintf("Failed to exchange authorization code: %v", err))
		return
	}

	// Extract and verify ID token
	rawIDToken, ok := oauth2Token.Extra("id_token").(string)
	if !ok {
		h.renderCallbackError(w, http.StatusBadRequest, "No ID token in response from identity provider.")
		return
	}

	idToken, err := h.verifier.Verify(r.Context(), rawIDToken)
	if err != nil {
		if h.logger != nil {
			h.logger.Error("oidc id_token verification failed", "error", err)
		}
		h.renderCallbackError(w, http.StatusBadRequest, fmt.Sprintf("ID token verification failed: %v", err))
		return
	}

	// Extract claims
	var rawClaims map[string]interface{}
	if err := idToken.Claims(&rawClaims); err != nil {
		h.renderCallbackError(w, http.StatusBadRequest, "Failed to parse identity token claims.")
		return
	}

	usernameClaim := h.usernameClaim
	if usernameClaim == "" {
		usernameClaim = h.config.UsernameClaim
	}
	if usernameClaim == "" {
		usernameClaim = "preferred_username"
	}
	groupsClaim := h.groupsClaim
	if groupsClaim == "" {
		groupsClaim = h.config.GroupsClaim
	}
	if groupsClaim == "" {
		groupsClaim = "groups"
	}

	username := auth.ClaimString(rawClaims, usernameClaim)
	if username == "" {
		username = auth.ClaimString(rawClaims, "email")
	}
	if username == "" {
		username = idToken.Subject
	}
	email := auth.ClaimString(rawClaims, "email")
	groups := auth.ClaimStringSlice(rawClaims, groupsClaim)

	allowedGroups := h.config.AllowedGroups
	if len(allowedGroups) == 0 {
		allowedGroups = h.allowedGroups
	}
	if len(allowedGroups) > 0 {
		allowed := false
		for _, g := range groups {
			for _, ag := range allowedGroups {
				if g == ag {
					allowed = true
					break
				}
			}
			if allowed {
				break
			}
		}
		if !allowed {
			h.clearCookie(w, "diverge_oauthstate", "/auth/callback")
			h.clearCookie(w, "diverge_returnurl", "/auth/callback")
			h.renderCallbackError(w, http.StatusForbidden, "User is not a member of any allowed group")
			return
		}
	}

	// Mint session JWT
	sessionToken, err := h.sessionManager.Mint(username, email, "oidc", groups)
	if err != nil {
		if h.logger != nil {
			h.logger.Error("failed to mint session token", "error", err, "user", username)
		}
		h.renderCallbackError(w, http.StatusBadRequest, "Failed to create session. Please try again.")
		return
	}

	// Clear state cookies
	h.clearCookie(w, "diverge_oauthstate", "/auth/callback")
	h.clearCookie(w, "diverge_returnurl", "/auth/callback")

	// Set session cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "diverge_token",
		Value:    sessionToken,
		Path:     "/",
		MaxAge:   int(h.sessionMaxAge.Seconds()),
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})

	if h.logger != nil {
		h.logger.Info("oidc login successful", "user", username, "email", email, "groups", groups)
	}

	// Redirect to sanitized return URL
	returnURL := "/"
	if cookie, err := r.Cookie("diverge_returnurl"); err == nil && cookie.Value != "" {
		returnURL = cookie.Value
	}
	returnURL = sanitizeReturnURL(returnURL)
	http.Redirect(w, r, returnURL, http.StatusFound)
}

// HandleLogout clears the session cookie and redirects to the login page.
func (h *OIDCHandler) HandleLogout(w http.ResponseWriter, r *http.Request) {
	h.clearCookie(w, "diverge_token", "/")
	http.Redirect(w, r, "/login", http.StatusFound)
}

// authConfigResponse is returned by /auth/config for the frontend, CLI, and mobile PKCE login.
type authConfigResponse struct {
	Plane             string   `json:"plane"`
	OIDCEnabled       bool     `json:"oidcEnabled"`
	ProviderName      string   `json:"providerName,omitempty"`
	LoginURL          string   `json:"loginUrl,omitempty"`
	IssuerURL         string   `json:"issuerUrl,omitempty"`
	CLIClientID       string   `json:"cliClientId,omitempty"`
	MobileClientID    string   `json:"mobileClientId,omitempty"`
	RedirectURI       string   `json:"redirectUri,omitempty"`
	UniversalLinkHost string   `json:"universalLinkHost,omitempty"`
	Scopes            []string `json:"scopes,omitempty"`
}

// HandleConfig returns the public auth configuration for the frontend, CLI, and mobile clients.
func (h *OIDCHandler) HandleConfig(w http.ResponseWriter, r *http.Request) {
	issuerURL := h.issuerURL
	if issuerURL == "" {
		issuerURL = strings.TrimSpace(h.config.IssuerURL)
	}
	cliClientID := h.cliClientID
	if cliClientID == "" {
		cliClientID = strings.TrimSpace(h.config.CLIClientID)
	}
	if cliClientID == "" {
		cliClientID = strings.TrimSpace(h.config.ClientID)
	}
	mobileClientID := h.mobileClientID
	if mobileClientID == "" {
		mobileClientID = strings.TrimSpace(h.config.MobileClientID)
	}
	mobileRedirectURI := h.mobileRedirectURI
	if mobileRedirectURI == "" {
		mobileRedirectURI = strings.TrimSpace(h.config.MobileRedirectURI)
	}
	universalLinkHost := strings.ToLower(strings.TrimSpace(h.universalLinkHost))
	if universalLinkHost == "" {
		universalLinkHost = strings.ToLower(strings.TrimSpace(h.config.UniversalLinkHost))
	}
	if universalLinkHost == "" && mobileRedirectURI != "" {
		if u, err := url.Parse(mobileRedirectURI); err == nil && u.Host != "" {
			universalLinkHost = strings.ToLower(u.Host)
		}
	}
	scopes := h.scopes
	if len(scopes) == 0 {
		scopes = normalizeOIDCScopes(h.config.Scopes)
	}
	var scopesCopy []string
	if len(scopes) > 0 {
		scopesCopy = append([]string(nil), scopes...)
	}

	resp := authConfigResponse{
		Plane:             "diverge",
		OIDCEnabled:       true,
		ProviderName:      h.providerName,
		LoginURL:          "/auth/login",
		IssuerURL:         issuerURL,
		CLIClientID:       cliClientID,
		MobileClientID:    mobileClientID,
		RedirectURI:       mobileRedirectURI,
		UniversalLinkHost: universalLinkHost,
		Scopes:            scopesCopy,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// renderCallbackError shows an actionable error page on callback failures.
func (h *OIDCHandler) renderCallbackError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head><title>Authentication Error — Diverge</title>
<style>
	body { font-family: system-ui, sans-serif; max-width: 600px; margin: 80px auto; padding: 0 20px; color: #e2e8f0; background: #0f172a; }
	.error-box { background: #1e293b; border: 1px solid #ef4444; border-radius: 8px; padding: 24px; margin: 20px 0; }
	.error-title { color: #ef4444; font-size: 1.2em; margin: 0 0 12px 0; }
	.error-msg { color: #94a3b8; line-height: 1.6; }
	a { color: #38bdf8; }
	.actions { margin-top: 20px; }
	.btn { display: inline-block; padding: 8px 16px; background: #3b82f6; color: white; text-decoration: none; border-radius: 6px; margin-right: 8px; }
	.btn-outline { background: transparent; border: 1px solid #475569; color: #e2e8f0; }
</style></head>
<body>
	<h1>🔒 Authentication Error</h1>
	<div class="error-box">
		<p class="error-title">Login Failed</p>
		<p class="error-msg">%s</p>
	</div>
	<div class="actions">
		<a href="/login" class="btn">Try Again</a>
		<a href="/docs/guides/sso-setup" class="btn btn-outline">SSO Setup Guide</a>
	</div>
</body>
</html>`, html.EscapeString(message))
}

func (h *OIDCHandler) clearCookie(w http.ResponseWriter, name, path string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}
