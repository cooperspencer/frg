package ci

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDocsArtifactsAndCachesYAMLExamples validates every full pipeline YAML
// example in docs/artifacts-and-caches.md via ci.Parse so documentation never
// drifts from the real parser.
func TestDocsArtifactsAndCachesYAMLExamples(t *testing.T) {
	t.Parallel()

	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "artifacts-and-caches.md"))
	if err != nil {
		t.Fatalf("read docs/artifacts-and-caches.md: %v", err)
	}
	parts := strings.Split(string(b), "```yaml\n")
	parsed := 0
	for i := 1; i < len(parts); i++ {
		block, _, ok := strings.Cut(parts[i], "\n```")
		if !ok {
			continue
		}
		if !strings.Contains(block, "\njobs:") && !strings.HasPrefix(block, "jobs:") {
			continue
		}
		parsed++
		if _, err := Parse([]byte(block)); err != nil {
			t.Errorf("docs/artifacts-and-caches.md YAML pipeline example #%d failed Parse:\n%v\n---\n%s", parsed, err, block)
		}
	}
	if parsed < 4 {
		t.Fatalf("expected at least 4 full pipeline YAML examples (Go, Rust, Node.js, multi-arch), parsed %d", parsed)
	}
}
