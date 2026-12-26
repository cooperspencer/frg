package e2e

import (
	"context"
	"testing"
)

// TestWebRepoCounts: the numbers include only what the viewer may see.
func TestWebRepoCounts(t *testing.T) {
	e := webEnv(t, nil)
	ctx := context.Background()
	alice, _ := e.f.Store.CreateUser(ctx, "alice", false, false)
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	for name, private := range map[string]bool{"one": false, "two": false, "secret": true} {
		if _, err := e.f.CreateRepo(ctx, alice, "alice", name, "", private); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.f.CreateRepo(ctx, bob, "bob", "tool", "", false); err != nil {
		t.Fatal(err)
	}
	num := func(n string) string { return `Repositories <span class="reptotal">` + n + `</span>` }

	a := e.signIn(t, alice)
	_, body, _ := a.get("/")
	has(t, "alice's start page", body, num("4"), "3 of them yours")
	_, body, _ = a.get("/alice")
	has(t, "alice's profile, by alice", body, num("3"))

	b := e.signIn(t, bob)
	_, body, _ = b.get("/")
	has(t, "bob's start page", body, num("3"), "1 of them yours")
	_, body, _ = b.get("/alice")
	has(t, "alice's profile, by bob", body, num("2"))

	_, body, _ = e.page("/")
	has(t, "signed out", body, num("3"))
	hasNot(t, "signed out", body, "yours")
}
