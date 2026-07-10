package registry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	registryserver "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestParseReference(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"ubuntu:24.04", "index.docker.io/library/ubuntu:24.04"},
		{"ghcr.io/example/app:v1", "ghcr.io/example/app:v1"},
		{"ubuntu@sha256:" + strings.Repeat("a", 64), "index.docker.io/library/ubuntu@sha256:" + strings.Repeat("a", 64)},
	}
	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			got, err := ParseReference(test.input)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name() != test.want {
				t.Fatalf("got %q, want %q", got.Name(), test.want)
			}
		})
	}
	for _, input := range []string{"", "https://registry.example/app:tag", "bad ref", "user:pass@registry.example/app:tag"} {
		if _, err := ParseReference(input); err == nil {
			t.Errorf("ParseReference(%q) unexpectedly succeeded", input)
		}
	}
}

func TestInspectSinglePlatformImage(t *testing.T) {
	server := httptest.NewServer(registryserver.New())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	ref, _ := name.NewTag(host+"/demo/single:latest", name.Insecure)
	image := imageForPlatform(t, "linux", "amd64", "")
	options := []remote.Option{remote.WithAuth(authn.Anonymous), remote.WithTransport(http.DefaultTransport)}
	if err := remote.Write(ref, image, options...); err != nil {
		t.Fatal(err)
	}
	inspection, err := (&Client{transport: http.DefaultTransport}).Inspect(context.Background(), ref.Name(), Auth{})
	if err != nil {
		t.Fatal(err)
	}
	if len(inspection.Platforms) != 1 || inspection.Platforms[0].Architecture != "amd64" {
		t.Fatalf("unexpected platforms: %#v", inspection.Platforms)
	}
}

func TestInspectRejectsTooManyPlatforms(t *testing.T) {
	server := httptest.NewServer(registryserver.New())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	ref, _ := name.NewTag(host+"/demo/many:latest", name.Insecure)
	additions := make([]mutate.IndexAddendum, 0, maxPlatforms+1)
	for i := 0; i <= maxPlatforms; i++ {
		additions = append(additions, mutate.IndexAddendum{
			Add: empty.Image,
			Descriptor: v1.Descriptor{Platform: &v1.Platform{
				OS: "linux", Architecture: "arch-" + strconv.Itoa(i),
			}},
		})
	}
	index := mutate.AppendManifests(empty.Index, additions...)
	options := []remote.Option{remote.WithAuth(authn.Anonymous), remote.WithTransport(http.DefaultTransport)}
	if err := remote.WriteIndex(ref, index, options...); err != nil {
		t.Fatal(err)
	}
	_, err := (&Client{transport: http.DefaultTransport}).Inspect(context.Background(), ref.Name(), Auth{})
	if !IsKind(err, ErrorUnsupported) || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("Inspect error = %v", err)
	}
}

func TestInspectRejectsOversizedPlatformMetadata(t *testing.T) {
	server := httptest.NewServer(registryserver.New())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	ref, _ := name.NewTag(host+"/demo/oversized:latest", name.Insecure)
	index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{
		Add: empty.Image,
		Descriptor: v1.Descriptor{Platform: &v1.Platform{
			OS: "linux", Architecture: strings.Repeat("a", maxPlatformFieldLen+1),
		}},
	})
	options := []remote.Option{remote.WithAuth(authn.Anonymous), remote.WithTransport(http.DefaultTransport)}
	if err := remote.WriteIndex(ref, index, options...); err != nil {
		t.Fatal(err)
	}
	_, err := (&Client{transport: http.DefaultTransport}).Inspect(context.Background(), ref.Name(), Auth{})
	if !IsKind(err, ErrorUnsupported) || !strings.Contains(err.Error(), "metadata") {
		t.Fatalf("Inspect error = %v", err)
	}
}

func TestPlatformMetadataBoundsAndRateLimitClassification(t *testing.T) {
	platform := Platform{OS: "linux", Architecture: strings.Repeat("a", maxPlatformFieldLen+1)}
	if platform.valid() || !platform.oversized() {
		t.Fatalf("oversized platform unexpectedly valid: %#v", platform)
	}
	err := classifyRemote(&transport.Error{StatusCode: http.StatusTooManyRequests})
	if !IsKind(err, ErrorRateLimited) {
		t.Fatalf("classifyRemote error = %v", err)
	}
}

func TestContextWriterStopsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var output bytes.Buffer
	if _, err := (&contextWriter{ctx: ctx, writer: &output}).Write([]byte("data")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write error = %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("canceled writer wrote %d bytes", output.Len())
	}
}

func TestAuthenticator(t *testing.T) {
	if got, err := (Auth{Mode: "anonymous"}).authenticator(); err != nil || got != authn.Anonymous {
		t.Fatalf("anonymous authenticator = %#v, %v", got, err)
	}
	if got, err := (Auth{Mode: "basic", Username: "user", Secret: "secret"}).authenticator(); err != nil {
		t.Fatal(err)
	} else if config, _ := got.Authorization(); config.Username != "user" || config.Password != "secret" {
		t.Fatalf("unexpected basic authorization: %#v", config)
	}
	if got, err := (Auth{Mode: "bearer", Token: "token"}).authenticator(); err != nil {
		t.Fatal(err)
	} else if config, _ := got.Authorization(); config.RegistryToken != "token" {
		t.Fatalf("unexpected bearer authorization: %#v", config)
	}
	for _, auth := range []Auth{{Mode: "basic"}, {Mode: "bearer"}, {Mode: "other"}} {
		if _, err := auth.authenticator(); err == nil {
			t.Errorf("authenticator(%#v) unexpectedly succeeded", auth)
		}
	}
}

func TestArchiveFilename(t *testing.T) {
	ref, _ := name.NewTag("registry.example/team/hello:1.2.3")
	got := ArchiveFilename(ref, Platform{OS: "linux", Architecture: "arm64", Variant: "v8"})
	if got != "team-hello-1.2.3-linux-arm64-v8.tar" {
		t.Fatalf("ArchiveFilename() = %q", got)
	}
}

func TestInspectPrepareAndWriteMultiPlatformArchive(t *testing.T) {
	server := httptest.NewServer(registryserver.New())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	client := &Client{transport: http.DefaultTransport}
	remoteOptions := []remote.Option{remote.WithAuth(authn.Anonymous), remote.WithTransport(http.DefaultTransport)}
	ref, _ := name.NewTag(host+"/demo/image:latest", name.Insecure)

	amd64 := imageForPlatform(t, "linux", "amd64", "")
	arm64 := imageForPlatform(t, "linux", "arm64", "v8")
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amd64, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm64, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}}},
		mutate.IndexAddendum{Add: empty.Image, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "unknown", Architecture: "unknown"}}},
	)
	if err := remote.WriteIndex(ref, index, remoteOptions...); err != nil {
		t.Fatalf("push test index: %v", err)
	}

	inspection, err := client.Inspect(context.Background(), ref.Name(), Auth{Mode: "anonymous"})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if len(inspection.Platforms) != 2 {
		t.Fatalf("got %d platforms, want 2: %#v", len(inspection.Platforms), inspection.Platforms)
	}
	if inspection.Platforms[0].Architecture != "amd64" || inspection.Platforms[1].Architecture != "arm64" {
		t.Fatalf("platforms are not deterministically sorted: %#v", inspection.Platforms)
	}

	selected := inspection.Platforms[1]
	prepared, err := client.Prepare(context.Background(), PrepareRequest{
		Reference: inspection.Reference, RootDigest: inspection.RootDigest,
		ManifestDigest: selected.ManifestDigest, Platform: selected, Auth: Auth{Mode: "anonymous"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	archive, err := client.Open(context.Background(), prepared)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var output bytes.Buffer
	if err := client.WriteArchive(context.Background(), archive, &output); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	if int64(output.Len()) != archive.Size {
		t.Fatalf("archive size = %d, calculated size = %d", output.Len(), archive.Size)
	}
	tag := prepared.ArchiveReference.(name.Tag)
	loaded, err := tarball.Image(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(output.Bytes())), nil
	}, &tag)
	if err != nil {
		t.Fatalf("read resulting Docker archive: %v", err)
	}
	config, err := loaded.ConfigFile()
	if err != nil {
		t.Fatalf("read resulting image config: %v", err)
	}
	if config.OS != "linux" || config.Architecture != "arm64" || config.Variant != "v8" {
		t.Fatalf("archive platform = %s/%s/%s", config.OS, config.Architecture, config.Variant)
	}
}

func imageForPlatform(t *testing.T, os, architecture, variant string) v1.Image {
	t.Helper()
	image, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	config, err := image.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	config.OS, config.Architecture, config.Variant = os, architecture, variant
	image, err = mutate.ConfigFile(image, config)
	if err != nil {
		t.Fatal(err)
	}
	return image
}
