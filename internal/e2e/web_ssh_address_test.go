package e2e

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
)

// TestSSHAddressHidden: over HTTP, only authenticated callers learn where SSH
// listens, with and without the web UI.
func TestSSHAddressHidden(t *testing.T) {
	t.Parallel()

	for _, ui := range []bool{true, false} {
		e := webEnv(t, func(c *config.Config) {
			c.Web.Enabled = ui
			c.SSH.PublicAddr = "ssh-host.example:6543"
		})
		ctx := context.Background()
		r, err := e.f.CreateRepo(ctx, e.admin, "admin", "pub", "", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.f.CreateRepo(ctx, e.admin, "admin", "empty", "", false); err != nil {
			t.Fatal(err)
		}
		e.push(t, "admin/pub", map[string]string{"README.md": "hi"})
		if _, err := e.f.SaveWikiPage(ctx, e.admin, r, forge.WikiEdit{Name: "Home", Content: "hi"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.f.CreateIssue(ctx, e.admin, r, "one", ""); err != nil {
			t.Fatal(err)
		}
		leaks := func(s string) bool { return strings.Contains(s, "ssh-host") || strings.Contains(s, "6543") }
		for _, p := range []string{"/", "/-/login", "/-/login?code=x", "/-/search?q=hi", "/nope", "/admin", "/admin/pub", "/admin/empty", "/admin/pub/issues/1",
			"/admin/pub/wiki", "/admin/pub/runs", "/admin/pub/runs/lint", "/admin/pub/activity", "/admin/pub/packages", "/admin/pub/branches", "/admin/pub/tags",
			"/admin/pub/releases", "/admin/pub/wiki/Nope", "/admin/pub/settings", "/-/activity", "/-/packages", "/-/account", "/-/account/security", "/-/verify", "/-/login/options", "/-/admin", "/api/v1", "/api/v1/docs", "/api/v1/repos", "/api/v1/repos/admin/pub", "/api/v1/user", "/healthz", "/v2/"} {
			_, body, h := e.page(p)
			for k, v := range h {
				body += k + strings.Join(v, " ")
			}
			if leaks(body) {
				t.Errorf("ui=%v, signed out, %s shows the SSH address", ui, p)
			}
		}
		// signed in, it is there
		req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/repos/admin/pub", nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Count(string(b), "ssh-host.example:6543") != 2 {
			t.Errorf("ui=%v, API with a token: %s", ui, b)
		}
		if ui {
			b := e.signIn(t, e.admin)
			for _, p := range []string{"/admin/pub", "/admin/empty"} {
				if _, body, _ := b.get(p); !leaks(body) {
					t.Errorf("signed in, %s has no SSH clone URL", p)
				}
			}
		}
	}
}
