package e2e

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
)

// upload posts a picture form.
func (b *browser) upload(base, name, next string, file []byte) (int, string, string) {
	b.t.Helper()
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	m.WriteField("next", next)
	m.WriteField("do", "set")
	f, _ := m.CreateFormFile("picture", "me.png")
	f.Write(file)
	m.Close()
	resp, err := b.c.Post(base+"/-/picture/"+name, m.FormDataContentType(), &body)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out), resp.Request.URL.RequestURI()
}

func TestWebPictures(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f, base := e.f, e.srv.URL
	pic := func(c color.Color) []byte {
		m := image.NewNRGBA(image.Rect(0, 0, 300, 200))
		for i := range 300 * 200 {
			m.Set(i%300, i/300, c)
		}
		var b bytes.Buffer
		png.Encode(&b, m)
		return b.Bytes()
	}
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	eve, _ := f.Store.CreateUser(ctx, "eve", false, false)
	org, _ := f.CreateOrg(ctx, bob, "acme")
	f.SetOrgMember(ctx, bob, org, "eve", "member")
	b, x, a, out := e.signIn(t, bob), e.signIn(t, eve), e.signIn(t, e.admin), e.browser(t)

	hasNot(t, "no picture yet", b.ok("settings", 200, "")(b.get("/-/account")), "<img")
	out.ok("none", 404, "")(out.get("/-/picture/bob"))
	body := b.ok("upload", 200, "/-/account")(b.upload(base, "bob", "/-/account", pic(color.NRGBA{255, 0, 0, 255})))
	src := regexp.MustCompile(`<img class="av" src="(/-/picture/bob\?v=\w+)"`).FindStringSubmatch(body)
	if src == nil {
		t.Fatal("the picture isn't on the page")
	}
	resp, err := http.Get(base + src[1])
	if err != nil {
		t.Fatal(err)
	}
	m, kind, err := image.Decode(resp.Body)
	resp.Body.Close()
	if err != nil || kind != "jpeg" || resp.Header.Get("Content-Type") != "image/jpeg" || m.Bounds().Dx() != 200 || m.Bounds().Dy() != 200 {
		t.Errorf("served: %s %v %v", kind, err, resp.Header)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") || !strings.Contains(cc, "private") || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers: %v", resp.Header)
	}
	_, _, h := e.page("/-/picture/bob")
	if strings.Contains(h.Get("Cache-Control"), "immutable") {
		t.Error("an address without a version is cached for good")
	}
	has(t, "profile", out.ok("profile", 200, "")(out.get("/bob")), src[1])

	// a new picture gets a new address
	body = b.ok("replace", 200, "/-/account")(b.upload(base, "bob", "/-/account", pic(color.NRGBA{0, 0, 255, 255})))
	hasNot(t, "replaced", body, src[1])

	// refusals
	b.ok("not a picture", 422, "")(b.upload(base, "bob", "/-/account", []byte("<svg onload=alert(1)>")))
	b.ok("nothing chosen", 422, "")(b.upload(base, "bob", "/-/account", nil))
	has(t, "too large", b.ok("too large", 413, "")(b.upload(base, "bob", "/-/account", make([]byte, 11<<20))), "larger than 10 MB")
	x.ok("someone else's", 403, "")(x.upload(base, "bob", "/", pic(color.White)))
	x.ok("remove someone else's", 403, "")(x.post("/-/picture/bob", "do", "remove"))
	x.ok("the organization's, as a member", 403, "")(x.upload(base, "acme", "/", pic(color.White)))
	if _, _, at := out.upload(base, "bob", "/", pic(color.White)); !strings.HasPrefix(at, "/-/login") {
		t.Errorf("signed out: at %s", at)
	}
	if _, _, at := b.upload(base, "bob", "https://evil.example/", pic(color.White)); strings.Contains(at, "evil") {
		t.Errorf("sent to another site: %s", at)
	}
	has(t, "organization", b.ok("organization", 200, "/-/orgs/acme")(b.upload(base, "acme", "/-/orgs/acme", pic(color.Black))), "/-/picture/acme?v=")

	// commits: by email address, unless two accounts claim it
	repo, _ := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	e.push(t, "admin/app", map[string]string{"a": "b"})
	cs, err := f.Git(repo).Log(ctx, "refs/heads/main", 0, 1, "")
	if err != nil || len(cs) != 1 {
		t.Fatalf("log: %v", err)
	}
	hasNot(t, "commits, unknown author", out.ok("commits", 200, "")(out.get("/admin/app/commits")), "/-/picture/")
	bob.Email = strings.ToUpper(cs[0].AuthorEmail)
	f.Store.SetProfile(ctx, bob.ID, bob.FullName, bob.Email)
	for _, p := range []string{"/commits", "", "/commit/" + cs[0].SHA} {
		has(t, "commit author "+p, out.ok("commits", 200, "")(out.get("/admin/app"+p)), "/-/picture/bob?v=")
	}
	eve.Email = cs[0].AuthorEmail
	f.Store.SetProfile(ctx, eve.ID, eve.FullName, eve.Email)
	hasNot(t, "commits, claimed twice", out.ok("commits", 200, "")(out.get("/admin/app/commits")), "/-/picture/")

	// renamed, removed by a site admin, deleted
	b.ok("rename", 200, "")(b.post("/-/account", "do", "rename", "name", "bobby"))
	out.ok("under the new name", 200, "")(out.get("/-/picture/bobby"))
	out.ok("under the old name", 404, "")(out.get("/-/picture/bob"))
	a.ok("removed by an admin", 200, "/-/admin/users/bobby")(a.post("/-/picture/bobby", "do", "remove", "next", "/-/admin/users/bobby"))
	out.ok("gone", 404, "")(out.get("/-/picture/bobby"))
	if err := f.Store.DeleteUser(ctx, org.ID); err != nil {
		t.Error(err)
	}
	out.ok("deleted with its owner", 404, "")(out.get("/-/picture/acme"))
}

func TestWebPicturesNeedSignIn(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.AnonymousRead = false })
	b := e.signIn(t, e.admin)
	var p bytes.Buffer
	png.Encode(&p, image.NewGray(image.Rect(0, 0, 10, 10)))
	b.ok("upload", 200, "")(b.upload(e.srv.URL, "admin", "/-/account", p.Bytes()))
	b.ok("signed in", 200, "")(b.get("/-/picture/admin"))
	if _, _, at := e.browser(t).get("/-/picture/admin"); !strings.HasPrefix(at, "/-/login") {
		t.Errorf("signed out: at %s", at)
	}
}
