package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
)

// TestTagProtection: new repositories protect v*. Nobody moves or deletes such
// a tag through git or any interface, until an admin changes the rule.
func TestTagProtection(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	tok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	f.Store.SetCollaborator(ctx, r.ID, bob.ID, "write")

	work := e.push(t, "admin/app", map[string]string{"a": "1"})
	url := strings.Replace(e.srv.URL, "://", "://bob:"+tok+"@", 1) + "/admin/app.git"
	push := func(refspec ...string) (string, error) {
		c := exec.Command("git", append([]string{"push", url}, refspec...)...)
		c.Dir, c.Env = work, append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		out, err := c.CombinedOutput()
		return string(out), err
	}
	at := func(ref string) string {
		sha, _ := f.Git(r).ResolveRef(ctx, ref)
		return sha
	}
	refused := func(what, want string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}

	// git
	if out, err := push("main:refs/tags/v1", "main:refs/tags/nightly"); err != nil {
		t.Fatalf("creating tags: %v\n%s", err, out)
	}
	first := at("refs/tags/v1")
	os.WriteFile(filepath.Join(work, "a"), []byte("2"), 0o644)
	git(t, work, "commit", "-qam", "second")
	out, err := push("HEAD:main", "+HEAD:refs/tags/v1")
	if err == nil || !strings.Contains(out, "tag v1 is protected and can't be moved") || strings.Contains(out, "pull request") {
		t.Errorf("moving v1: %v\n%s", err, out)
	}
	if out, err = push(":refs/tags/v1"); err == nil || !strings.Contains(out, "tag v1 is protected and can't be deleted") {
		t.Errorf("deleting v1: %v\n%s", err, out)
	}
	if out, err = push("HEAD:main", "+HEAD:refs/tags/nightly"); err != nil {
		t.Errorf("moving another tag: %v\n%s", err, out)
	}
	if at("refs/tags/v1") != first || at("refs/tags/nightly") == first {
		t.Error("v1 changed, or nightly didn't")
	}

	// the service, which every interface uses
	refused("DeleteTag, writer", "can't be deleted", f.DeleteTag(ctx, bob, r, "v1"))
	refused("DeleteTag, admin", "can't be deleted", f.DeleteTag(ctx, e.admin, r, "v1"))
	if err := f.CreateTag(ctx, bob, r, "v2", "main", "two"); err != nil {
		t.Errorf("a writer creates a version: %v", err)
	}
	b := e.signIn(t, bob)
	b.ok("web UI", 422, "")(b.post("/admin/app/tags", "do", "delete", "id", "v1"))
	has(t, "tags page", b.ok("tags", 200, "")(b.get("/admin/app/tags")), ">protected<")

	// only admins create versions, set over SSH
	cli := func(u *store.User, line ...string) (int, string) {
		var out bytes.Buffer
		c := &sshd.CLI{F: f, User: u, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
		return c.Run(line), out.String()
	}
	if code, out := cli(bob, "protect", "set", "--tag", "--allow-delete", "admin/app", "v*"); code == 0 {
		t.Errorf("a writer changed the rule: %s", out)
	}
	if code, out := cli(e.admin, "protect", "set", "--tag", "--checks", "ci", "admin/app", "v*"); code == 0 || !strings.Contains(out, "for branches") {
		t.Errorf("checks for a tag: %d %s", code, out)
	}
	if code, out := cli(e.admin, "protect", "set", "--tag", "--push", "admin", "admin/app", "v*"); code != 0 || !strings.Contains(out, "protected tags v*: admins create them") {
		t.Errorf("protect set --tag: %d %s", code, out)
	}
	_, list := cli(bob, "protect", "list", "admin/app")
	has(t, "protect list", list, "tags v*", "admins create them · no moving · no delete")
	refused("CreateTag, writer", "only repository admins may create it", f.CreateTag(ctx, bob, r, "v3", "main", ""))
	_, err = f.CreateRelease(ctx, bob, r, "v3", "main", "Three", "")
	refused("CreateRelease, writer", "only repository admins may create it", err)
	if rels, _ := f.Store.Releases(ctx, r.ID); len(rels) != 0 || at("refs/tags/v3") != "" {
		t.Error("the refused release left something behind")
	}
	if _, err := f.CreateRelease(ctx, bob, r, "v2", "", "Two", ""); err != nil {
		t.Errorf("a release of an existing tag: %v", err)
	}
	if out, err := push("HEAD:refs/tags/v3"); err == nil || !strings.Contains(out, "only repository admins may create it") {
		t.Errorf("pushing v3: %v\n%s", err, out)
	}
	asBob := &env{t: t, f: f, srv: e.srv, token: tok}
	if c := asBob.api("DELETE", "/api/v1/repos/admin/app/protections/refs/tags/v*", nil, nil); c != 403 {
		t.Errorf("a writer removes the rule: %d", c)
	}

	// the API: allow deletion, then remove the rule
	var rule protect.Rule
	if c := e.api("PUT", "/api/v1/repos/admin/app/protections/refs/tags/v*", map[string]any{"allow_delete": true}, &rule); c != 200 || !rule.AllowDelete || rule.BlockOnChanges || rule.Pattern != "refs/tags/v*" {
		t.Errorf("PUT: %d %+v", c, rule)
	}
	if err := f.DeleteTag(ctx, bob, r, "v1"); err != nil {
		t.Errorf("deleting is allowed now: %v", err)
	}
	if c := e.api("DELETE", "/api/v1/repos/admin/app/protections/refs/tags/v*", nil, nil); c != 204 {
		t.Errorf("DELETE: %d", c)
	}
	if out, err := push("+HEAD~1:refs/tags/v2"); err != nil {
		t.Errorf("without a rule: %v\n%s", err, out)
	}

	// forks are new repositories too
	fork, err := f.Fork(ctx, bob, r, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if rules, _ := f.Protections(ctx, bob, fork); len(rules) != 1 || rules[0].Pattern != "refs/tags/v*" {
		t.Errorf("rules of a fork: %+v", rules)
	}
}
