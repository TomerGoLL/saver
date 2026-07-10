package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

type ErrorKind string

const (
	ErrorInvalidReference ErrorKind = "invalid_reference"
	ErrorInvalidAuth      ErrorKind = "invalid_auth"
	ErrorNotFound         ErrorKind = "not_found"
	ErrorUnauthorized     ErrorKind = "unauthorized"
	ErrorForbidden        ErrorKind = "forbidden"
	ErrorUnsupported      ErrorKind = "unsupported"
	ErrorPlatform         ErrorKind = "platform"
	ErrorRateLimited      ErrorKind = "rate_limited"
	ErrorRemote           ErrorKind = "remote"
)

const (
	maxPlatforms        = 128
	maxPlatformFieldLen = 128
)

type Error struct {
	Kind ErrorKind
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

func IsKind(err error, kind ErrorKind) bool {
	var target *Error
	return errors.As(err, &target) && target.Kind == kind
}

type Auth struct {
	Mode     string `json:"mode"`
	Username string `json:"username,omitempty"`
	Secret   string `json:"secret,omitempty"`
	Token    string `json:"token,omitempty"`
}

func (a Auth) authenticator() (authn.Authenticator, error) {
	switch a.Mode {
	case "", "anonymous":
		return authn.Anonymous, nil
	case "basic":
		if strings.TrimSpace(a.Username) == "" || a.Secret == "" {
			return nil, &Error{Kind: ErrorInvalidAuth, Err: errors.New("username and secret are required for basic authentication")}
		}
		return &authn.Basic{Username: a.Username, Password: a.Secret}, nil
	case "bearer":
		if a.Token == "" {
			return nil, &Error{Kind: ErrorInvalidAuth, Err: errors.New("token is required for bearer authentication")}
		}
		return &authn.Bearer{Token: a.Token}, nil
	default:
		return nil, &Error{Kind: ErrorInvalidAuth, Err: fmt.Errorf("unsupported authentication mode %q", a.Mode)}
	}
}

type Platform struct {
	OS             string `json:"os"`
	Architecture   string `json:"architecture"`
	Variant        string `json:"variant"`
	OSVersion      string `json:"osVersion"`
	ManifestDigest string `json:"manifestDigest,omitempty"`
}

func (p Platform) key() string {
	return strings.Join([]string{p.OS, p.Architecture, p.Variant, p.OSVersion}, "\x00")
}

func (p Platform) valid() bool {
	return p.OS != "" && p.Architecture != "" && p.OS != "unknown" && p.Architecture != "unknown" && !p.oversized()
}

func (p Platform) oversized() bool {
	return len(p.OS) > maxPlatformFieldLen || len(p.Architecture) > maxPlatformFieldLen ||
		len(p.Variant) > maxPlatformFieldLen || len(p.OSVersion) > maxPlatformFieldLen
}

func platformFromV1(p *v1.Platform, digest string) Platform {
	if p == nil {
		return Platform{}
	}
	return Platform{OS: p.OS, Architecture: p.Architecture, Variant: p.Variant, OSVersion: p.OSVersion, ManifestDigest: digest}
}

func (p Platform) matches(other Platform) bool {
	return p.OS == other.OS && p.Architecture == other.Architecture && p.Variant == other.Variant && p.OSVersion == other.OSVersion
}

type Inspection struct {
	Reference  string     `json:"reference"`
	RootDigest string     `json:"rootDigest"`
	MediaType  string     `json:"mediaType"`
	Platforms  []Platform `json:"platforms"`
}

type PrepareRequest struct {
	Reference      string
	RootDigest     string
	ManifestDigest string
	Platform       Platform
	Auth           Auth
}

type PreparedDownload struct {
	ArchiveReference name.Reference
	PullReference    name.Digest
	Auth             Auth
	Platform         Platform
	Filename         string
}

type Archive struct {
	Reference name.Reference
	Image     v1.Image
	Size      int64
}

type Client struct {
	transport http.RoundTripper
}

func NewClient() *Client { return &Client{transport: remote.DefaultTransport} }

func ParseReference(raw string) (name.Reference, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, &Error{Kind: ErrorInvalidReference, Err: errors.New("image reference is required")}
	}
	if strings.Contains(raw, "://") || strings.ContainsAny(raw, "\r\n\t ") {
		return nil, &Error{Kind: ErrorInvalidReference, Err: errors.New("image reference must not contain a URL scheme, credentials, or whitespace")}
	}
	ref, err := name.ParseReference(raw)
	if err != nil {
		return nil, &Error{Kind: ErrorInvalidReference, Err: fmt.Errorf("invalid image reference: %w", err)}
	}
	return ref, nil
}

func (c *Client) options(ctx context.Context, a Auth) ([]remote.Option, error) {
	authenticator, err := a.authenticator()
	if err != nil {
		return nil, err
	}
	return []remote.Option{remote.WithContext(ctx), remote.WithAuth(authenticator), remote.WithTransport(c.transport)}, nil
}

func (c *Client) Inspect(ctx context.Context, raw string, auth Auth) (*Inspection, error) {
	ref, err := ParseReference(raw)
	if err != nil {
		return nil, err
	}
	opts, err := c.options(ctx, auth)
	if err != nil {
		return nil, err
	}
	descriptor, err := remote.Get(ref, opts...)
	if err != nil {
		return nil, classifyRemote(err)
	}

	result := &Inspection{
		Reference: ref.Name(), RootDigest: descriptor.Digest.String(), MediaType: string(descriptor.MediaType),
	}
	switch descriptor.MediaType {
	case types.OCIImageIndex, types.DockerManifestList:
		index, err := descriptor.ImageIndex()
		if err != nil {
			return nil, &Error{Kind: ErrorUnsupported, Err: fmt.Errorf("read image index: %w", err)}
		}
		manifest, err := index.IndexManifest()
		if err != nil {
			return nil, &Error{Kind: ErrorRemote, Err: fmt.Errorf("read index manifest: %w", err)}
		}
		seen := make(map[string]bool)
		for _, child := range manifest.Manifests {
			p := platformFromV1(child.Platform, child.Digest.String())
			if p.oversized() {
				return nil, &Error{Kind: ErrorUnsupported, Err: errors.New("image platform metadata is too large")}
			}
			if !p.valid() || seen[p.key()] {
				continue
			}
			if len(result.Platforms) == maxPlatforms {
				return nil, &Error{Kind: ErrorUnsupported, Err: errors.New("image contains too many runnable platforms")}
			}
			seen[p.key()] = true
			result.Platforms = append(result.Platforms, p)
		}
	case types.OCIManifestSchema1, types.DockerManifestSchema2:
		image, err := descriptor.Image()
		if err != nil {
			return nil, &Error{Kind: ErrorUnsupported, Err: fmt.Errorf("read image manifest: %w", err)}
		}
		config, err := image.ConfigFile()
		if err != nil {
			return nil, &Error{Kind: ErrorRemote, Err: fmt.Errorf("read image configuration: %w", err)}
		}
		p := platformFromV1(config.Platform(), descriptor.Digest.String())
		if p.oversized() {
			return nil, &Error{Kind: ErrorUnsupported, Err: errors.New("image platform metadata is too large")}
		}
		if p.valid() {
			result.Platforms = []Platform{p}
		}
	default:
		return nil, &Error{Kind: ErrorUnsupported, Err: fmt.Errorf("unsupported manifest media type %q", descriptor.MediaType)}
	}
	if len(result.Platforms) == 0 {
		return nil, &Error{Kind: ErrorUnsupported, Err: errors.New("image does not contain a runnable platform manifest")}
	}
	sort.Slice(result.Platforms, func(i, j int) bool { return result.Platforms[i].key() < result.Platforms[j].key() })
	return result, nil
}

func (c *Client) Prepare(ctx context.Context, request PrepareRequest) (*PreparedDownload, error) {
	ref, err := ParseReference(request.Reference)
	if err != nil {
		return nil, err
	}
	if !request.Platform.valid() {
		return nil, &Error{Kind: ErrorPlatform, Err: errors.New("a valid operating system and architecture are required")}
	}
	rootDigest, err := name.NewDigest(ref.Context().Name()+"@"+request.RootDigest, name.StrictValidation)
	if err != nil {
		return nil, &Error{Kind: ErrorInvalidReference, Err: fmt.Errorf("invalid root digest: %w", err)}
	}
	manifestDigest, err := name.NewDigest(ref.Context().Name()+"@"+request.ManifestDigest, name.StrictValidation)
	if err != nil {
		return nil, &Error{Kind: ErrorInvalidReference, Err: fmt.Errorf("invalid manifest digest: %w", err)}
	}
	opts, err := c.options(ctx, request.Auth)
	if err != nil {
		return nil, err
	}
	root, err := remote.Get(rootDigest, opts...)
	if err != nil {
		return nil, classifyRemote(err)
	}
	found := false
	switch root.MediaType {
	case types.OCIImageIndex, types.DockerManifestList:
		index, err := root.ImageIndex()
		if err != nil {
			return nil, &Error{Kind: ErrorUnsupported, Err: fmt.Errorf("read image index: %w", err)}
		}
		manifest, err := index.IndexManifest()
		if err != nil {
			return nil, &Error{Kind: ErrorRemote, Err: fmt.Errorf("read index manifest: %w", err)}
		}
		for _, child := range manifest.Manifests {
			if child.Digest.String() == request.ManifestDigest && platformFromV1(child.Platform, "").matches(request.Platform) {
				found = true
				break
			}
		}
	case types.OCIManifestSchema1, types.DockerManifestSchema2:
		found = root.Digest.String() == request.ManifestDigest
	default:
		return nil, &Error{Kind: ErrorUnsupported, Err: fmt.Errorf("unsupported manifest media type %q", root.MediaType)}
	}
	if !found {
		return nil, &Error{Kind: ErrorPlatform, Err: errors.New("selected manifest is not part of the inspected image or does not match the selected platform")}
	}

	image, err := remote.Image(manifestDigest, opts...)
	if err != nil {
		return nil, classifyRemote(err)
	}
	config, err := image.ConfigFile()
	if err != nil {
		return nil, &Error{Kind: ErrorRemote, Err: fmt.Errorf("read selected image configuration: %w", err)}
	}
	actual := platformFromV1(config.Platform(), "")
	if actual.OS != request.Platform.OS || actual.Architecture != request.Platform.Architecture ||
		(actual.Variant != "" && actual.Variant != request.Platform.Variant) ||
		(actual.OSVersion != "" && request.Platform.OSVersion != "" && actual.OSVersion != request.Platform.OSVersion) {
		return nil, &Error{Kind: ErrorPlatform, Err: errors.New("selected manifest configuration does not match the selected platform")}
	}

	return &PreparedDownload{
		ArchiveReference: ref,
		PullReference:    manifestDigest,
		Auth:             request.Auth,
		Platform:         request.Platform,
		Filename:         ArchiveFilename(ref, request.Platform),
	}, nil
}

func (c *Client) Open(ctx context.Context, prepared *PreparedDownload) (*Archive, error) {
	opts, err := c.options(ctx, prepared.Auth)
	if err != nil {
		return nil, err
	}
	image, err := remote.Image(prepared.PullReference, opts...)
	if err != nil {
		return nil, classifyRemote(err)
	}
	size, err := tarball.CalculateSize(map[name.Reference]v1.Image{prepared.ArchiveReference: image})
	if err != nil {
		return nil, &Error{Kind: ErrorRemote, Err: fmt.Errorf("calculate archive size: %w", err)}
	}
	return &Archive{Reference: prepared.ArchiveReference, Image: image, Size: size}, nil
}

func (c *Client) WriteArchive(ctx context.Context, archive *Archive, writer io.Writer) error {
	if err := tarball.Write(archive.Reference, archive.Image, &contextWriter{ctx: ctx, writer: writer}); err != nil {
		return &Error{Kind: ErrorRemote, Err: fmt.Errorf("stream archive: %w", err)}
	}
	return nil
}

type contextWriter struct {
	ctx    context.Context
	writer io.Writer
}

func (w *contextWriter) Write(p []byte) (int, error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
		return w.writer.Write(p)
	}
}
