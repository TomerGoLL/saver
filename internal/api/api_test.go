package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"saver/internal/download"
	"saver/internal/registry"
)

func TestHealthHomeAndSecurityHeaders(t *testing.T) {
	handler := testHandler(&fakeRegistry{})

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if health.Code != http.StatusOK || health.Body.String() != "{\"status\":\"ok\"}\n" {
		t.Fatalf("health response = %d %s", health.Code, health.Body.String())
	}
	if health.Header().Get("Cache-Control") != "no-store" || health.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("security headers missing: %#v", health.Header())
	}

	home := httptest.NewRecorder()
	handler.ServeHTTP(home, httptest.NewRequest(http.MethodGet, "/", nil))
	if home.Code != http.StatusOK || !strings.Contains(home.Body.String(), "Image Saver") ||
		!strings.Contains(home.Body.String(), "hx-post=\"/inspect\"") ||
		!strings.Contains(home.Body.String(), `{"includeIndicatorStyles":false}`) ||
		!strings.Contains(home.Body.String(), `id="platform-options-form"`) {
		t.Fatalf("home response = %d %s", home.Code, home.Body.String())
	}

	script := httptest.NewRecorder()
	handler.ServeHTTP(script, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if script.Code != http.StatusOK || !strings.Contains(script.Body.String(), "toggleAttribute('disabled'") ||
		!strings.Contains(script.Body.String(), "resetPlatformPanel") || !strings.Contains(script.Body.String(), "#reference") {
		t.Fatalf("frontend script does not contain credential and stale-state safeguards: %d %s", script.Code, script.Body.String())
	}
}

func TestInspectValidatesOriginAndReturnsPlatformFragment(t *testing.T) {
	fake := &fakeRegistry{inspection: &registry.Inspection{
		Reference:  "index.docker.io/library/ubuntu:24.04",
		RootDigest: "sha256:root",
		MediaType:  "application/vnd.oci.image.index.v1+json",
		Platforms: []registry.Platform{
			{OS: "linux", Architecture: "amd64", ManifestDigest: "sha256:amd64"},
			{OS: "linux", Architecture: "arm64", Variant: "v8", ManifestDigest: "sha256:arm64"},
		},
	}}
	handler := testHandler(fake)

	blocked := httptest.NewRequest(http.MethodPost, "/inspect", strings.NewReader("reference=ubuntu%3A24.04&authMode=anonymous"))
	blocked.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	blocked.Header.Set("Origin", "https://attacker.example")
	blockedResponse := httptest.NewRecorder()
	handler.ServeHTTP(blockedResponse, blocked)
	if blockedResponse.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d", blockedResponse.Code)
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, formRequest(http.MethodPost, "/inspect", url.Values{
		"reference": {"ubuntu:24.04"},
		"authMode":  {"anonymous"},
	}))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Operating system") || !strings.Contains(response.Body.String(), "platforms") {
		t.Fatalf("inspect response = %d %s", response.Code, response.Body.String())
	}
	if fake.inspectedReference != "ubuntu:24.04" {
		t.Fatalf("inspected reference = %q", fake.inspectedReference)
	}
}

func TestSameOriginAllowsLocalAliases(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		origin string
		allow  bool
	}{
		{name: "exact", host: "127.0.0.1:8080", origin: "http://127.0.0.1:8080", allow: true},
		{name: "localhost to ipv4", host: "127.0.0.1:8080", origin: "http://localhost:8080", allow: true},
		{name: "ipv4 to localhost", host: "localhost:8080", origin: "http://127.0.0.1:8080", allow: true},
		{name: "ipv6 loopback", host: "[::1]:8080", origin: "http://localhost:8080", allow: true},
		{name: "different loopback port", host: "127.0.0.1:8080", origin: "http://localhost:5173", allow: false},
		{name: "null origin to local app", host: "127.0.0.1:8080", origin: "null", allow: true},
		{name: "null origin to localhost", host: "localhost:8080", origin: "null", allow: true},
		{name: "null origin to external host", host: "example.com", origin: "null", allow: false},
		{name: "external", host: "127.0.0.1:8080", origin: "https://attacker.example", allow: false},
		{name: "external exact host", host: "attacker.example", origin: "http://attacker.example", allow: false},
		{name: "wildcard ipv4 host", host: "0.0.0.0:8080", origin: "http://0.0.0.0:8080", allow: false},
		{name: "wildcard ipv6 host", host: "[::]:8080", origin: "http://[::]:8080", allow: false},
		{name: "origin with path", host: "127.0.0.1:8080", origin: "http://localhost:8080/path", allow: false},
		{name: "scheme mismatch", host: "127.0.0.1:8080", origin: "https://localhost:8080", allow: false},
		{name: "command line client", host: "127.0.0.1:8080", origin: "", allow: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/downloads", nil)
			request.Host = test.host
			request.Header.Set("Origin", test.origin)
			if sameOrigin(request) != test.allow {
				t.Fatalf("sameOrigin(%q, %q) = %v", test.host, test.origin, !test.allow)
			}
		})
	}
}

func TestSameOriginRejectsCrossSiteFetchMetadata(t *testing.T) {
	for _, origin := range []string{"", "null", "http://localhost:8080"} {
		request := httptest.NewRequest(http.MethodPost, "/inspect", nil)
		request.Host = "127.0.0.1:8080"
		request.Header.Set("Sec-Fetch-Site", "cross-site")
		request.Header.Set("Origin", origin)
		if sameOrigin(request) {
			t.Fatalf("cross-site request with Origin %q was allowed", origin)
		}
	}
}

func TestInspectErrorReturnsInlineFragment(t *testing.T) {
	handler := testHandler(&fakeRegistry{inspectError: &registry.Error{Kind: registry.ErrorUnauthorized, Err: io.EOF}})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, formRequest(http.MethodPost, "/inspect", url.Values{
		"reference": {"private/image"},
		"authMode":  {"anonymous"},
	}))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `role="alert"`) {
		t.Fatalf("error fragment = %d %s", response.Code, response.Body.String())
	}
}

func TestPlatformOptionsFiltersByOS(t *testing.T) {
	platforms := []registry.Platform{
		{OS: "linux", Architecture: "amd64", ManifestDigest: "sha256:linux"},
		{OS: "windows", Architecture: "amd64", OSVersion: "10.0.20348.0", ManifestDigest: "sha256:windows"},
	}
	response := httptest.NewRecorder()
	testHandler(&fakeRegistry{}).ServeHTTP(response, formRequest(http.MethodPost, "/platform-options", url.Values{
		"platforms": {encodePlatforms(platforms)},
		"os":        {"windows"},
	}))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "10.0.20348.0") || strings.Contains(response.Body.String(), "sha256:linux") {
		t.Fatalf("platform options = %d %s", response.Code, response.Body.String())
	}
}

func TestCreateAndStreamDownloadIsSingleUse(t *testing.T) {
	archiveRef, _ := name.NewTag("index.docker.io/library/ubuntu:24.04")
	fake := &fakeRegistry{prepared: &registry.PreparedDownload{
		ArchiveReference: archiveRef, Filename: "ubuntu-linux-amd64.tar",
	}, archive: &registry.Archive{Reference: archiveRef, Size: int64(len("archive"))}}
	handler := testHandler(fake)

	platform := registry.Platform{OS: "linux", Architecture: "amd64", ManifestDigest: "sha256:child"}
	createResponse := httptest.NewRecorder()
	handler.ServeHTTP(createResponse, formRequest(http.MethodPost, "/downloads", url.Values{
		"reference":  {"ubuntu:24.04"},
		"rootDigest": {"sha256:root"},
		"authMode":   {"anonymous"},
		"platform":   {encodePlatform(platform)},
	}))
	if createResponse.Code != http.StatusSeeOther {
		t.Fatalf("create response = %d %s", createResponse.Code, createResponse.Body.String())
	}
	location := createResponse.Header().Get("Location")
	if !strings.HasPrefix(location, "/downloads/") {
		t.Fatalf("download location = %q", location)
	}
	if fake.prepareRequest.ManifestDigest != "sha256:child" || fake.prepareRequest.Platform.Architecture != "amd64" {
		t.Fatalf("prepare request = %#v", fake.prepareRequest)
	}

	downloadResponse := httptest.NewRecorder()
	handler.ServeHTTP(downloadResponse, httptest.NewRequest(http.MethodGet, location, nil))
	if downloadResponse.Code != http.StatusOK || downloadResponse.Body.String() != "archive" {
		t.Fatalf("download response = %d %q", downloadResponse.Code, downloadResponse.Body.String())
	}
	if downloadResponse.Header().Get("Content-Length") != "7" || !strings.Contains(downloadResponse.Header().Get("Content-Disposition"), "ubuntu-linux-amd64.tar") {
		t.Fatalf("download headers = %#v", downloadResponse.Header())
	}

	reused := httptest.NewRecorder()
	handler.ServeHTTP(reused, httptest.NewRequest(http.MethodGet, location, nil))
	if reused.Code != http.StatusGone {
		t.Fatalf("reused download status = %d", reused.Code)
	}
}

func TestCreateDownloadRejectsMissingPlatform(t *testing.T) {
	response := httptest.NewRecorder()
	testHandler(&fakeRegistry{}).ServeHTTP(response, formRequest(http.MethodPost, "/downloads", url.Values{
		"reference":  {"ubuntu:24.04"},
		"rootDigest": {"sha256:root"},
	}))
	if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "Choose an operating system") {
		t.Fatalf("missing platform response = %d %s", response.Code, response.Body.String())
	}
}

func TestBusyDownloadDoesNotConsumeToken(t *testing.T) {
	archiveRef, _ := name.NewTag("index.docker.io/library/ubuntu:24.04")
	fake := &fakeRegistry{
		prepared: &registry.PreparedDownload{ArchiveReference: archiveRef, Filename: "ubuntu.tar"},
		archive:  &registry.Archive{Reference: archiveRef, Size: int64(len("archive"))},
	}
	store := download.NewStore(time.Minute, 1)
	handler := New(fake, store, slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultConfig())
	platform := registry.Platform{OS: "linux", Architecture: "amd64", ManifestDigest: "sha256:child"}
	created := httptest.NewRecorder()
	handler.ServeHTTP(created, formRequest(http.MethodPost, "/downloads", url.Values{
		"reference": {"ubuntu:24.04"}, "rootDigest": {"sha256:root"}, "platform": {encodePlatform(platform)},
	}))
	location := created.Header().Get("Location")
	if created.Code != http.StatusSeeOther || location == "" {
		t.Fatalf("create response = %d, location %q", created.Code, location)
	}

	release, err := store.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	busy := httptest.NewRecorder()
	handler.ServeHTTP(busy, httptest.NewRequest(http.MethodGet, location, nil))
	if busy.Code != http.StatusTooManyRequests || busy.Header().Get("Retry-After") != "2" {
		t.Fatalf("busy response = %d, headers %#v", busy.Code, busy.Header())
	}
	release()

	retry := httptest.NewRecorder()
	handler.ServeHTTP(retry, httptest.NewRequest(http.MethodGet, location, nil))
	if retry.Code != http.StatusOK || retry.Body.String() != "archive" {
		t.Fatalf("retry response = %d %q", retry.Code, retry.Body.String())
	}
}

func TestDownloadTimeoutCancelsArchiveWriter(t *testing.T) {
	archiveRef, _ := name.NewTag("index.docker.io/library/ubuntu:latest")
	prepared := &registry.PreparedDownload{ArchiveReference: archiveRef, Filename: "ubuntu.tar"}
	store := download.NewStore(time.Minute, 1)
	token, _, err := store.Create(prepared)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeRegistry{
		archive: &registry.Archive{Reference: archiveRef},
		writeArchive: func(ctx context.Context, _ io.Writer) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	config := DefaultConfig()
	config.DownloadTimeout = 10 * time.Millisecond
	handler := New(fake, store, slog.New(slog.NewTextHandler(io.Discard, nil)), config)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/downloads/"+token, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("download response = %d %s", response.Code, response.Body.String())
	}
}

func TestPlatformTemplateEscapesAndScopesData(t *testing.T) {
	result := &registry.Inspection{
		Reference:  `bad"><script>alert(1)</script>`,
		RootDigest: "sha256:root",
		MediaType:  "application/vnd.oci.image.index.v1+json",
		Platforms:  []registry.Platform{{OS: "linux", Architecture: "amd64", ManifestDigest: "sha256:child"}},
	}
	fragment, err := renderPlatformPanel(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="platforms-data"`, `form="platform-options-form"`, `hx-include="#platforms-data"`, `hx-params="os,platforms"`, `&lt;script&gt;`} {
		if !strings.Contains(fragment, want) {
			t.Fatalf("platform fragment does not contain %q: %s", want, fragment)
		}
	}
	for _, unwanted := range []string{`<script>alert(1)</script>`, `name="mediaType"`, `hx-include="#image-form"`} {
		if strings.Contains(fragment, unwanted) {
			t.Fatalf("platform fragment unexpectedly contains %q: %s", unwanted, fragment)
		}
	}
}

func TestRateLimitedRegistryStatus(t *testing.T) {
	err := &registry.Error{Kind: registry.ErrorRateLimited, Err: errors.New("limited")}
	if got := statusForRegistryError(err, context.Background()); got != http.StatusTooManyRequests {
		t.Fatalf("statusForRegistryError = %d", got)
	}
}

func testHandler(fake *fakeRegistry) http.Handler {
	return New(fake, download.NewStore(time.Minute, 2), slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultConfig())
}

func formRequest(method, target string, values url.Values) *http.Request {
	request := httptest.NewRequest(method, target, strings.NewReader(values.Encode()))
	request.Host = "127.0.0.1:8080"
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return request
}

type fakeRegistry struct {
	inspection         *registry.Inspection
	inspectError       error
	inspectedReference string
	prepareRequest     registry.PrepareRequest
	prepared           *registry.PreparedDownload
	archive            *registry.Archive
	writeArchive       func(context.Context, io.Writer) error
}

func (f *fakeRegistry) Inspect(_ context.Context, reference string, _ registry.Auth) (*registry.Inspection, error) {
	f.inspectedReference = reference
	return f.inspection, f.inspectError
}

func (f *fakeRegistry) Prepare(_ context.Context, request registry.PrepareRequest) (*registry.PreparedDownload, error) {
	f.prepareRequest = request
	return f.prepared, nil
}

func (f *fakeRegistry) Open(_ context.Context, _ *registry.PreparedDownload) (*registry.Archive, error) {
	return f.archive, nil
}

func (f *fakeRegistry) WriteArchive(ctx context.Context, _ *registry.Archive, writer io.Writer) error {
	if f.writeArchive != nil {
		return f.writeArchive(ctx, writer)
	}
	_, err := io.WriteString(writer, "archive")
	return err
}
