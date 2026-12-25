package beesuh

import (
	"errors"
	"strings"
	"unicode"
)

// ArtifactRef is a compact, immutable pointer to a versioned external artifact
// (business files, processed inputs, or agent skill/prompt bundles). Passing
// references instead of raw payloads keeps Rhiza transactions well below the
// 128 KiB replication limit.
type ArtifactRef struct {
	URI       string `json:"uri"`
	SHA256    string `json:"sha256"`
	MediaType string `json:"media_type,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Selector  string `json:"selector,omitempty"`
}

// Validate checks that a is a well-formed, bounded, immutable artifact reference.
func (a ArtifactRef) Validate() error {
	if a.URI == "" || len(a.URI) > 512 {
		return errors.New("beesuh: artifact reference URI is required and must be at most 512 bytes")
	}
	if strings.ContainsAny(a.URI, " \t\r\n?#\\") || strings.IndexFunc(a.URI, unicode.IsControl) >= 0 {
		return errors.New("beesuh: artifact reference URI contains forbidden characters")
	}
	scheme, rest, ok := strings.Cut(a.URI, "://")
	if !ok || !validURIScheme(scheme) {
		return errors.New("beesuh: artifact reference URI must start with a valid scheme://")
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return errors.New("beesuh: artifact reference URI must include namespace and artifact ID")
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("beesuh: artifact reference URI has invalid path segment")
		}
	}
	if !validHexSHA256(a.SHA256) {
		return errors.New("beesuh: artifact reference requires a 64-char lowercase hex sha256")
	}
	if a.SizeBytes < 0 {
		return errors.New("beesuh: artifact reference size_bytes cannot be negative")
	}
	if len(a.MediaType) > 128 || strings.IndexFunc(a.MediaType, unicode.IsControl) >= 0 {
		return errors.New("beesuh: artifact reference media_type is invalid")
	}
	if len(a.Selector) > 128 || strings.IndexFunc(a.Selector, unicode.IsControl) >= 0 {
		return errors.New("beesuh: artifact reference selector is invalid")
	}
	return nil
}

// CacheKey returns the content-addressed cache key for an immutable ArtifactRef.
func (a ArtifactRef) CacheKey() string {
	return a.URI + "#" + a.SHA256
}

func validURIScheme(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if !(c >= 'a' && c <= 'z') {
				return false
			}
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func validHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
