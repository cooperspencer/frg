package ci

import "testing"

// Repositories set up before the rename to frg keep their .forge pipelines.
func TestLegacyNames(t *testing.T) {
	t.Parallel()

	for p, want := range map[string]bool{
		".frg.yml": true, ".frg/pipelines/a.yml": true, ".frg/pipelines/b.yaml": true,
		".forge.yml": true, ".forge/pipelines/a.yml": true,
		".frg/pipelines/x/a.yml": false, ".forge/pipelines/a.txt": false, "frg.yml": false,
	} {
		if got := IsPipelineFile(p); got != want {
			t.Errorf("IsPipelineFile(%q) = %v, want %v", p, got, want)
		}
	}
	if pipelineName(LegacyRootFile, nil) != "default" {
		t.Error("the legacy root file should be the default pipeline")
	}
	for _, n := range []string{"FRG_X", "FORGE_X", "frg_token", "forge_sha"} {
		if _, err := NormalizeSecretName(n); err == nil {
			t.Errorf("secret name %q should be reserved", n)
		}
	}
}
