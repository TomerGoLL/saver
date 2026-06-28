package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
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
	WriteArchive(*registry.Archive, io.Writer) error
}

type Handler struct {
	registry Registry
	jobs     *download.Store
	logger   *slog.Logger
}

func New(registryClient Registry, jobs *download.Store, logger *slog.Logger) http.Handler {
	h := &Handler{registry: registryClient, jobs: jobs, logger: logger}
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
		if strings.HasPrefix(r.URL.Path, "/api/") || isHTMX(r) {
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
		writeErrorPage(w, http.StatusNotFound, "The requested API endpoint does not exist.")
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
		writeFragment(w, http.StatusForbidden, errorFragment(originErrorMessage(r)))
		return
	}
	if err := parseForm(w, r); err != nil {
		writeFragment(w, http.StatusOK, errorFragment(err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	result, err := h.registry.Inspect(ctx, r.FormValue("reference"), authFromForm(r))
	if err != nil {
		writeFragment(w, http.StatusOK, errorFragment(h.registryMessage(err, ctx)))
		return
	}
	writeFragment(w, http.StatusOK, h.platformPanel(result))
}

func (h *Handler) platformOptions(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeFragment(w, http.StatusForbidden, errorFragment(originErrorMessage(r)))
		return
	}
	if err := parseForm(w, r); err != nil {
		writeFragment(w, http.StatusOK, errorFragment(err.Error()))
		return
	}
	platforms, err := decodePlatforms(r.FormValue("platforms"))
	if err != nil {
		writeFragment(w, http.StatusOK, errorFragment("Inspect the image again before choosing a platform."))
		return
	}
	writeFragment(w, http.StatusOK, architectureField(platforms, r.FormValue("os"), ""))
}

func (h *Handler) createDownload(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeErrorPage(w, http.StatusForbidden, originErrorMessage(r))
		return
	}
	if err := parseForm(w, r); err != nil {
		writeErrorPage(w, http.StatusBadRequest, err.Error())
		return
	}
	selected, err := decodePlatform(r.FormValue("platform"))
	if err != nil {
		writeErrorPage(w, http.StatusUnprocessableEntity, "Choose an operating system and CPU architecture before downloading.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	prepared, err := h.registry.Prepare(ctx, registry.PrepareRequest{
		Reference:      r.FormValue("reference"),
		RootDigest:     r.FormValue("rootDigest"),
		ManifestDigest: selected.ManifestDigest,
		Platform:       selected,
		Auth:           authFromForm(r),
	})
	if err != nil {
		writeErrorPage(w, statusForRegistryError(err, ctx), h.registryMessage(err, ctx))
		return
	}
	token, _, err := h.jobs.Create(prepared)
	if err != nil {
		h.logger.Error("failed to create download job", "error", err)
		writeErrorPage(w, http.StatusInternalServerError, "The download could not be prepared.")
		return
	}
	http.Redirect(w, r, "/downloads/"+url.PathEscape(token), http.StatusSeeOther)
}

func (h *Handler) streamDownload(w http.ResponseWriter, r *http.Request) {
	job, err := h.jobs.Claim(r.PathValue("token"))
	if err != nil {
		writeErrorPage(w, http.StatusGone, "The download link was already used or has expired.")
		return
	}
	release, err := h.jobs.Acquire()
	if err != nil {
		writeErrorPage(w, http.StatusTooManyRequests, "Two downloads are already active. Try again when one completes.")
		return
	}
	defer release()

	archive, err := h.registry.Open(r.Context(), job.Prepared)
	if err != nil {
		writeErrorPage(w, statusForRegistryError(err, r.Context()), h.registryMessage(err, r.Context()))
		return
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": job.Prepared.Filename})
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", disposition)
	if archive.Size > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", archive.Size))
	}
	w.WriteHeader(http.StatusOK)
	if err := h.registry.WriteArchive(archive, w); err != nil {
		h.logger.Warn("archive stream ended before completion", "error", err)
	}
}

func (h *Handler) platformPanel(result *registry.Inspection) string {
	platforms := result.Platforms
	selectedOS := ""
	selectedPlatform := ""
	if len(platforms) == 1 {
		selectedOS = platforms[0].OS
		selectedPlatform = encodePlatform(platforms[0])
	}

	var b strings.Builder
	// language=HTML
	fmt.Fprintf(&b, htmlFragment(`
<div class="platform-result">
  <input type="hidden" name="rootDigest" value="%s">
  <input type="hidden" name="mediaType" value="%s">
  <input type="hidden" name="platforms" value="%s">

  <div class="image-meta">
    <div class="meta-row">
      <span>Image</span>
      <strong title="%s">%s</strong>
    </div>
    <div class="meta-row">
      <span>Digest</span>
      <code title="%s">%s</code>
    </div>
    <div class="meta-row">
      <span>Type</span>
      <code title="%s">%s</code>
    </div>
  </div>

  <div class="selector-grid">
    <div>
      <label for="os">Operating system</label>
      <select id="os" name="os" hx-post="/platform-options" hx-include="#image-form" hx-target="#architecture-field" hx-swap="innerHTML">
`),
		htmlAttr(result.RootDigest),
		htmlAttr(result.MediaType),
		htmlAttr(encodePlatforms(platforms)),
		htmlAttr(result.Reference),
		htmlText(result.Reference),
		htmlAttr(result.RootDigest),
		htmlText(shortDigest(result.RootDigest)),
		htmlAttr(result.MediaType),
		htmlText(shortMediaType(result.MediaType)),
	)
	if selectedOS == "" {
		// language=HTML
		b.WriteString(htmlFragment(`<option value="">Choose OS</option>`))
	}
	for _, os := range uniqueOS(platforms) {
		selected := ""
		if os == selectedOS {
			selected = ` selected`
		}
		// language=HTML
		fmt.Fprintf(&b, htmlFragment(`<option value="%s"%s>%s</option>`), htmlAttr(os), selected, htmlText(os))
	}
	// language=HTML
	b.WriteString(htmlFragment(`
      </select>
    </div>
    <div id="architecture-field">
`))
	b.WriteString(architectureField(platforms, selectedOS, selectedPlatform))
	// language=HTML
	b.WriteString(htmlFragment(`
    </div>
  </div>
  <button class="primary" type="submit" formaction="/downloads" formmethod="post" data-download-button disabled>Download .tar</button>
</div>
`))
	return b.String()
}

func architectureField(platforms []registry.Platform, selectedOS, selectedPlatform string) string {
	var b strings.Builder
	disabled := ""
	if selectedOS == "" {
		disabled = " disabled"
	}
	// language=HTML
	fmt.Fprintf(&b, htmlFragment(`
<label for="platform">CPU architecture</label>
<select id="platform" name="platform"%s>
  <option value="">Choose architecture</option>
`), disabled)
	for _, platform := range platforms {
		if platform.OS != selectedOS {
			continue
		}
		value := encodePlatform(platform)
		selected := ""
		if value == selectedPlatform {
			selected = ` selected`
		}
		// language=HTML
		fmt.Fprintf(&b, htmlFragment(`<option value="%s"%s>%s</option>`), htmlAttr(value), selected, htmlText(platformLabel(platform)))
	}
	// language=HTML
	b.WriteString(htmlFragment(`
</select>
`))
	return b.String()
}

func errorFragment(message string) string {
	// language=HTML
	return fmt.Sprintf(htmlFragment(`
<div class="error" role="alert">
  %s
</div>
`), htmlText(message))
}

func writeErrorPage(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	// language=HTML
	_, _ = fmt.Fprintf(w, htmlFragment(`<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width,initial-scale=1">
    <title>Image Saver</title>
    <link rel="stylesheet" href="/assets/app.css">
  </head>
  <body>
    <main class="error-page">
      <div class="error" role="alert">
        %s
      </div>
      <p>
        <a href="/">Back to Image Saver</a>
      </p>
    </main>
  </body>
</html>
`), htmlText(message))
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
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if origin == "null" {
		return isLocalHost(hostWithoutPort(r.Host))
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	if parsed.Host == r.Host {
		return true
	}
	return isLocalHost(hostWithoutPort(parsed.Host)) && isLocalHost(hostWithoutPort(r.Host))
}

func originErrorMessage(r *http.Request) string {
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = "(none)"
	}
	return fmt.Sprintf("The request origin is not allowed. Origin: %s. Host: %s.", origin, r.Host)
}

func hostWithoutPort(value string) string {
	host, _, err := net.SplitHostPort(value)
	if err == nil {
		return strings.Trim(host, "[]")
	}
	if strings.Count(value, ":") > 1 {
		return strings.Trim(value, "[]")
	}
	host, _, found := strings.Cut(value, ":")
	if found {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(value, "[]")
}

func isLocalHost(host string) bool {
	host = strings.Trim(strings.ToLower(host), ".")
	if host == "localhost" || host == "0.0.0.0" || host == "::" || host == "::1" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isHTMX(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("HX-Request"), "true")
}

func htmlText(value string) string {
	return stdhtml.EscapeString(value)
}

func htmlAttr(value string) string {
	return stdhtml.EscapeString(value)
}

func htmlFragment(value string) string {
	return value
}
