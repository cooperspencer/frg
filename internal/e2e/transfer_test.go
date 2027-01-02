package e2e

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func TestTransferRepository(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	user := func(name string) *store.User {
		u, err := f.Store.CreateUser(ctx, name, false, false)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	alice, bob, carol, dave := user("alice"), user("bob"), user("carol"), user("dave")
	acme, err := f.CreateOrg(ctx, alice, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetOrgMember(ctx, alice, acme, "bob", "member"); err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, alice, "alice", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.EditFile(ctx, alice, r, forge.FileEdit{Branch: "main", Path: "README", Content: []byte("hi")}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.SaveWikiPage(ctx, alice, r, forge.WikiEdit{Name: "Home", Content: "wiki"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateIssue(ctx, alice, r, "One", ""); err != nil {
		t.Fatal(err)
	}
	for name, role := range map[string]string{"carol": "admin", "dave": "read"} {
		if err := f.SetCollaborator(ctx, alice, r, name, role); err != nil {
			t.Fatal(err)
		}
	}
	for _, o := range []*store.User{alice, acme} {
		if err := f.SetOwnerSecret(ctx, alice, o, "OF", o.Name, nil); err != nil {
			t.Fatal(err)
		}
	}
	p := &reg{t: t, base: e.srv.URL, user: "admin", pass: e.token}
	if resp, _ := p.do("PUT", "/api/packages/alice/generic/app/1.0/f", []byte("data"), nil); resp.StatusCode != 201 {
		t.Fatalf("upload: %d", resp.StatusCode)
	}
	pkg, err := f.Store.PackageByName(ctx, alice.ID, "generic", "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetPackageRepo(ctx, pkg.ID, r.ID); err != nil {
		t.Fatal(err)
	}

	// Who may: only somebody who manages both owners. An admin of the
	// repository could take it, and a member could bring admins into acme.
	bobs, err := f.CreateRepo(ctx, bob, "bob", "tool", "", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		u  *store.User
		r  *store.Repo
		to string
	}{{carol, r, "carol"}, {dave, r, "dave"}, {alice, r, "bob"}, {bob, bobs, "acme"}, {nil, r, "acme"}} {
		if err := f.TransferRepo(ctx, x.u, x.r, x.to); !errors.Is(err, forge.ErrForbidden) && !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%v transfers %s to %s: %v", x.u, x.r.FullName(), x.to, err)
		}
	}
	if err := f.TransferRepo(ctx, bob, r, "bob"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a stranger learns that it exists: %v", err)
	}
	for _, to := range []string{"alice", "nobody", ""} {
		if err := f.TransferRepo(ctx, alice, r, to); err == nil {
			t.Errorf("transferred to %q", to)
		}
	}
	if got, err := f.TransferTargets(ctx, alice, r); err != nil || strings.Join(got, ",") != "acme" {
		t.Errorf("targets: %v %v", got, err)
	}
	if got, err := f.TransferTargets(ctx, carol, r); err != nil || len(got) != 0 {
		t.Errorf("targets of an admin: %v %v", got, err)
	}

	// the name is taken: nothing happens
	taken, err := f.CreateRepo(ctx, alice, "acme", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.TransferRepo(ctx, alice, r, "acme"); err == nil {
		t.Error("transferred over another repository")
	}
	if got, err := f.Store.RepoByID(ctx, r.ID); err != nil || got.Owner != "alice" {
		t.Errorf("after a failure: %+v %v", got, err)
	}
	if err := f.DeleteRepo(ctx, alice, taken); err != nil {
		t.Fatal(err)
	}

	// web
	a := e.signIn(t, alice)
	has(t, "settings", a.ok("settings", 200, "")(a.get("/alice/app/settings")), "Transfer</h2>", `<option value="acme">`)
	a.ok("transfer", 200, "/acme/app/settings")(a.post("/alice/app/settings", "do", "transfer", "owner", "acme"))
	a.ok("the old address", 404, "")(a.get("/alice/app"))
	has(t, "the file", a.ok("the file", 200, "")(a.get("/acme/app/blob/main/README")), "hi")
	has(t, "the wiki", a.ok("the wiki", 200, "")(a.get("/acme/app/wiki")), "wiki")
	has(t, "the issue", a.ok("the issue", 200, "")(a.get("/acme/app/issues/1")), "One")
	if _, err := os.Stat(f.Cfg.Path("repos", "alice", "app.git")); !os.IsNotExist(err) {
		t.Errorf("old directory: %v", err)
	}
	if r, err = f.Store.RepoByID(ctx, r.ID); err != nil || r.FullName() != "acme/app" || !r.OwnerIsOrg {
		t.Fatalf("after: %+v %v", r, err)
	}
	for u, want := range map[*store.User]store.Access{alice: store.AccessAdmin, bob: store.AccessWrite, carol: store.AccessAdmin, dave: store.AccessRead} {
		if got := f.AccessLevel(ctx, u, r); got != want {
			t.Errorf("%s has %s access, want %s", u.Name, got, want)
		}
	}
	if s, err := f.JobSecrets(ctx, r, &store.Run{}, []string{"OF"}); err != nil || s.Values["OF"] != "acme" {
		t.Errorf("secret: %+v %v", s, err)
	}
	if pkg, err = f.Store.PackageByName(ctx, alice.ID, "generic", "app"); err != nil || pkg.RepoID != 0 {
		t.Errorf("package: %+v %v", pkg, err)
	}

	// API and SSH, back and forth; an old token for acme/app doesn't move it
	tok, err := f.Store.CreateAccessToken(ctx, alice.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		FullName string `json:"full_name"`
	}
	if code := e.apiAs(tok, "POST", "/api/v1/repos/acme/app/transfer", map[string]any{"owner": "alice"}, &d); code != 200 || d.FullName != "alice/app" {
		t.Errorf("POST transfer: %d %+v", code, d)
	}
	if code := e.apiAs(tok, "POST", "/api/v1/repos/alice/app/transfer", map[string]any{"owner": "dave"}, nil); code != 403 {
		t.Errorf("POST transfer to somebody else: %d", code)
	}
	if code, out := e.cliAs(alice, "repo", "transfer", "alice/app", "dave"); code == 0 || !strings.Contains(out, "organizations you own") {
		t.Errorf("repo transfer to somebody else: %d %s", code, out)
	}
	if code, out := e.cliAs(e.admin, "repo", "transfer", "alice/app", "dave"); code != 0 || !strings.Contains(out, "dave/app") {
		t.Errorf("repo transfer by a site admin: %d %s", code, out)
	}
	if cs, err := f.Store.Collaborators(ctx, r.ID); err != nil || len(cs) != 1 || cs[0].User.Name != "carol" {
		t.Errorf("collaborators: %+v %v", cs, err)
	}
	if r, _ = f.Store.RepoByID(ctx, r.ID); f.AccessLevel(ctx, alice, r) != store.AccessNone {
		t.Error("the old owner keeps access to a private repository")
	}

	// the files can't be moved: nothing happens
	old := f.RepoPath(r)
	if err := os.Rename(old, filepath.Join(t.TempDir(), "x")); err != nil {
		t.Fatal(err)
	}
	if err := f.TransferRepo(ctx, e.admin, r, "acme"); err == nil {
		t.Error("transferred without its files")
	}
	if got, err := f.Store.RepoByID(ctx, r.ID); err != nil || got.Owner != "dave" {
		t.Errorf("after a failed move: %+v %v", got, err)
	}
}
