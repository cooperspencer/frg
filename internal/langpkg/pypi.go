package langpkg

import (
	"bytes"
	"encoding/json"
	"html/template"
	"regexp"
	"strings"
)

var (
	pypiNameRe      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	pypiNormalizeRe = regexp.MustCompile(`[-_.]+`)
	pypiVersionRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+!-]{0,127}$`)
	pypiFileRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,255}$`)
)

// NormalizePyPIName applies PEP 503 name normalization: runs of '-', '_', or '.'
// collapse to a single '-' and the result is lowercased.
func NormalizePyPIName(name string) string {
	return strings.ToLower(pypiNormalizeRe.ReplaceAllString(name, "-"))
}

// ValidPyPIName reports whether name is a valid PEP 508 distribution name.
func ValidPyPIName(name string) bool {
	return len(name) > 0 && len(name) <= 128 && pypiNameRe.MatchString(name)
}

// ValidPyPIVersion reports whether version is a safe PyPI version string.
func ValidPyPIVersion(v string) bool {
	return len(v) > 0 && len(v) <= 128 && !strings.Contains(v, "..") && pypiVersionRe.MatchString(v)
}

// ValidPyPIFilename reports whether filename is a safe PyPI distribution filename.
func ValidPyPIFilename(filename string) bool {
	if !pypiFileRe.MatchString(filename) || strings.Contains(filename, "..") {
		return false
	}
	lower := strings.ToLower(filename)
	for _, ext := range []string{".whl", ".tar.gz", ".zip", ".tar.bz2", ".tar.xz", ".egg"} {
		if strings.HasSuffix(lower, ext) && len(lower) > len(ext) {
			return true
		}
	}
	return false
}

// PyPIContentType returns the HTTP Content-Type for a PyPI distribution file.
func PyPIContentType(filename string) string {
	lower := strings.ToLower(filename)
	switch {
	case strings.HasSuffix(lower, ".whl"), strings.HasSuffix(lower, ".zip"), strings.HasSuffix(lower, ".egg"):
		return "application/zip"
	case strings.HasSuffix(lower, ".tar.gz"):
		return "application/gzip"
	default:
		return "application/octet-stream"
	}
}

// PyPIFileMeta is stored in pkg_files.metadata for PyPI distributions.
type PyPIFileMeta struct {
	OriginalName    string `json:"original_name,omitempty"`
	RequiresPython  string `json:"requires_python,omitempty"`
	Summary         string `json:"summary,omitempty"`
	MetadataVersion string `json:"metadata_version,omitempty"`
	FileType        string `json:"filetype,omitempty"`
	PyVersion       string `json:"pyversion,omitempty"`
}

// PyPISimpleFile is one file entry in a PEP 503 / PEP 691 project page.
type PyPISimpleFile struct {
	Filename       string
	URL            string
	SHA256         string
	RequiresPython string
}

// WantsPyPIJSON reports whether the Accept header requests PEP 691 JSON.
func WantsPyPIJSON(accept string) bool {
	return strings.Contains(accept, "application/vnd.pypi.simple.v1+json")
}

var pypiRootTmpl = template.Must(template.New("pypi-root").Parse(`<!DOCTYPE html>
<html>
  <head>
    <meta name="pypi:repository-version" content="1.1">
    <title>Simple Index</title>
  </head>
  <body>
{{range .}}    <a href="{{.}}/">{{.}}</a><br/>
{{end}}  </body>
</html>
`))

var pypiProjectTmpl = template.Must(template.New("pypi-project").Parse(`<!DOCTYPE html>
<html>
  <head>
    <meta name="pypi:repository-version" content="1.1">
    <title>Links for {{.Name}}</title>
  </head>
  <body>
    <h1>Links for {{.Name}}</h1>
{{range .Files}}    <a href="{{.URL}}#sha256={{.SHA256}}"{{if .RequiresPython}} data-requires-python="{{.RequiresPython}}"{{end}}>{{.Filename}}</a><br/>
{{end}}  </body>
</html>
`))

// BuildPyPISimpleRootHTML renders the PEP 503 root simple index HTML page.
func BuildPyPISimpleRootHTML(projects []string) []byte {
	var buf bytes.Buffer
	_ = pypiRootTmpl.Execute(&buf, projects)
	return buf.Bytes()
}

// BuildPyPISimpleRootJSON renders the PEP 691 root simple index JSON response.
func BuildPyPISimpleRootJSON(projects []string) []byte {
	type proj struct {
		Name string `json:"name"`
	}
	list := make([]proj, 0, len(projects))
	for _, p := range projects {
		list = append(list, proj{Name: p})
	}
	b, _ := json.Marshal(map[string]any{
		"meta":     map[string]string{"api-version": "1.1"},
		"projects": list,
	})
	return b
}

// BuildPyPISimpleProjectHTML renders the PEP 503 per-project HTML page.
func BuildPyPISimpleProjectHTML(name string, files []PyPISimpleFile) []byte {
	var buf bytes.Buffer
	_ = pypiProjectTmpl.Execute(&buf, struct {
		Name  string
		Files []PyPISimpleFile
	}{Name: name, Files: files})
	return buf.Bytes()
}

// BuildPyPISimpleProjectJSON renders the PEP 691 per-project JSON response.
func BuildPyPISimpleProjectJSON(name string, files []PyPISimpleFile) []byte {
	type item struct {
		Filename       string            `json:"filename"`
		URL            string            `json:"url"`
		Hashes         map[string]string `json:"hashes"`
		RequiresPython string            `json:"requires-python,omitempty"`
	}
	list := make([]item, 0, len(files))
	for _, f := range files {
		list = append(list, item{
			Filename:       f.Filename,
			URL:            f.URL,
			Hashes:         map[string]string{"sha256": f.SHA256},
			RequiresPython: f.RequiresPython,
		})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{
		"meta":  map[string]string{"api-version": "1.1"},
		"name":  name,
		"files": list,
	})
	return bytes.TrimSpace(buf.Bytes())
}
