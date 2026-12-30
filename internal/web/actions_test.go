package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
)

// Verify both route registration and the other frontends named in the
// action table. No network or running forge is needed.
func TestActionTable(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	(&Server{F: &forge.Forge{}}).apiRoutes(mux)
	sources := map[string]string{}
	for _, pkg := range []string{"sshd", "tui", "webui"} {
		files, _ := filepath.Glob("../" + pkg + "/*.go")
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			sources[pkg] += string(b)
		}
	}
	count := 0
	for line := range strings.SplitSeq(APIDocs, "\n") {
		cols := strings.Split(line, " | ")
		if len(cols) != 6 || strings.HasPrefix(cols[0], "| Action") || strings.HasPrefix(cols[0], "| ---") {
			continue
		}
		count++
		action := strings.TrimPrefix(cols[0], "| ")
		pattern := strings.Replace(cols[1], ".../", "/api/v1/repos/{owner}/{repo}/", 1)
		method, path, _ := strings.Cut(pattern, " ")
		req := httptest.NewRequest(method, path, nil)
		if _, got := mux.Handler(req); got != pattern {
			t.Errorf("%s: registered as %q", pattern, got)
		}
		for i, pkg := range []string{"sshd", "tui", "webui"} {
			if strings.Contains(sources[pkg], "."+action) != strings.HasPrefix(cols[3+i], "yes") {
				t.Errorf("update %s for %s", action, pkg)
			}
		}
	}
	if count < 18 {
		t.Fatalf("missing action rows: %d", count)
	}
}
