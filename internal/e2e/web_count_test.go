package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestWebRepoCounts: the numbers include only what the viewer may see.
func TestWebRepoCounts(t *testing.T) {
	t.Parallel()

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

// TestWebRepoPagination covers multi-page repository lists and server-side
// filtering on both the home page and owner profiles.
func TestWebRepoPagination(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	alice, _ := e.f.Store.CreateUser(ctx, "alice", false, false)
	bob, _ := e.f.Store.CreateUser(ctx, "bob", false, false)
	for i := 1; i <= 35; i++ {
		desc := "general library"
		if i == 1 || i == 35 {
			desc = "special needle"
		}
		if _, err := e.f.CreateRepo(ctx, alice, "alice", fmt.Sprintf("repo-%02d", i), desc, false); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 25; i++ {
		if _, err := e.f.CreateRepo(ctx, bob, "bob", fmt.Sprintf("tool-%02d", i), "bob utility", false); err != nil {
			t.Fatal(err)
		}
	}
	num := func(n string) string { return `Repositories <span class="reptotal">` + n + `</span>` }
	rowCount := func(body string) int { return strings.Count(body, `class="rn"`) }

	a := e.signIn(t, alice)

	// Home page 1: 25 of 60, accurate total & owner count, pager links 1..3
	_, body, _ := a.get("/")
	has(t, "home p1", body, num("60"), "35 of them yours", `href="?page=2"`, `href="?page=3"`, `aria-current="page">1<`)
	if got := rowCount(body); got != 25 {
		t.Fatalf("home p1 rows = %d, want 25", got)
	}

	// Home page 2: next 25, still shows total 60 and 35 yours
	_, body, _ = a.get("/?page=2")
	has(t, "home p2", body, num("60"), "35 of them yours", `href="?page=1"`, `href="?page=3"`, `aria-current="page">2<`)
	if got := rowCount(body); got != 25 {
		t.Fatalf("home p2 rows = %d, want 25", got)
	}

	// Home page 3 & out-of-range page clamping: final 10 repos
	for _, path := range []string{"/?page=3", "/?page=99"} {
		_, body, _ = a.get(path)
		has(t, path, body, num("60"), `href="?page=2"`, `aria-current="page">3<`)
		if got := rowCount(body); got != 10 {
			t.Fatalf("%s rows = %d, want 10", path, got)
		}
	}

	// Server-side filter finds repos across pages
	_, body, _ = a.get("/?q=needle")
	has(t, "home filter", body, num("2"), "repo-01", "repo-35", `href="/">Clear</a>`)
	hasNot(t, "home filter single page", body, `class="pager"`)

	// Filter with >25 matches preserves ?q= in pagination links
	_, body, _ = a.get("/?q=alice")
	has(t, "home filter paged", body, num("35"), `href="?page=2&amp;q=alice"`)
	if got := rowCount(body); got != 25 {
		t.Fatalf("home ?q=alice p1 rows = %d, want 25", got)
	}
	_, body, _ = a.get("/?q=alice&page=2")
	has(t, "home filter p2", body, num("35"), `href="?page=1&amp;q=alice"`)
	if got := rowCount(body); got != 10 {
		t.Fatalf("home ?q=alice p2 rows = %d, want 10", got)
	}

	// Empty filter match shows helpful empty state, not "No repositories yet"
	_, body, _ = a.get("/?q=doesnotexist")
	has(t, "home no match", body, num("0"), "No repositories match", `href="/">Show all</a>`)
	hasNot(t, "home no match not hero", body, "No repositories yet")

	// Owner page pagination & filtering
	_, body, _ = a.get("/alice")
	has(t, "owner p1", body, num("35"), `href="?page=2"`)
	if got := rowCount(body); got != 25 {
		t.Fatalf("owner p1 rows = %d, want 25", got)
	}
	_, body, _ = a.get("/alice?page=2")
	has(t, "owner p2", body, num("35"), `href="?page=1"`)
	if got := rowCount(body); got != 10 {
		t.Fatalf("owner p2 rows = %d, want 10", got)
	}
	_, body, _ = a.get("/alice?q=needle")
	has(t, "owner filter", body, num("2"), "repo-01", "repo-35", `href="/alice">Clear</a>`)
	_, body, _ = a.get("/alice?q=missing")
	has(t, "owner no match", body, num("0"), "No repositories match", `href="/alice">Show all</a>`)
}
