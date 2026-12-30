package ci

import (
	"strings"
	"testing"
)

const downloadBase = `
jobs:
  build:
    image: alpine
    matrix: {os: [linux, mac]}
    steps: [make]
    artifacts: [app]
  deploy:
    image: alpine
    needs: build
`

func TestDownloadParse(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(downloadBase + `    matrix: {os: [linux, mac]}
    download:
      - build
      - job: build
        artifacts: app
        matrix: {os: "${{ matrix.os }}"}
        path: in/${{ matrix.os }}
    steps: [deploy]
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Warnings) > 0 {
		t.Errorf("warnings: %v", p.Warnings)
	}
	var got []Download
	for _, s := range p.Expand("ci") {
		if s.Key == "deploy" && s.Matrix["os"] == "mac" {
			got = s.Downloads
		}
	}
	if len(got) != 2 || got[0].Job != "build" || len(got[0].Matrix) != 0 ||
		got[1].Matrix["os"] != "mac" || got[1].Path != "in/mac" || got[1].Artifacts[0] != "app" {
		t.Fatalf("downloads: %+v", got)
	}
	if !got[1].Selects("build", map[string]string{"os": "mac"}) || got[1].Selects("build", map[string]string{"os": "linux"}) ||
		!got[0].Selects("build", nil) || got[0].Selects("other", nil) {
		t.Error("Selects")
	}
	if !got[0].Wants("x") || !got[1].Wants("app") || got[1].Wants("x") {
		t.Error("Wants")
	}
}

func TestDownloadValidation(t *testing.T) {
	t.Parallel()

	for want, yml := range map[string]string{
		"not in needs":            "    download: [other]\n",
		"no matrix key":           "    download: [{job: build, matrix: {arch: x}}]\n",
		"no matrix cell":          "    download: [{job: build, matrix: {os: bsd}}]\n",
		"no matrix value":         "    download: [{job: build, matrix: {os: '${{ matrix.os }}'}}]\n",
		"not a matrix value":      "    download: [{job: build, matrix: {os: '${{ other.os }}'}}]\n",
		"inside the workspace":    "    download: [{job: build, path: ../x}]\n",
		"inside the workspace ":   "    download: [{job: build, path: /etc}]\n",
		"invalid artifact name":   "    download: [{job: build, artifacts: [a/b]}]\n",
		"too many download":       "    download: [" + strings.Repeat("build,", MaxJobDownloads) + "build]\n",
		"too many artifact names": "    download: [{job: build, artifacts: [" + strings.Repeat("a,", MaxDownloadNames) + "a]}]\n",
	} {
		yml := strings.Replace(downloadBase, "  deploy:\n", "  other:\n    image: alpine\n    steps: [x]\n  deploy:\n", 1) + yml + "    steps: [x]\n"
		_, err := Parse([]byte(yml))
		if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(want)) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestValidWorkspacePath(t *testing.T) {
	t.Parallel()

	for p, ok := range map[string]bool{"": true, "a/b": true, "./a/../b": true, ".": true, "..": false, "a/../../b": false, "/a": false, `a\b`: false} {
		if ValidWorkspacePath(p) != ok {
			t.Errorf("%q: want %v", p, ok)
		}
	}
}
