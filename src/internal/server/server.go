package server

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/manager"
	"github.com/cainiaocome/docker-browser/src/internal/runtime"
	"github.com/cainiaocome/docker-browser/src/internal/store"
	"github.com/cainiaocome/docker-browser/src/internal/tickets"
	"github.com/cainiaocome/docker-browser/src/internal/wsproxy"
	"github.com/gorilla/websocket"
)

const Version = "0.1.0"
const SessionCookie = "browser_session"

//go:embed static/admin/index.html
var adminIndexHTML []byte

type Options struct {
	Runtime runtime.Runtime
	CDP     CDPClient
}

type Server struct {
	holder  *config.Holder
	env     config.Settings
	manager *manager.Manager
	cdp     CDPClient
	mux     *http.ServeMux
}

func New(env config.Settings, opts Options) *Server {
	holder := config.NewHolder(env)
	if overrides := config.LoadOverrides(env); len(overrides) > 0 {
		holder.Set(config.ApplyOverrides(env, overrides))
	}
	rt := opts.Runtime
	if rt == nil {
		rt = runtime.New(holder)
	}
	cdpClient := opts.CDP
	if cdpClient == nil {
		cdpClient = defaultCDPClient{}
	}
	s := &Server{
		holder:  holder,
		env:     env,
		manager: manager.NewWithRuntime(holder, rt),
		cdp:     cdpClient,
		mux:     http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) Manager() *manager.Manager {
	return s.manager
}

func (s *Server) Holder() *config.Holder {
	return s.holder
}

func (s *Server) Settings() config.Settings {
	return s.holder.Get()
}

func (s *Server) Startup() {
	settings := s.holder.Get()
	if settings.AdminToken == "dev-admin-token" {
		log.Printf("WARNING: BROWSER_ADMIN_TOKEN is using the insecure default; set a strong token before exposing the service.")
	}
	if settings.TicketSecretIsGenerated {
		log.Printf("WARNING: BROWSER_TICKET_SECRET is not set; using a random secret for this process. Existing CDP/session links will stop working after a restart.")
	}
	s.manager.Startup()
}

func (s *Server) RunReconcile(ctx context.Context) {
	for {
		interval := s.holder.Get().ReconcileIntervalSec
		if interval < 5 {
			interval = 5
		}
		timer := time.NewTimer(time.Duration(interval) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						log.Printf("Sandbox reconciliation failed: %v", recovered)
					}
				}()
				s.manager.Reconcile()
			}()
		}
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]interface{}{"detail": detail})
}

func (s *Server) handleServiceError(w http.ResponseWriter, err error) {
	var lifecycle *manager.LifecycleError
	if errors.As(err, &lifecycle) {
		writeError(w, lifecycle.StatusCode, lifecycle.Message)
		return
	}
	var runtimeErr *runtime.ErrorWithLogs
	if errors.As(err, &runtimeErr) {
		writeError(w, http.StatusBadGateway, runtimeErr.Message)
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		if authorization == "" || !strings.HasPrefix(strings.ToLower(authorization), "bearer ") {
			writeError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		provided := strings.TrimSpace(authorization[7:])
		expected := s.holder.Get().AdminToken
		if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			writeError(w, http.StatusUnauthorized, "invalid admin token")
			return
		}
		next(w, r)
	}
}

func (s *Server) api(pattern string, handler http.HandlerFunc) {
	s.mux.HandleFunc(pattern, s.withAuth(handler))
}

func firstCSV(value string) string {
	if index := strings.Index(value, ","); index >= 0 {
		value = value[:index]
	}
	return strings.TrimSpace(value)
}

func (s *Server) trustedProxy(remoteAddr string) bool {
	allowed := s.holder.Get().ForwardedAllowIPs
	if strings.TrimSpace(allowed) == "*" {
		return true
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	for _, entry := range strings.Split(allowed, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if entry == host {
			return true
		}
		if parsed := net.ParseIP(entry); parsed != nil && ip != nil && parsed.Equal(ip) {
			return true
		}
		if _, network, err := net.ParseCIDR(entry); err == nil && ip != nil && network.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) publicBaseURL(r *http.Request) string {
	settings := s.holder.Get()
	if settings.PublicURL != nil {
		return strings.TrimRight(*settings.PublicURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if s.trustedProxy(r.RemoteAddr) {
		if proto := firstCSV(r.Header.Get("X-Forwarded-Proto")); proto == "http" || proto == "https" {
			scheme = proto
		}
		if forwardedHost := firstCSV(r.Header.Get("X-Forwarded-Host")); forwardedHost != "" {
			host = forwardedHost
		}
	}
	return scheme + "://" + host
}

func (s *Server) wsBaseURL(r *http.Request) string {
	base := s.publicBaseURL(r)
	if strings.HasPrefix(base, "https://") {
		return "wss://" + strings.TrimPrefix(base, "https://")
	}
	if strings.HasPrefix(base, "http://") {
		return "ws://" + strings.TrimPrefix(base, "http://")
	}
	return base
}

func nonNilStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	return append([]string(nil), values...)
}

func (s *Server) settingsPayload() map[string]interface{} {
	settings := s.holder.Get()
	return map[string]interface{}{
		"app_name":                   settings.AppName,
		"default_url":                settings.DefaultURL,
		"default_width":              settings.DefaultWidth,
		"default_height":             settings.DefaultHeight,
		"default_locale":             settings.DefaultLocale,
		"default_timezone":           settings.DefaultTimezone,
		"dark_mode":                  settings.DarkMode,
		"runtime_gpu":                settings.RuntimeGPU,
		"extension_ids":              nonNilStrings(settings.ExtensionIDs),
		"ticket_ttl_sec":             settings.TicketTTLSec,
		"session_cookie_ttl_sec":     settings.SessionCookieTTLSec,
		"max_upload_bytes":           settings.MaxUploadBytes,
		"start_timeout_sec":          settings.StartTimeoutSec,
		"reconcile_interval_sec":     settings.ReconcileIntervalSec,
		"public_url":                 settings.PublicURL,
		"forwarded_allow_ips":        settings.ForwardedAllowIPs,
		"admin_token_default":        settings.AdminToken == "dev-admin-token",
		"ticket_secret_is_generated": settings.TicketSecretIsGenerated,
		"cdp_port":                   settings.CDPPort,
		"session_port":               settings.SessionPort,
		"vnc_port":                   settings.VNCPort,
	}
}

func editableValues(settings config.Settings) map[string]interface{} {
	values := map[string]interface{}{
		"public_url":             nil,
		"default_url":            settings.DefaultURL,
		"default_width":          settings.DefaultWidth,
		"default_height":         settings.DefaultHeight,
		"default_locale":         settings.DefaultLocale,
		"default_timezone":       nil,
		"dark_mode":              settings.DarkMode,
		"runtime_gpu":            settings.RuntimeGPU,
		"extension_ids":          nonNilStrings(settings.ExtensionIDs),
		"ticket_ttl_sec":         settings.TicketTTLSec,
		"session_cookie_ttl_sec": settings.SessionCookieTTLSec,
		"max_upload_bytes":       settings.MaxUploadBytes,
		"start_timeout_sec":      settings.StartTimeoutSec,
		"reconcile_interval_sec": settings.ReconcileIntervalSec,
	}
	if settings.PublicURL != nil {
		values["public_url"] = *settings.PublicURL
	}
	if settings.DefaultTimezone != nil {
		values["default_timezone"] = *settings.DefaultTimezone
	}
	return values
}

// ---------------------------------------------------------------------------
// routes
// ---------------------------------------------------------------------------

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /{$}", s.handleRoot)
	s.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	s.mux.HandleFunc("GET /admin", s.handleAdmin)
	s.mux.HandleFunc("GET /admin/{asset_path...}", s.handleAdmin)
	s.mux.HandleFunc("GET /docs", s.handleDocs)
	s.mux.HandleFunc("GET /openapi.json", s.handleOpenAPI)

	s.api("GET /api/info", s.handleInfo)
	s.api("GET /api/settings", s.handleGetSettings)
	s.api("PATCH /api/settings", s.handleUpdateSettings)
	s.api("POST /api/settings/reset", s.handleResetSettings)

	s.api("GET /api/sandboxes", s.handleListSandboxes)
	s.api("POST /api/sandboxes", s.handleCreateSandbox)
	s.api("GET /api/sandboxes/{ref}", s.handleGetSandbox)
	s.api("PATCH /api/sandboxes/{ref}", s.handleUpdateSandbox)
	s.api("DELETE /api/sandboxes/{ref}", s.handleDeleteSandbox)
	s.api("POST /api/sandboxes/{ref}/start", s.handleStartSandbox)
	s.api("POST /api/sandboxes/{ref}/stop", s.handleStopSandbox)
	s.api("POST /api/sandboxes/{ref}/restart", s.handleRestartSandbox)
	s.api("GET /api/sandboxes/{ref}/logs", s.handleLogs)

	s.api("GET /api/sandboxes/{ref}/browser/info", s.handleBrowserInfo)
	s.api("POST /api/sandboxes/{ref}/browser/navigate", s.handleNavigate)
	s.api("GET /api/sandboxes/{ref}/browser/screenshot", s.handleScreenshot)
	s.api("POST /api/sandboxes/{ref}/browser/actions", s.handleActions)
	s.api("POST /api/sandboxes/{ref}/browser/command", s.handleCommand)

	s.api("POST /api/sandboxes/{ref}/cdp/ticket", s.handleCDPTicket)
	s.api("POST /api/sandboxes/{ref}/session/ticket", s.handleSessionTicket)

	s.api("GET /api/sandboxes/{ref}/files", s.handleListFiles)
	s.api("PUT /api/sandboxes/{ref}/files/{file_path...}", s.handleUploadFile)
	s.api("GET /api/sandboxes/{ref}/files/{file_path...}", s.handleDownloadFile)
	s.api("DELETE /api/sandboxes/{ref}/files/{file_path...}", s.handleDeleteFile)

	s.mux.HandleFunc("GET /api/sandboxes/{ref}/cdp/browser", s.handleCDPWebSocket)
	s.mux.HandleFunc("GET /session/{ref}", s.handleSessionEntry)
	s.mux.HandleFunc("GET /session/{ref}/{$}", s.handleSessionEntry)
	s.mux.HandleFunc("GET /session/{ref}/websockify", s.handleSessionWebSocket)
	s.mux.HandleFunc("GET /session/{ref}/{asset_path...}", s.handleSessionAsset)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "ok",
		"service": "docker-browser",
		"version": Version,
	})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/admin", http.StatusFound)
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	asset := r.PathValue("asset_path")
	if asset != "" && asset != "index.html" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(adminIndexHTML)
}

func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<!doctype html>
<html><head><meta charset="utf-8"><title>Docker Browser API docs</title>
<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui.css"></head>
<body><div id="swagger-ui"></div>
<p style="font-family:system-ui,sans-serif;padding:16px">OpenAPI schema: <a href="/openapi.json">/openapi.json</a> · Dashboard: <a href="/admin">/admin</a></p>
<script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>window.onload = function () { SwaggerUIBundle({ url: "/openapi.json", dom_id: "#swagger-ui" }); };</script>
</body></html>`)
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	paths := []string{
		"/healthz", "/api/info", "/api/settings", "/api/settings/reset",
		"/api/sandboxes", "/api/sandboxes/{ref}", "/api/sandboxes/{ref}/start",
		"/api/sandboxes/{ref}/stop", "/api/sandboxes/{ref}/restart",
		"/api/sandboxes/{ref}/logs", "/api/sandboxes/{ref}/browser/info",
		"/api/sandboxes/{ref}/browser/navigate", "/api/sandboxes/{ref}/browser/screenshot",
		"/api/sandboxes/{ref}/browser/actions", "/api/sandboxes/{ref}/browser/command",
		"/api/sandboxes/{ref}/cdp/ticket", "/api/sandboxes/{ref}/session/ticket",
		"/api/sandboxes/{ref}/files", "/api/sandboxes/{ref}/files/{file_path}",
		"/session/{ref}",
	}
	pathMap := make(map[string]interface{}, len(paths))
	for _, path := range paths {
		pathMap[path] = map[string]interface{}{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"openapi": "3.1.0",
		"info": map[string]interface{}{
			"title":       "Docker Browser",
			"description": "Self-hosted Chromium sandbox for AI agents with live noVNC takeover.",
			"version":     Version,
		},
		"paths": pathMap,
	})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	settings := s.holder.Get()
	dockerOK, dockerError := s.manager.Runtime.Available()
	var dockerErr interface{}
	if dockerError != "" {
		dockerErr = dockerError
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"name":             settings.AppName,
		"version":          Version,
		"docker_available": dockerOK,
		"docker_error":     dockerErr,
		"runtime_image":    s.manager.Runtime.ResolveImage(),
		"runtime_network":  s.manager.Runtime.ResolveNetwork(),
		"data_dir":         settings.DataDir,
		"defaults": map[string]interface{}{
			"url":      settings.DefaultURL,
			"width":    settings.DefaultWidth,
			"height":   settings.DefaultHeight,
			"locale":   settings.DefaultLocale,
			"timezone": settings.DefaultTimezone,
		},
		"settings": s.settingsPayload(),
	})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"settings": s.settingsPayload()})
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid request body")
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		writeError(w, http.StatusUnprocessableEntity, "request body must be a JSON object")
		return
	}
	updates, err := config.ValidateOverrides(raw)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	current := s.holder.Get()
	overrides := config.LoadOverrides(current)
	for key, value := range updates {
		overrides[key] = value
	}
	effective := config.ApplyOverrides(current, overrides)
	if err := config.SaveOverrides(effective, overrides); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.holder.Set(effective)
	writeJSON(w, http.StatusOK, map[string]interface{}{"settings": s.settingsPayload()})
}

func (s *Server) handleResetSettings(w http.ResponseWriter, r *http.Request) {
	current := s.holder.Get()
	effective := config.ApplyOverrides(current, editableValues(s.env))
	if err := config.ClearOverrides(current); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.holder.Set(effective)
	writeJSON(w, http.StatusOK, map[string]interface{}{"settings": s.settingsPayload()})
}

func (s *Server) handleListSandboxes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"sandboxes": s.manager.Store.All()})
}

func (s *Server) handleCreateSandbox(w http.ResponseWriter, r *http.Request) {
	var req createSandboxRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	created, err := s.manager.Create(req.options())
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleGetSandbox(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	sandbox, ok := s.manager.Store.Get(ref)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("sandbox '%s' not found", ref))
		return
	}
	writeJSON(w, http.StatusOK, sandbox)
}

func (s *Server) handleUpdateSandbox(w http.ResponseWriter, r *http.Request) {
	var req updateSandboxRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	updated, err := s.manager.Update(r.PathValue("ref"), req.options())
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteSandbox(w http.ResponseWriter, r *http.Request) {
	if _, err := s.manager.Delete(r.PathValue("ref")); err != nil {
		s.handleServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStartSandbox(w http.ResponseWriter, r *http.Request) {
	sandbox, err := s.manager.Start(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandbox)
}

func (s *Server) handleStopSandbox(w http.ResponseWriter, r *http.Request) {
	sandbox, err := s.manager.Stop(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandbox)
}

func (s *Server) handleRestartSandbox(w http.ResponseWriter, r *http.Request) {
	sandbox, err := s.manager.Restart(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandbox)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	tail := 200
	if raw := r.URL.Query().Get("tail"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 2000 {
			writeError(w, http.StatusUnprocessableEntity, "tail must be between 1 and 2000")
			return
		}
		tail = parsed
	}
	logs, err := s.manager.Logs(r.PathValue("ref"), tail)
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"logs": logs})
}

func (s *Server) handleBrowserInfo(w http.ResponseWriter, r *http.Request) {
	info, err := s.manager.BrowserInfo(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func sandboxPort(sandbox store.Sandbox, fallback int) int {
	if sandbox.CDPPort != 0 {
		return sandbox.CDPPort
	}
	return fallback
}

func (s *Server) handleNavigate(w http.ResponseWriter, r *http.Request) {
	var req navigateRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	sandbox, err := s.manager.RequireRunning(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	result, err := s.cdp.Navigate(r.Context(), sandbox, sandboxPort(sandbox, s.holder.Get().CDPPort), req.URL)
	if err != nil {
		writeError(w, http.StatusBadGateway, "navigate failed: "+err.Error())
		return
	}
	_, _ = s.manager.Store.Update(sandbox.ID, map[string]interface{}{"last_active_at": store.UTCNow()})
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "result": result})
}

func (s *Server) parseScreenshotQuery(r *http.Request) (string, string, int, error) {
	query := r.URL.Query()
	screenshotType := query.Get("type")
	if screenshotType == "" {
		screenshotType = "page"
	}
	if screenshotType != "page" && screenshotType != "window" {
		return "", "", 0, errors.New("type must be page or window")
	}
	format := query.Get("format")
	if format == "" {
		format = "png"
	}
	if format != "png" && format != "jpeg" {
		return "", "", 0, errors.New("format must be png or jpeg")
	}
	quality := 80
	if raw := query.Get("quality"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			return "", "", 0, errors.New("quality must be between 1 and 100")
		}
		quality = parsed
	}
	return screenshotType, format, quality, nil
}

func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	screenshotType, format, quality, err := s.parseScreenshotQuery(r)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	sandbox, err := s.manager.RequireRunning(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	var image []byte
	mediaType := "image/png"
	if screenshotType == "window" {
		if format != "png" {
			writeError(w, http.StatusUnprocessableEntity, "window screenshots currently support png only")
			return
		}
		if sandbox.ContainerID == nil {
			writeError(w, http.StatusBadGateway, "screenshot failed: runtime container not found")
			return
		}
		image, err = s.manager.Runtime.WindowScreenshot(*sandbox.ContainerID)
		if err != nil {
			writeError(w, http.StatusBadGateway, "screenshot failed: "+err.Error())
			return
		}
		mediaType = "image/png"
	} else {
		image, err = s.cdp.PageScreenshot(r.Context(), sandbox, sandboxPort(sandbox, s.holder.Get().CDPPort), format, quality)
		if err != nil {
			writeError(w, http.StatusBadGateway, "screenshot failed: "+err.Error())
			return
		}
		mediaType = "image/" + format
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(image)
}

func (s *Server) handleActions(w http.ResponseWriter, r *http.Request) {
	var req actionsRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	sandbox, err := s.manager.RequireRunning(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	result, err := s.cdp.ExecuteActions(r.Context(), sandbox, sandboxPort(sandbox, s.holder.Get().CDPPort), req.Actions, req.ContinueOnError)
	if err != nil {
		writeError(w, http.StatusBadGateway, "browser actions failed: "+err.Error())
		return
	}
	_, _ = s.manager.Store.Update(sandbox.ID, map[string]interface{}{"last_active_at": store.UTCNow()})
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleCommand(w http.ResponseWriter, r *http.Request) {
	var req commandRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if req.Params == nil {
		req.Params = map[string]interface{}{}
	}
	sandbox, err := s.manager.RequireRunning(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	result, err := s.cdp.RawCommand(r.Context(), sandbox, sandboxPort(sandbox, s.holder.Get().CDPPort), req.Method, req.Params)
	if err != nil {
		writeError(w, http.StatusBadGateway, "browser command failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"result": result})
}

func (s *Server) handleCDPTicket(w http.ResponseWriter, r *http.Request) {
	var req cdpTicketRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	sandbox, err := s.manager.RequireRunning(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	settings := s.holder.Get()
	ttl := settings.TicketTTLSec
	if req.TTLSec != nil {
		ttl = *req.TTLSec
	}
	ticket, expiresAt := tickets.IssueTicket(settings.TicketSecret, sandbox.ID, "cdp", ttl, "admin")
	cdpURL := fmt.Sprintf("%s/api/sandboxes/%s/cdp/browser?ticket=%s",
		s.wsBaseURL(r), sandbox.ID, url.QueryEscape(ticket))
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandbox_id": sandbox.ID,
		"ticket":     ticket,
		"cdp_url":    cdpURL,
		"expires_at": expiresAt,
	})
}

func (s *Server) handleSessionTicket(w http.ResponseWriter, r *http.Request) {
	var req sessionTicketRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	sandbox, err := s.manager.RequireRunning(r.PathValue("ref"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	settings := s.holder.Get()
	ttl := 120
	if req.TTLSec != nil {
		ttl = *req.TTLSec
	}
	ticket, expiresAt := tickets.IssueTicket(settings.TicketSecret, sandbox.ID, "session", ttl, "admin")
	sessionURL := fmt.Sprintf("%s/session/%s?ticket=%s",
		s.publicBaseURL(r), sandbox.ID, url.QueryEscape(ticket))
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandbox_id":  sandbox.ID,
		"ticket":      ticket,
		"session_url": sessionURL,
		"expires_at":  expiresAt,
	})
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	entries, err := s.manager.ListFiles(r.PathValue("ref"), path)
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"path": path, "entries": entries})
}

func (s *Server) handleUploadFile(w http.ResponseWriter, r *http.Request) {
	settings := s.holder.Get()
	limit := int64(settings.MaxUploadBytes)
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if int64(len(data)) > limit {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file exceeds the %d byte upload limit", settings.MaxUploadBytes))
		return
	}
	result, err := s.manager.WriteFile(r.PathValue("ref"), r.PathValue("file_path"), data)
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	target, _, err := s.manager.FilePath(r.PathValue("ref"), r.PathValue("file_path"))
	if err != nil {
		s.handleServiceError(w, err)
		return
	}
	file, err := os.Open(target)
	if err != nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(target)})
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	http.ServeContent(w, r, filepath.Base(target), info.ModTime(), file)
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	if err := s.manager.DeleteFile(r.PathValue("ref"), r.PathValue("file_path")); err != nil {
		s.handleServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// live view / session proxy
// ---------------------------------------------------------------------------

func (s *Server) setSessionCookie(w http.ResponseWriter, sandboxID string, secure bool) {
	settings := s.holder.Get()
	token, _ := tickets.IssueTicket(settings.TicketSecret, sandboxID, "session_cookie", settings.SessionCookieTTLSec, "admin")
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    token,
		Path:     "/session/" + sandboxID,
		MaxAge:   settings.SessionCookieTTLSec,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleSessionEntry(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	sandbox, ok := s.manager.Store.Get(ref)
	if !ok {
		writeError(w, http.StatusNotFound, "sandbox not found")
		return
	}
	ticket := r.URL.Query().Get("ticket")
	settings := s.holder.Get()
	if _, err := tickets.VerifyTicket(settings.TicketSecret, ticket, sandbox.ID, "session"); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	secure := r.TLS != nil || (settings.PublicURL != nil && strings.HasPrefix(*settings.PublicURL, "https://"))
	target := fmt.Sprintf(
		"/session/%s/vnc.html?autoconnect=true&resize=scale&reconnect=true&reconnect_delay=1500&path=session/%s/websockify&bell=off",
		sandbox.ID, sandbox.ID,
	)
	s.setSessionCookie(w, sandbox.ID, secure)
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) validateSessionCookie(ref, cookieToken string) (store.Sandbox, int, string) {
	sandbox, ok := s.manager.Store.Get(ref)
	if !ok {
		return store.Sandbox{}, http.StatusNotFound, "sandbox not found"
	}
	settings := s.holder.Get()
	if _, err := tickets.VerifyTicket(settings.TicketSecret, cookieToken, sandbox.ID, "session_cookie"); err != nil {
		return store.Sandbox{}, http.StatusUnauthorized, err.Error()
	}
	if sandbox.Status != "running" || sandbox.Host == nil || *sandbox.Host == "" {
		return store.Sandbox{}, http.StatusConflict, "sandbox is not running"
	}
	return sandbox, 0, ""
}

func (s *Server) handleSessionAsset(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(SessionCookie)
	cookieValue := ""
	if err == nil {
		cookieValue = cookie.Value
	}
	sandbox, status, detail := s.validateSessionCookie(r.PathValue("ref"), cookieValue)
	if status != 0 {
		writeError(w, status, detail)
		return
	}
	settings := s.holder.Get()
	sessionPort := sandbox.SessionPort
	if sessionPort == 0 {
		sessionPort = settings.SessionPort
	}
	host := ""
	if sandbox.Host != nil {
		host = *sandbox.Host
	}
	assetPath := strings.TrimLeft(r.PathValue("asset_path"), "/")
	upstreamURL := fmt.Sprintf("http://%s:%d/%s", host, sessionPort, assetPath)
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	resp, err := client.Get(upstreamURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, "session proxy unavailable")
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "session proxy unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func upgradeAndClose(w http.ResponseWriter, r *http.Request, code int, reason string) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(2*time.Second))
	_ = conn.Close()
}

func (s *Server) handleSessionWebSocket(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(SessionCookie)
	cookieValue := ""
	if err == nil {
		cookieValue = cookie.Value
	}
	sandbox, status, detail := s.validateSessionCookie(r.PathValue("ref"), cookieValue)
	if status != 0 {
		upgradeAndClose(w, r, 4401, detail)
		return
	}
	settings := s.holder.Get()
	sessionPort := sandbox.SessionPort
	if sessionPort == 0 {
		sessionPort = settings.SessionPort
	}
	host := ""
	if sandbox.Host != nil {
		host = *sandbox.Host
	}
	upstreamURL := fmt.Sprintf("ws://%s:%d/websockify", host, sessionPort)
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	wsproxy.Proxy(conn, upstreamURL, wsproxy.DefaultMaxSize)
}

func (s *Server) handleCDPWebSocket(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	sandbox, ok := s.manager.Store.Get(ref)
	if !ok {
		upgradeAndClose(w, r, 4404, "sandbox not found")
		return
	}
	settings := s.holder.Get()
	ticket := r.URL.Query().Get("ticket")
	if _, err := tickets.VerifyTicket(settings.TicketSecret, ticket, sandbox.ID, "cdp"); err != nil {
		upgradeAndClose(w, r, 4401, err.Error())
		return
	}
	if sandbox.Status != "running" || sandbox.Host == nil || *sandbox.Host == "" {
		upgradeAndClose(w, r, 4409, "sandbox is not running")
		return
	}
	upstreamURL, err := s.cdp.BrowserWSURL(r.Context(), sandbox, sandboxPort(sandbox, settings.CDPPort))
	if err != nil {
		log.Printf("Unable to resolve CDP URL for %s: %v", sandbox.ID, err)
		upgradeAndClose(w, r, 1011, "browser unavailable")
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	wsproxy.Proxy(conn, upstreamURL, wsproxy.DefaultMaxSize)
}
