package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestWebAndAPIFileEditor(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	b := e.signIn(t, e.admin)

	// 1. Create an empty repo via Web UI and verify "Create a new file" CTA is shown.
	b.ok("create repo", 200, "/admin/notes")(b.post("/-/new", "owner", "admin", "name", "notes"))
	emptyPage := b.ok("empty tree", 200, "/admin/notes")(b.get("/admin/notes"))
	has(t, "empty repo new file link", emptyPage, "/admin/notes/new/main", "Create a new file")

	// 2. Create README.md on the empty repo through the Web UI file editor.
	newForm := b.ok("new file form", 200, "/admin/notes/new/main")(b.get("/admin/notes/new/main"))
	has(t, "new file form", newForm, "New file", `name="path"`, `name="body"`)
	blobPage := b.ok("commit new file", 200, "/admin/notes/blob/main/README.md")(b.post(
		"/admin/notes/new/main",
		"branch", "main",
		"empty", "1",
		"path", "README.md",
		"body", "# Notes\r\nHello world\r\n",
		"message", "Initial README",
	))
	has(t, "blob view has Edit and Delete", blobPage, "Hello world", "/admin/notes/edit/main/README.md", "Delete")

	// Verify LF line endings (no stray \r from HTML textarea submission).
	repo, err := e.f.Store.RepoByName(ctx, "admin", "notes")
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := e.f.Git(repo).Blob(ctx, "refs/heads/main", "README.md", 1024)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "# Notes\nHello world\n" {
		t.Fatalf("saved content = %q, want LF-normalized text", string(raw))
	}

	// 3. Edit README.md in place via the Web UI.
	head, err := e.f.Git(repo).ResolveRef(ctx, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	editForm := b.ok("edit form", 200, "/admin/notes/edit/main/README.md")(b.get("/admin/notes/edit/main/README.md"))
	has(t, "edit form prefilled", editForm, "Edit file", "Hello world", head)

	editedPage := b.ok("commit edit", 200, "/admin/notes/blob/main/README.md")(b.post(
		"/admin/notes/edit/main/README.md",
		"branch", "main",
		"old_path", "README.md",
		"head", head,
		"path", "README.md",
		"body", "# Notes\r\nEdited on the fly!\r\n",
		"message", "Edit README in web UI",
		"target", "direct",
	))
	has(t, "edited blob view", editedPage, "Edited on the fly!")

	// 4. Edit onto a new branch + Pull Request from the Web UI.
	head2, _ := e.f.Git(repo).ResolveRef(ctx, "refs/heads/main")
	prPage := b.ok("edit as PR", 200, "/admin/notes/pulls/1")(b.post(
		"/admin/notes/edit/main/README.md",
		"branch", "main",
		"old_path", "README.md",
		"head", head2,
		"path", "README.md",
		"body", "# Notes\r\nProposed via PR\r\n",
		"message", "Propose README tweak",
		"target", "pr",
		"new_branch", "readme-tweak",
	))
	has(t, "PR page", prPage, "Propose README tweak")

	// 5. Delete file via Web UI.
	treeAfterDel := b.ok("delete file", 200, "/admin/notes/tree/main")(b.post(
		"/admin/notes/delete/main/README.md",
		"head", head2,
		"message", "Remove README",
	))
	hasNot(t, "deleted file gone from tree", treeAfterDel, "README.md")

	// 6. REST API PUT & DELETE /api/v1/repos/{owner}/{repo}/contents/{path...}.
	code, body := apiJSON(t, "PUT", e.srv.URL+"/api/v1/repos/admin/notes/contents/src/hello.txt", e.token, map[string]any{
		"branch":   "main",
		"content":  base64.StdEncoding.EncodeToString([]byte("api content\n")),
		"encoding": "base64",
		"message":  "Create via API",
	})
	if code != 200 {
		t.Fatalf("PUT contents: %d %s", code, body)
	}
	var putRes struct {
		SHA    string `json:"sha"`
		Branch string `json:"branch"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal(body, &putRes); err != nil || putRes.SHA == "" || putRes.Path != "src/hello.txt" {
		t.Fatalf("unexpected PUT response: %s", body)
	}
	gotAPI, _, err := e.f.Git(repo).Blob(ctx, "refs/heads/main", "src/hello.txt", 1024)
	if err != nil || string(gotAPI) != "api content\n" {
		t.Fatalf("API file content = %q, err=%v", string(gotAPI), err)
	}

	code, body = apiJSON(t, "DELETE", e.srv.URL+"/api/v1/repos/admin/notes/contents/src/hello.txt?branch=main", e.token, map[string]any{
		"expect":  putRes.SHA,
		"message": "Delete via API",
	})
	if code != 200 || !strings.Contains(string(body), `"path": "src/hello.txt"`) {
		t.Fatalf("DELETE contents: %d %s", code, body)
	}
	if _, _, err := e.f.Git(repo).Blob(ctx, "refs/heads/main", "src/hello.txt", 1024); err == nil {
		t.Fatalf("src/hello.txt still exists after API delete")
	}
}
