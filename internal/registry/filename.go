package registry

import (
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
)

var unsafeFilename = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func ArchiveFilename(ref name.Reference, platform Platform) string {
	base := ref.Context().RepositoryStr()
	if tag, ok := ref.(name.Tag); ok {
		base += "-" + tag.TagStr()
	} else if digest, ok := ref.(name.Digest); ok {
		digestValue := digest.DigestStr()
		if len(digestValue) > 19 {
			digestValue = digestValue[:19]
		}
		base += "-" + digestValue
	}
	parts := []string{base, platform.OS, platform.Architecture}
	if platform.Variant != "" {
		parts = append(parts, platform.Variant)
	}
	if platform.OSVersion != "" {
		parts = append(parts, platform.OSVersion)
	}
	filename := unsafeFilename.ReplaceAllString(strings.Join(parts, "-"), "-")
	filename = strings.Trim(filename, "-._")
	if len(filename) > 180 {
		filename = filename[:180]
	}
	return filename + ".tar"
}
