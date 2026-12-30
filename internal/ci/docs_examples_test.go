package ci

import (
	"os"
	"strings"
	"testing"
)

// TestDocsCICDYAMLExamples parses every full pipeline YAML example in
// docs/ci-cd.md to guarantee documented examples stay valid under strict rules.
func TestDocsCICDYAMLExamples(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../docs/ci-cd.md")
	if err != nil {
		t.Fatalf("read docs/ci-cd.md: %v", err)
	}
	parts := strings.Split(string(raw), "```yaml\n")
	tested := 0
	for i := 1; i < len(parts); i++ {
		code, _, ok := strings.Cut(parts[i], "\n```")
		if !ok {
			continue
		}
		if !strings.Contains(code, "\njobs:") {
			continue // snippet showing header keys only
		}
		tested++
		if _, err := Parse([]byte(code)); err != nil {
			t.Errorf("docs/ci-cd.md yaml block #%d failed validation: %v\n---\n%s", tested, err, code)
		}
	}
	if tested < 3 {
		t.Fatalf("expected at least 3 full pipeline examples in docs/ci-cd.md, found %d", tested)
	}
}
