package ci

import (
	"bytes"
	"os"
	"testing"
)

func TestRepoPerfPipelineIsValid(t *testing.T) {
	for _, rel := range []string{
		"../../.frg.yml",
		"../../.frg/pipelines/docker.yml",
		"../../.frg/pipelines/perf.yml",
	} {
		b, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		p, err := Parse(b)
		if err != nil {
			t.Fatalf("%s failed strict validation: %v", rel, err)
		}
		if len(p.Jobs) == 0 {
			t.Fatalf("expected at least one job in %s", rel)
		}
		if rel == "../../.frg/pipelines/perf.yml" && (p.On == nil || !p.On.Manual || len(p.On.Schedule) == 0) {
			t.Fatalf("expected manual and schedule triggers in perf.yml, got %+v", p.On)
		}
	}
}

func TestLogStoreReadTail(t *testing.T) {
	ls, err := NewLogStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("0123456789\n"), 200) // 2200 bytes
	if err := ls.Append(42, payload); err != nil {
		t.Fatal(err)
	}
	b, cut, err := ls.ReadTail(42, 4096)
	if err != nil || cut || !bytes.Equal(b, payload) {
		t.Fatalf("ReadTail(4096) = len %d cut=%v err=%v", len(b), cut, err)
	}
	b, cut, err = ls.ReadTail(42, 100)
	if err != nil || !cut || len(b) != 100 || !bytes.Equal(b, payload[len(payload)-100:]) {
		t.Fatalf("ReadTail(100) = len %d cut=%v err=%v", len(b), cut, err)
	}
	// Missing log returns empty, non-truncated, nil error.
	b, cut, err = ls.ReadTail(999, 100)
	if err != nil || cut || len(b) != 0 {
		t.Fatalf("ReadTail(missing) = len %d cut=%v err=%v", len(b), cut, err)
	}
}
