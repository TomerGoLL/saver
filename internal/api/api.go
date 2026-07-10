package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"saver/internal/download"
	"saver/internal/registry"
	"saver/web"
)

const maxRequestBytes = 64 << 10

type Registry interface {
	Inspect(context.Context, string, registry.Auth) (*registry.Inspection, error)
	Prepare(context.Context, registry.PrepareRequest) (*registry.PreparedDownload, error)
	Open(context.Context, *registry.PreparedDownload) (*registry.Archive, error)
	WriteArchive(context.Context, *registry.Archive, io.Writer) error
}

type Config struct {
	RegistryTimeout time.Duration
	DownloadTimeout time.Duration
}

func DefaultConfig() Config {
	return Config{RegistryTimeout: 30 * time.Second, DownloadTimeout: time.Hour}
}

type Handler struct {
	registry Registry
	jobs     *download.Store
	logger   *slog.Logger
	config   Config
}

func New(registryClient Registry, jobs *download.Store, logger *slog.Logger, config Config) http.Handler {
	defaults := DefaultConfig()
	if config.RegistryTimeout <= 0 {
		config.RegistryTimeout = defaults.RegistryTimeout
	}
	if config.DownloadTimeout <= 0 {
		config.DownloadTimeout = defaults.DownloadTimeout
	}
	h := &Handler{registry: registryClient, jobs: jobs, logger: logger, config: config}
	return h.securityHeaders(h.routes())
}

func (h *Handler) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", h.health)
	mux.HandleFunc("POST /inspect", h.inspect)
	mux.HandleFunc("POST /platform-options", h.platformOptions)
	mux.HandleFunc("POST /downloads", h.createDownload)
	mux.HandleFunc("GET /downloads/{token}", h.streamDownload)
	mux.HandleFunc("GET /", h.static)
	return mux
}

func (h *Handler) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		if r.Method != http.MethodGet || strings.HasPrefix(r.URL.Path, "/api/") ||
			strings.HasPrefix(r.URL.Path, "/downloads/") || isHTMX(r) {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) static(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		h.writeErrorPage(w, http.StatusNotFound, "The requested API endpoint does not exist.")
		return
	}

	switch {
	case r.URL.Path == "/":
		h.serveEmbedded(w, "index.html", "text/html; charset=utf-8")
	case r.URL.Path == "/favicon.svg":
		h.serveEmbedded(w, "assets/favicon.svg", "image/svg+xml")
	case strings.HasPrefix(r.URL.Path, "/assets/"):
		name := path.Base(r.URL.Path)
		switch name {
		case "app.css":
			h.serveEmbedded(w, "assets/app.css", "text/css; charset=utf-8")
		case "app.js":
			h.serveEmbedded(w, "assets/app.js", "text/javascript; charset=utf-8")
		case "htmx.min.js":
			h.serveEmbedded(w, "assets/htmx.min.js", "text/javascript; charset=utf-8")
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) serveEmbedded(w http.ResponseWriter, name, contentType string) {
	data, err := fs.ReadFile(web.Assets, name)
	if err != nil {
		h.logger.Warn("embedded asset is missing", "asset", name, "error", err)
		http.Error(w, "Frontend asset is missing from the embedded web directory.", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (h *Handler) inspect(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		h.writeInlineError(w, http.StatusForbidden, originErrorMessage(r))
		return
	}
	if err := parseForm(w, r); err != nil {
		h.writeInlineError(w, http.StatusOK, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.config.RegistryTimeout)
	defer cancel()
	result, err := h.registry.Inspect(ctx, r.FormValue("reference"), authFromForm(r))
	if err != nil {
		h.writeInlineError(w, http.StatusOK, h.registryMessage(err, ctx))
		return
	}
	fragment, err := renderPlatformPanel(result)
	if err != nil {
		h.templateError(w, err)
		return
	}
	writeFragment(w, http.StatusOK, fragment)
}

func (h *Handler) platformOptions(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		h.writeInlineError(w, http.StatusForbidden, originErrorMessage(r))
		return
	}
	if err := parseForm(w, r); err != nil {
		h.writeInlineError(w, http.StatusOK, err.Error())
		return
	}
	platforms, err := decodePlatforms(r.FormValue("platforms"))
	if err != nil {
		h.writeInlineError(w, http.StatusOK, "Inspect the image again before choosing a platform.")
		return
	}
	fragment, err := renderArchitecture(platforms, r.FormValue("os"), "")
	if err != nil {
		h.templateError(w, err)
		return
	}
	writeFragment(w, http.StatusOK, fragment)
}

func (h *Handler) createDownload(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		h.writeErrorPage(w, http.StatusForbidden, originErrorMessage(r))
		return
	}
	if err := parseForm(w, r); err != nil {
		h.writeErrorPage(w, http.StatusBadRequest, err.Error())
		return
	}
	selected, err := decodePlatform(r.FormValue("platform"))
	if err != nil {
		h.writeErrorPage(w, http.StatusUnprocessableEntity, "Choose an operating system and CPU architecture before downloading.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.config.RegistryTimeout)
	defer cancel()
	prepared, err := h.registry.Prepare(ctx, registry.PrepareRequest{
		Reference:      r.FormValue("reference"),
		RootDigest:     r.FormValue("rootDigest"),
		ManifestDigest: selected.ManifestDigest,
		Platform:       selected,
		Auth:           authFromForm(r),
	})
	if err != nil {
		h.writeErrorPage(w, statusForRegistryError(err, ctx), h.registryMessage(err, ctx))
		return
	}
	token, _, err := h.jobs.Create(prepared)
	if err != nil {
		h.logger.Error("failed to create download job", "error", err)
		h.writeErrorPage(w, http.StatusInternalServerError, "The download could not be prepared.")
		return
	}
	http.Redirect(w, r, "/downloads/"+url.PathEscape(token), http.StatusSeeOther)
}

func (h *Handler) streamDownload(w http.ResponseWriter, r *http.Request) {
	release, err := h.jobs.Acquire()
	if err != nil {
		w.Header().Set("Retry-After", "2")
		h.writeErrorPage(w, http.StatusTooManyRequests, "The maximum number of downloads is already active. Try again when one completes.")
		return
	}
	defer release()
	job, err := h.jobs.Claim(r.PathValue("token"))
	if err != nil {
		h.writeErrorPage(w, http.StatusGone, "The download link was already used or has expired.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.config.DownloadTimeout)
	defer cancel()
	if deadline, ok := ctx.Deadline(); ok {
		if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
			h.logger.Warn("failed to set archive write deadline", "error", err)
		}
	}
	started := time.Now()

	archive, err := h.registry.Open(ctx, job.Prepared)
	if err != nil {
		h.writeErrorPage(w, statusForRegistryError(err, ctx), h.registryMessage(err, ctx))
		return
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": job.Prepared.Filename})
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", disposition)
	if archive.Size > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", archive.Size))
	}
	w.WriteHeader(http.StatusOK)
	if err := h.registry.WriteArchive(ctx, archive, w); err != nil {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			h.logger.Warn("archive stream timed out", "duration", time.Since(started), "error", err)
		case errors.Is(ctx.Err(), context.Canceled):
			h.logger.Info("archive stream canceled", "duration", time.Since(started))
		default:
			h.logger.Warn("archive stream ended before completion", "duration", time.Since(started), "error", err)
		}
		return
	}
	h.logger.Info("archive stream completed", "duration", time.Since(started), "bytes", archive.Size)
}

func (h *Handler) registryMessage(err error, ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "The registry did not respond before the request timed out."
	}
	switch {
	case registry.IsKind(err, registry.ErrorInvalidReference):
		return err.Error()
	case registry.IsKind(err, registry.ErrorInvalidAuth):
		return err.Error()
	case registry.IsKind(err, registry.ErrorUnauthorized):
		return err.Error()
	case registry.IsKind(err, registry.ErrorForbidden):
		return err.Error()
	case registry.IsKind(err, registry.ErrorNotFound):
		return err.Error()
	case registry.IsKind(err, registry.ErrorUnsupported):
		return err.Error()
	case registry.IsKind(err, registry.ErrorPlatform):
		return err.Error()
	case registry.IsKind(err, registry.ErrorRateLimited):
		return err.Error()
	default:
		h.logger.Warn("registry request failed", "error", err)
		return "The registry request failed."
	}
}

func statusForRegistryError(err error, ctx context.Context) int {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	switch {
	case registry.IsKind(err, registry.ErrorInvalidReference), registry.IsKind(err, registry.ErrorInvalidAuth):
		return http.StatusBadRequest
	case registry.IsKind(err, registry.ErrorUnauthorized):
		return http.StatusUnauthorized
	case registry.IsKind(err, registry.ErrorForbidden):
		return http.StatusForbidden
	case registry.IsKind(err, registry.ErrorNotFound):
		return http.StatusNotFound
	case registry.IsKind(err, registry.ErrorUnsupported), registry.IsKind(err, registry.ErrorPlatform):
		return http.StatusUnprocessableEntity
	case registry.IsKind(err, registry.ErrorRateLimited):
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

func parseForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if err := r.ParseForm(); err != nil {
		return fmt.Errorf("invalid form request: %w", err)
	}
	return nil
}

func authFromForm(r *http.Request) registry.Auth {
	switch r.FormValue("authMode") {
	case "basic":
		return registry.Auth{Mode: "basic", Username: r.FormValue("username"), Secret: r.FormValue("secret")}
	case "bearer":
		return registry.Auth{Mode: "bearer", Token: r.FormValue("token")}
	default:
		return registry.Auth{Mode: "anonymous"}
	}
}

func encodePlatforms(platforms []registry.Platform) string {
	payload, _ := json.Marshal(platforms)
	return base64.RawURLEncoding.EncodeToString(payload)
}

func decodePlatforms(value string) ([]registry.Platform, error) {
	payload, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return nil, err
	}
	var platforms []registry.Platform
	if err := json.Unmarshal(payload, &platforms); err != nil {
		return nil, err
	}
	return platforms, nil
}

func encodePlatform(platform registry.Platform) string {
	payload, _ := json.Marshal(platform)
	return base64.RawURLEncoding.EncodeToString(payload)
}

func decodePlatform(value string) (registry.Platform, error) {
	payload, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return registry.Platform{}, err
	}
	var platform registry.Platform
	if err := json.Unmarshal(payload, &platform); err != nil {
		return registry.Platform{}, err
	}
	if platform.OS == "" || platform.Architecture == "" || platform.ManifestDigest == "" {
		return registry.Platform{}, errors.New("invalid platform")
	}
	return platform, nil
}

func uniqueOS(platforms []registry.Platform) []string {
	seen := map[string]bool{}
	var values []string
	for _, platform := range platforms {
		if platform.OS == "" || seen[platform.OS] {
			continue
		}
		seen[platform.OS] = true
		values = append(values, platform.OS)
	}
	sort.Strings(values)
	return values
}

func platformLabel(platform registry.Platform) string {
	arch := platform.Architecture
	if platform.Variant != "" {
		arch += "/" + platform.Variant
	}
	if platform.OSVersion != "" {
		arch += " · " + platform.OSVersion
	}
	return arch
}

func shortDigest(digest string) string {
	if len(digest) <= 26 {
		return digest
	}
	return digest[:19] + "…" + digest[len(digest)-7:]
}

func shortMediaType(mediaType string) string {
	mediaType = strings.TrimPrefix(mediaType, "application/vnd.")
	mediaType = strings.TrimSuffix(mediaType, ".v1+json")
	mediaType = strings.TrimSuffix(mediaType, ".v2+json")
	return mediaType
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeFragment(w http.ResponseWriter, status int, fragment string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, fragment)
}

func sameOrigin(r *http.Request) bool {
	requestScheme := "http"
	if r.TLS != nil {
		requestScheme = "https"
	}
	requestHost, requestPort, ok := normalizedHostPort(r.Host, requestScheme)
	if !ok || !isLocalHost(requestHost) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if origin == "null" {
		// Some local browser contexts serialize a legitimate form origin as
		// "null". The request is still constrained to a loopback Host above,
		// and cross-site browser requests have already been rejected.
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Scheme != requestScheme || parsed.User != nil || parsed.Path != "" ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	originHost, originPort, ok := normalizedHostPort(parsed.Host, parsed.Scheme)
	return ok && isLocalHost(originHost) && originPort == requestPort
}

func originErrorMessage(r *http.Request) string {
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = "(none)"
	}
	return fmt.Sprintf("The request origin is not allowed. Origin: %s. Host: %s.", origin, r.Host)
}

func normalizedHostPort(value, scheme string) (string, string, bool) {
	parsed, err := url.Parse(scheme + "://" + value)
	if err != nil || parsed.Host != value || parsed.User != nil {
		return "", "", false
	}
	host := strings.Trim(strings.ToLower(parsed.Hostname()), ".")
	if host == "" {
		return "", "", false
	}
	port := parsed.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", "", false
	}
	return host, strconv.Itoa(number), true
}

func isLocalHost(host string) bool {
	host = strings.Trim(strings.ToLower(host), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isHTMX(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("HX-Request"), "true")
}
