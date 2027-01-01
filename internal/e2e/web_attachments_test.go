package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
)

const pngFile = "\x89PNG\r\n\x1a\nnot much of a picture"

// postFiles sends a form with files, as a browser does without a script.
func (b *browser) postFiles(path, field string, files [][2]string, kv ...string) (int, string, string) {
	b.t.Helper()
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	for i := 0; i < len(kv); i += 2 {
		m.WriteField(kv[i], kv[i+1])
	}
	for _, f := range files {
		w, _ := m.CreateFormFile(field, f[0])
		io.WriteString(w, f[1])
	}
	m.Close()
	req, _ := http.NewRequest("POST", b.base+path, &body)
	req.Header.Set("Content-Type", m.FormDataContentType())
	req.Header.Set("Origin", b.base)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	return b.do(req)
}

var attachmentPath = regexp.MustCompile(`/-/attachments/[0-9a-f]{32}`)

func TestWebAttachments(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.Attachments.MaxFileMB = 1 })
	ctx := context.Background()
	f := e.f
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	eve, _ := f.Store.CreateUser(ctx, "eve", false, false)
	if _, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false); err != nil {
		t.Fatal(err)
	}
	secret, err := f.CreateRepo(ctx, e.admin, "admin", "secret", "", true)
	if err != nil {
		t.Fatal(err)
	}
	a, b, x, out := e.signIn(t, e.admin), e.signIn(t, bob), e.signIn(t, eve), e.browser(t)

	// as the script does it
	code, body, _ := b.postFiles("/admin/app/attachments", "file", [][2]string{{"shot.png", pngFile}})
	var up struct{ Markdown string }
	if err := json.Unmarshal([]byte(body), &up); code != 201 || err != nil || !strings.HasPrefix(up.Markdown, "![shot.png](/-/attachments/") {
		t.Fatalf("upload: %d %s", code, body)
	}
	shot := attachmentPath.FindString(up.Markdown)
	b.ok("the author's preview", 200, "")(b.get(shot))
	a.ok("not posted yet", 404, "")(a.get(shot))
	if code, _, at := out.postFiles("/admin/app/attachments", "file", [][2]string{{"shot.png", pngFile}}); code == 201 {
		t.Errorf("signed out: %d at %s", code, at)
	}
	x.ok("no access", 404, "")(x.postFiles("/admin/secret/attachments", "file", [][2]string{{"shot.png", pngFile}}))
	b.ok("too large", 413, "")(b.postFiles("/admin/app/attachments", "file", [][2]string{{"big.bin", strings.Repeat("x", 1<<20+1)}}))
	b.ok("nothing", 422, "")(b.postFiles("/admin/app/attachments", "file", nil))

	page := b.ok("new issue", 200, "/admin/app/issues/1")(b.post("/admin/app/issues/new", "title", "Broken", "body", "See "+up.Markdown))
	has(t, "issue", page, `<img src="`+shot+`" alt="shot.png"`, `type="file" name="files" multiple data-max="1048576"`, `enctype="multipart/form-data"`, "up to 1 MB")
	has(t, "form", b.ok("form", 200, "")(b.get("/admin/app/issues/new")), `name="files"`)
	code, body, h := e.page(shot)
	if code != 200 || body != pngFile || h.Get("Content-Type") != "image/png" || !strings.HasPrefix(h.Get("Content-Disposition"), "inline") ||
		h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || !strings.Contains(h.Get("Cache-Control"), "private") {
		t.Errorf("signed out, public repository: %d %q %v", code, body, h)
	}

	// without a script: two files with a comment, one of them dangerous
	page = b.ok("comment", 200, "")(b.postFiles("/admin/app/issues/1/comment", "files", [][2]string{{"drawing.svg", "<svg xmlns='http://www.w3.org/2000/svg'/>"}, {"ä \"x\".log", "log"}}, "body", "More"))
	has(t, "comment", page, `>drawing.svg</a>`, "More")
	cs, err := f.Store.Comments(ctx, 1)
	if err != nil || len(cs) != 1 {
		t.Fatalf("comments: %v, %v", cs, err)
	}
	files := attachmentPath.FindAllString(cs[0].Body, -1)
	if len(files) != 2 {
		t.Fatalf("comment: %q", cs[0].Body)
	}
	for _, p := range files {
		if _, _, h := e.page(p); h.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment; filename") {
			t.Errorf("%s: %v", p, h)
		}
	}
	// a file is enough for a comment, and one that is too large posts nothing
	b.ok("file only", 200, "")(b.postFiles("/admin/app/issues/1/comment", "files", [][2]string{{"a.txt", "a"}}, "body", ""))
	b.ok("too large", 413, "")(b.postFiles("/admin/app/issues/1/comment", "files", [][2]string{{"big.bin", strings.Repeat("x", 1<<20+1)}}, "body", "lost?"))
	b.ok("far too large", 413, "")(b.postFiles("/admin/app/issues/1/comment", "files", [][2]string{{"big.bin", strings.Repeat("x", 6<<20)}}, "body", "lost?"))
	if cs, _ = f.Store.Comments(ctx, 1); len(cs) != 2 {
		t.Errorf("%d comments", len(cs))
	}

	// edit: the author and the owner, not others
	id := fmt.Sprint(cs[0].ID)
	edit := "/admin/app/issues/1?edit=" + id
	has(t, "edit link", b.ok("page", 200, "")(b.get("/admin/app/issues/1")), `href="`+edit+`#c`+id+`"`)
	hasNot(t, "edit link of others", x.ok("page", 200, "")(x.get("/admin/app/issues/1")), "?edit=")
	hasNot(t, "form of others", x.ok("page", 200, "")(x.get(edit)), "edit-comment")
	hasNot(t, "form, signed out", out.ok("page", 200, "")(out.get(edit)), "edit-comment")
	has(t, "edit form", b.ok("page", 200, "")(b.get(edit)), `action="/admin/app/issues/1/edit-comment"`, `name="id" value="`+id+`"`, files[0])
	x.ok("edit of others", 403, "")(x.post("/admin/app/issues/1/edit-comment", "id", id, "body", "hacked"))
	page = b.ok("edit", 200, "")(b.postFiles("/admin/app/issues/1/edit-comment", "files", [][2]string{{"new.png", pngFile}}, "id", id, "body", "Only this"))
	has(t, "edited", page, "Only this", `alt="new.png"`, ">edited</span>")
	hasNot(t, "edited", page, "drawing.svg")
	if code, _, _ := e.page(files[0]); code != 404 {
		t.Errorf("a removed file: %d", code)
	}
	page = a.ok("edit by the owner", 200, "")(a.post("/admin/app/issues/1/edit-comment", "id", id, "body", "By admin"))
	has(t, "edited by the owner", page, `title="by admin,`)
	page = b.ok("edit issue", 200, "")(b.postFiles("/admin/app/issues/1/edit", "files", [][2]string{{"more.txt", "more"}}, "title", "Broken", "body", "New text"))
	has(t, "edited issue", page, "New text", ">more.txt</a>")

	// private: nobody else sees them, and not any more without access
	if err := f.SetCollaborator(ctx, e.admin, secret, "bob", "read"); err != nil {
		t.Fatal(err)
	}
	page = a.ok("private", 200, "")(a.postFiles("/admin/secret/issues/new", "files", [][2]string{{"s.png", pngFile}}, "title", "Secret", "body", ""))
	private := attachmentPath.FindString(page)
	b.ok("collaborator", 200, "")(b.get(private))
	x.ok("others", 404, "")(x.get(private))
	out.ok("signed out", 404, "")(out.get(private))
	out.ok("none", 404, "")(out.get("/-/attachments/" + strings.Repeat("0", 32)))

	f.Cfg.Attachments.Enabled = false
	hasNot(t, "turned off", b.ok("form", 200, "")(b.get("/admin/app/issues/new")), `name="files"`)
	b.ok("turned off", 422, "")(b.postFiles("/admin/app/attachments", "file", [][2]string{{"shot.png", pngFile}}))
}

func TestAttachmentsAPIAndCLI(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, e.admin, r, "bob", "read"); err != nil {
		t.Fatal(err)
	}
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	admin, guest := &httpClient{e.srv, e.token}, &httpClient{e.srv, bobTok}
	const api = "/api/v1/repos/admin/app"

	code, out := admin.do("POST", api+"/attachments?name=shot.png", []byte(pngFile))
	var up struct {
		UID, Name, Type, Path, Markdown string
		Size                            int
	}
	if err := json.Unmarshal(out, &up); code != 201 || err != nil || up.Type != "image/png" || up.Size != len(pngFile) || up.Path != "/-/attachments/"+up.UID {
		t.Fatalf("upload: %d %s", code, out)
	}
	if code, _ := admin.do("POST", api+"/attachments", []byte("x")); code != 400 {
		t.Errorf("without a name: %d", code)
	}
	if code, _ := guest.do("GET", api+"/attachments/"+up.UID, nil); code != 404 {
		t.Errorf("not posted yet: %d", code)
	}
	if code := e.api("POST", api+"/issues", map[string]string{"title": "x", "body": up.Markdown}, nil); code != 201 {
		t.Fatalf("issue: %d", code)
	}
	if code, b := guest.do("GET", api+"/attachments/"+up.UID, nil); code != 200 || string(b) != pngFile {
		t.Errorf("download: %d %q", code, b)
	}
	if code, _ := (&httpClient{e.srv, ""}).do("GET", api+"/attachments/"+up.UID, nil); code != 401 && code != 404 {
		t.Errorf("signed out: %d", code)
	}
	var c struct{ ID int64 }
	if code := e.api("POST", api+"/issues/1/comments", map[string]string{"body": "first"}, &c); code != 201 {
		t.Fatalf("comment: %d", code)
	}
	path := fmt.Sprintf("%s/issues/1/comments/%d", api, c.ID)
	if code, _ := guest.do("PATCH", path, []byte(`{"body":"hacked"}`)); code != 403 {
		t.Errorf("edit of others: %d", code)
	}
	if code, _ := admin.do("PATCH", path, []byte(`{}`)); code != 400 {
		t.Errorf("edit without a body: %d", code)
	}
	var edited struct {
		Body, Author string
		EditedAt     string `json:"edited_at"`
		EditedBy     string `json:"edited_by"`
	}
	if code := e.api("PATCH", path, map[string]string{"body": "second"}, &edited); code != 200 || edited.Body != "second" || edited.EditedBy != "admin" || edited.EditedAt == "" {
		t.Errorf("edit: %d %+v", code, edited)
	}

	cli := func(u *store.User, in string, args ...string) (int, string) {
		var out bytes.Buffer
		c := &sshd.CLI{F: f, User: u, In: strings.NewReader(in), Out: &out, Err: &out, Ctx: ctx}
		code := c.Run(args)
		return code, out.String()
	}
	code, md := cli(bob, pngFile, "issue", "upload", "admin/app", "cli.png")
	if code != 0 || !strings.HasPrefix(md, "![cli.png](/-/attachments/") {
		t.Fatalf("upload: %d %s", code, md)
	}
	if code, out := cli(bob, md, "issue", "comment", "-b", "-", "admin/app", "1"); code != 0 {
		t.Fatalf("comment: %d %s", code, out)
	}
	if code, out := cli(e.admin, "", "issue", "download", "admin/app", attachmentPath.FindString(md)); code != 0 || out != pngFile {
		t.Errorf("download: %d %q", code, out)
	}
	if code, out := cli(bob, "", "issue", "edit-comment", "-b", "x", "admin/app", "1", fmt.Sprint(c.ID)); code == 0 {
		t.Errorf("edit of others: %s", out)
	}
	if code, out := cli(e.admin, "third", "issue", "edit-comment", "-b", "-", "admin/app", "1", fmt.Sprint(c.ID)); code != 0 {
		t.Errorf("edit: %d %s", code, out)
	}
	if code, out := cli(e.admin, "", "issue", "edit", "-t", "New title", "admin/app", "1"); code != 0 {
		t.Errorf("edit issue: %d %s", code, out)
	}
	if code, out := cli(bob, "", "issue", "edit", "-t", "x", "admin/app", "1"); code == 0 {
		t.Errorf("edit issue of others: %s", out)
	}
	_, view := cli(bob, "", "issue", "view", "admin/app", "1")
	has(t, "view", view, "New title", up.Markdown, "third", "edited", fmt.Sprintf("(comment %d)", c.ID))
}
