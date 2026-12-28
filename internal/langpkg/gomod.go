package langpkg

import (
	"archive/zip"
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const (
	// MaxGoZipFiles caps the number of file entries allowed in a Go module zip.
	MaxGoZipFiles = 50000
	// MaxGoZipUncompressedBytes caps the total uncompressed byte size of a Go module zip.
	MaxGoZipUncompressedBytes = 500 << 20 // 500 MiB
	// MaxGoModBytes caps the size of go.mod extracted from a Go module zip.
	MaxGoModBytes = 1 << 20 // 1 MiB
)

var goModSegRe = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// GoVersionMeta is stored in pkg_files.metadata for Go module versions.
type GoVersionMeta struct {
	Module string `json:"module"`
	GoMod  string `json:"go_mod"`
	Time   string `json:"time"` // RFC3339 UTC timestamp
}

// EscapeGoPath encodes uppercase ASCII letters A-Z as !a-!z per the GOPROXY protocol.
func EscapeGoPath(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '!' {
			return "", fmt.Errorf("invalid '!' in Go path %q", s)
		}
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String(), nil
}

// UnescapeGoPath decodes GOPROXY !a-!z sequences back to uppercase A-Z.
// Raw uppercase ASCII letters or malformed ! sequences are rejected.
func UnescapeGoPath(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			return "", fmt.Errorf("unescaped uppercase letter in GOPROXY path %q", s)
		}
		if c == '!' {
			if i+1 >= len(s) {
				return "", fmt.Errorf("trailing '!' in GOPROXY path %q", s)
			}
			next := s[i+1]
			if next < 'a' || next > 'z' {
				return "", fmt.Errorf("invalid escape sequence '!%c' in GOPROXY path %q", next, s)
			}
			b.WriteByte(next - ('a' - 'A'))
			i++
			continue
		}
		b.WriteByte(c)
	}
	return b.String(), nil
}

// ValidGoModulePath reports whether mod is a safe, well-formed Go module path.
func ValidGoModulePath(mod string) bool {
	if len(mod) == 0 || len(mod) > 256 {
		return false
	}
	if strings.HasPrefix(mod, "/") || strings.HasSuffix(mod, "/") || strings.Contains(mod, "@") {
		return false
	}
	segs := strings.Split(mod, "/")
	if len(segs) == 0 {
		return false
	}
	// First segment of a non-stdlib Go module path must contain a dot (domain).
	if !strings.Contains(segs[0], ".") || strings.HasPrefix(segs[0], "-") {
		return false
	}
	for _, seg := range segs {
		if len(seg) == 0 || seg == "." || seg == ".." {
			return false
		}
		if strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") {
			return false
		}
		if !goModSegRe.MatchString(seg) {
			return false
		}
	}
	return true
}

// InspectGoZip validates a staged Go module zip file from disk without loading
// the archive into memory, rejecting path traversal, symlinks, zip bombs, and
// mismatched prefixes, and returns the canonical module path, version, and go.mod contents.
// If expectMod and expectVer are non-empty, every zip entry must match them.
func InspectGoZip(zipPath, expectMod, expectVer string) (mod, ver, goMod string, err error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid zip archive: %w", err)
	}
	defer zr.Close()

	if len(zr.File) == 0 {
		return "", "", "", errors.New("empty module zip archive")
	}
	if len(zr.File) > MaxGoZipFiles {
		return "", "", "", fmt.Errorf("module zip has too many entries (%d > %d)", len(zr.File), MaxGoZipFiles)
	}

	mod, ver = expectMod, expectVer
	if mod == "" || ver == "" {
		// Infer module@version from entries (preferring the root go.mod entry).
		for _, zf := range zr.File {
			m, v, rel, ok := splitGoZipEntry(zf.Name)
			if ok && rel == "go.mod" {
				mod, ver = m, v
				break
			}
		}
		if mod == "" || ver == "" {
			return "", "", "", errors.New("module zip missing <module>@<version>/go.mod")
		}
	}
	if !ValidGoModulePath(mod) {
		return "", "", "", fmt.Errorf("invalid Go module path %q", mod)
	}
	if !ValidGoVersion(ver) {
		return "", "", "", fmt.Errorf("invalid Go module version %q", ver)
	}

	prefix := mod + "@" + ver + "/"
	var totalUncompressed uint64
	var goModFile *zip.File

	for _, zf := range zr.File {
		name := zf.Name
		if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
			return "", "", "", fmt.Errorf("invalid zip entry path %q", name)
		}
		for i := 0; i < len(name); i++ {
			if name[i] < 0x20 || name[i] == 0x7f {
				return "", "", "", fmt.Errorf("invalid control character in zip entry %q", name)
			}
		}
		if zf.Mode()&os.ModeSymlink != 0 {
			return "", "", "", fmt.Errorf("symlinks are not allowed in Go module zips: %q", name)
		}
		for _, seg := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
			if seg == "." || seg == ".." || seg == "" {
				return "", "", "", fmt.Errorf("invalid path traversal segment in zip entry %q", name)
			}
		}
		if !strings.HasPrefix(name, prefix) {
			return "", "", "", fmt.Errorf("zip entry %q does not have expected prefix %q", name, prefix)
		}
		rel := strings.TrimPrefix(name, prefix)
		if rel == "" {
			// Directory entry for prefix itself is acceptable.
			if zf.FileInfo().IsDir() {
				continue
			}
			return "", "", "", fmt.Errorf("invalid zip entry %q", name)
		}
		if zf.UncompressedSize64 > MaxGoZipUncompressedBytes || totalUncompressed > MaxGoZipUncompressedBytes-zf.UncompressedSize64 {
			return "", "", "", fmt.Errorf("module zip uncompressed size exceeds %d bytes", MaxGoZipUncompressedBytes)
		}
		totalUncompressed += zf.UncompressedSize64

		if rel == "go.mod" && !zf.FileInfo().IsDir() {
			if goModFile != nil {
				return "", "", "", errors.New("duplicate go.mod in module zip")
			}
			goModFile = zf
		}
	}

	if goModFile == nil {
		return "", "", "", fmt.Errorf("module zip missing %sgo.mod", prefix)
	}
	rc, err := goModFile.Open()
	if err != nil {
		return "", "", "", fmt.Errorf("open go.mod: %w", err)
	}
	goModBytes, err := io.ReadAll(io.LimitReader(rc, MaxGoModBytes+1))
	rc.Close()
	if err != nil {
		return "", "", "", fmt.Errorf("read go.mod: %w", err)
	}
	if len(goModBytes) > MaxGoModBytes {
		return "", "", "", fmt.Errorf("go.mod exceeds %d bytes", MaxGoModBytes)
	}

	declaredMod, err := ParseGoModModulePath(string(goModBytes))
	if err != nil {
		return "", "", "", err
	}
	if declaredMod != mod {
		return "", "", "", fmt.Errorf("go.mod declares module %q, expected %q", declaredMod, mod)
	}
	return mod, ver, string(goModBytes), nil
}

func splitGoZipEntry(name string) (mod, ver, rel string, ok bool) {
	m, rest, hasAt := strings.Cut(name, "@")
	if !hasAt || m == "" {
		return "", "", "", false
	}
	v, r, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || v == "" {
		return "", "", "", false
	}
	return m, v, r, true
}

// ParseGoModModulePath extracts the module path from a go.mod file's `module` directive.
func ParseGoModModulePath(content string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		line := sc.Text()
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "module") && (len(line) == 6 || line[6] == ' ' || line[6] == '\t') {
			arg := strings.TrimSpace(line[6:])
			if arg == "" {
				return "", errors.New("empty module directive in go.mod")
			}
			if strings.HasPrefix(arg, `"`) || strings.HasPrefix(arg, "`") {
				unq, err := strconv.Unquote(arg)
				if err != nil {
					return "", fmt.Errorf("invalid quoted module path in go.mod: %w", err)
				}
				return unq, nil
			}
			fields := strings.Fields(arg)
			if len(fields) != 1 {
				return "", fmt.Errorf("invalid module directive in go.mod: %q", line)
			}
			return fields[0], nil
		}
	}
	return "", errors.New("go.mod missing module directive")
}
