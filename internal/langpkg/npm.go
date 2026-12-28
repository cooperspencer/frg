package langpkg

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const (
	// MaxNPMVersionMetaBytes caps a single version's package.json metadata stored in SQLite.
	MaxNPMVersionMetaBytes = 1 << 20 // 1 MiB
	// DefaultMaxNPMPublishBytes caps the raw JSON publish request body when MaxBlobMB is unlimited.
	DefaultMaxNPMPublishBytes = 64 << 20 // 64 MiB
	// HardMaxNPMPublishBytes is the absolute upper bound on a single npm publish JSON request.
	HardMaxNPMPublishBytes = 256 << 20 // 256 MiB
)

var (
	npmSegRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	npmDistTagRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ValidNPMName reports whether name is a valid npm package name (scoped @scope/pkg or unscoped pkg).
func ValidNPMName(name string) bool {
	if len(name) == 0 || len(name) > 214 || strings.Contains(name, "..") {
		return false
	}
	if strings.HasPrefix(name, "@") {
		scope, pkg, ok := strings.Cut(name[1:], "/")
		if !ok || strings.Contains(pkg, "/") {
			return false
		}
		return npmSegRe.MatchString(scope) && npmSegRe.MatchString(pkg)
	}
	return npmSegRe.MatchString(name)
}

// NPMUnscopedName returns the package segment without any @scope/ prefix.
func NPMUnscopedName(name string) string {
	if strings.HasPrefix(name, "@") {
		if _, pkg, ok := strings.Cut(name[1:], "/"); ok {
			return pkg
		}
	}
	return name
}

// NPMTarballName returns the canonical tarball filename for an npm package version.
func NPMTarballName(name, version string) string {
	return NPMUnscopedName(name) + "-" + version + ".tgz"
}

// ValidNPMDistTag reports whether tag is a valid npm dist-tag name.
// Dist-tags cannot parse as semver versions so they never shadow version numbers.
func ValidNPMDistTag(tag string) bool {
	if !npmDistTagRe.MatchString(tag) || strings.Contains(tag, "..") {
		return false
	}
	if ValidSemver(tag) || ValidGoVersion(tag) {
		return false
	}
	return true
}

// NPMPublishDoc is the JSON body sent by `npm publish`.
type NPMPublishDoc struct {
	Name        string                     `json:"name"`
	Description string                     `json:"description,omitempty"`
	DistTags    map[string]string          `json:"dist-tags"`
	Versions    map[string]json.RawMessage `json:"versions"`
	Attachments map[string]NPMAttachment   `json:"_attachments"`
}

// NPMAttachment is one base64-encoded tarball inside an npm publish document.
type NPMAttachment struct {
	ContentType string `json:"content_type"`
	Data        string `json:"data"`
	Length      int64  `json:"length"`
}

// NPMVersionMeta is stored in pkg_files.metadata for npm packages.
type NPMVersionMeta struct {
	Manifest  json.RawMessage `json:"manifest"`
	Shasum    string          `json:"shasum"`
	Integrity string          `json:"integrity"`
}

// SanitizeNPMManifest validates and normalizes a version's package.json object
// before persisting it to metadata.
func SanitizeNPMManifest(raw json.RawMessage, pkgName, ver string) (json.RawMessage, error) {
	if len(raw) > MaxNPMVersionMetaBytes {
		return nil, fmt.Errorf("npm version metadata exceeds %d bytes", MaxNPMVersionMetaBytes)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("invalid npm version manifest for %s@%s", pkgName, ver)
	}
	if n, ok := obj["name"].(string); ok && n != "" && n != pkgName {
		return nil, fmt.Errorf("version manifest name %q does not match package %q", n, pkgName)
	}
	if v, ok := obj["version"].(string); ok && v != "" && v != ver {
		return nil, fmt.Errorf("version manifest version %q does not match %q", v, ver)
	}
	obj["name"] = pkgName
	obj["version"] = ver
	obj["_id"] = pkgName + "@" + ver
	delete(obj, "dist")
	delete(obj, "_attachments")
	delete(obj, "_rev")
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxNPMVersionMetaBytes {
		return nil, fmt.Errorf("npm version metadata exceeds %d bytes", MaxNPMVersionMetaBytes)
	}
	return b, nil
}
