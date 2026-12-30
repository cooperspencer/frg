package store

import "testing"

func TestCacheScope(t *testing.T) {
	t.Parallel()

	s, _ := tempStore(t)
	ctx := t.Context()
	u, err := s.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	var old string
	for range 2 {
		r, err := s.CreateRepo(ctx, u.ID, "tool", "", true, 0, "main")
		if err != nil {
			t.Fatal(err)
		}
		scope, err := s.CacheScope(ctx, r.ID)
		if err != nil || scope == "" || scope == old {
			t.Fatalf("new repo scope %q, old %q: %v", scope, old, err)
		}
		if again, err := s.CacheScope(ctx, r.ID); err != nil || again != scope {
			t.Errorf("unstable scope %q != %q: %v", again, scope, err)
		}
		if err := s.DeleteRepo(ctx, r.ID); err != nil {
			t.Fatal(err)
		}
		old = scope
	}
}
