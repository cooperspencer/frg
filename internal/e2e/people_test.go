package e2e

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
)

// TestSameRulesEverywhere: what the web UI refuses, the API and the SSH
// commands refuse too, and access changes show up in the activity.
func TestSameRulesEverywhere(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	f.Store.CreateUser(ctx, "bob", false, false)
	if _, err := f.CreateOrg(ctx, e.admin, "acme"); err != nil {
		t.Fatal(err)
	}
	b := e.signIn(t, e.admin)
	cli := func(local bool, line ...string) string {
		var out bytes.Buffer
		c := &sshd.CLI{F: f, User: e.admin, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx, Local: local}
		if c.Run(line) == 0 {
			return "ok"
		}
		return out.String()
	}
	const at = "/api/v1/repos/admin/app/collaborators/"

	// an organization as collaborator
	b.ok("web UI", 422, "")(b.post("/admin/app/settings/access", "do", "set", "user", "acme", "role", "write"))
	if c := e.api("PUT", at+"acme", map[string]string{"role": "write"}, nil); c < 400 {
		t.Errorf("API: an organization became a collaborator: %d", c)
	}
	has(t, "SSH", cli(false, "repo", "collab", "admin/app", "acme", "write"), "unknown user")
	if c := e.api("PUT", at+"nobody", map[string]string{"role": "write"}, nil); c != 404 {
		t.Errorf("API, unknown user: %d", c)
	}

	// granting and removing access is recorded, once each
	if c := e.api("PUT", at+"bob", map[string]string{"role": "write"}, nil); c != 204 {
		t.Errorf("API, grant: %d", c)
	}
	for range 2 { // removing twice is fine, and one event
		if c := e.api("DELETE", at+"bob", nil, nil); c != 204 {
			t.Errorf("API, remove: %d", c)
		}
	}
	evs, _ := f.Store.FeedIn(ctx, []*store.Repo{r}, 20)
	var got []string
	for _, ev := range evs {
		if ev.Kind == "access" {
			got = append(got, ev.Summary)
		}
	}
	if s := strings.Join(got, "; "); s != "admin removed the write access of bob; admin granted bob write access" {
		t.Errorf("events: %s", s)
	}

	// admin flags
	has(t, "an organization as admin", cli(false, "user", "admin", "acme", "true"), "can't be an admin")
	has(t, "own flag", cli(false, "user", "admin", "admin", "false"), "your own admin flag")
	has(t, "frg admin, the last admin", cli(true, "user", "admin", "admin", "false"), "another site admin")
	if s := cli(false, "user", "admin", "bob", "true"); s != "ok" {
		t.Errorf("a second admin: %s", s)
	}
	if s := cli(true, "user", "admin", "admin", "false"); s != "ok" {
		t.Errorf("frg admin, with another admin left: %s", s)
	}
	b.ok("revoked session", 200, "/-/login?next=%2F-%2Fadmin%2Fusers")(b.get("/-/admin/users"))
	b = e.signIn(t, e.admin)
	has(t, "no longer an admin", b.ok("admin area", 404, "")(b.get("/-/admin/users")), "404")
	has(t, "the last owner", cli(false, "org", "remove", "acme", "admin"), "needs an owner")
}
