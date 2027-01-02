// Package webui serves the optional web UI (web.enabled): server rendered
// pages for repositories, issues, pull requests and pipelines. Visitors see
// what anonymous clients may read; signing in (auth.go) shows the rest and
// allows everything the TUI and the SSH commands do. Every access decision is
// the forge package's.
package webui

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
)

//go:embed templates assets
var files embed.FS

type UI struct {
	F      *forge.Forge
	mux    *http.ServeMux
	sys    *http.ServeMux // /-/…, apart from /{owner}/{repo}/… or the patterns would conflict
	pages  map[string]*template.Template
	assets map[string]asset
	ver    string // changes with the assets: they are cached forever
	cross  *http.CrossOriginProtection
	hl     highlightCache
}

type asset struct {
	typ  string
	body []byte
	gz   []byte
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil
	}
	if _, err := zw.Write(b); err != nil {
		return nil
	}
	if err := zw.Close(); err != nil {
		return nil
	}
	if buf.Len() >= len(b) {
		return nil
	}
	return buf.Bytes()
}

func makeAsset(typ string, body []byte) asset {
	return asset{typ: typ, body: body, gz: gzipBytes(body)}
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc := strings.TrimSpace(part)
		name, params, hasParams := strings.Cut(enc, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		if hasParams && strings.Contains(strings.ReplaceAll(params, " ", ""), "q=0") &&
			!strings.Contains(strings.ReplaceAll(params, " ", ""), "q=0.") {
			return false
		}
		return true
	}
	return false
}

func New(f *forge.Forge) *UI {
	u := &UI{F: f, mux: http.NewServeMux(), sys: http.NewServeMux(), pages: map[string]*template.Template{}, assets: map[string]asset{}}
	css, js := mustRead("assets/app.css"), mustRead("assets/app.js")
	u.assets["app.css"] = makeAsset("text/css; charset=utf-8", append([]byte(tui.ThemeCSS()), css...))
	u.assets["app.js"] = makeAsset("text/javascript; charset=utf-8", js)
	h := sha256.New()
	h.Write(u.assets["app.css"].body)
	h.Write(js)
	logo := mustRead("assets/logo.svg")
	for _, t := range tui.Themes {
		icon := favicon(logo, t)
		u.assets["icon-"+t.Name+".svg"] = makeAsset("image/svg+xml", icon)
		h.Write(icon)
	}
	u.ver = hex.EncodeToString(h.Sum(nil))[:12]

	names, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		panic(err)
	}
	fns := u.pictureFuncs()
	for _, n := range names {
		base := strings.TrimSuffix(path.Base(n), ".html")
		if base == "layout" || base == "parts" {
			continue
		}
		u.pages[base] = template.Must(template.New("layout.html").Funcs(fns).
			ParseFS(files, "templates/layout.html", "templates/parts.html", "assets/logo.svg", n))
	}
	u.cross = http.NewCrossOriginProtection()
	if base, err := url.Parse(f.Cfg.HTTP.PublicURL); err == nil && base.Host != "" {
		// behind a proxy that changes the Host header
		if err := u.cross.AddTrustedOrigin(base.Scheme + "://" + base.Host); err != nil {
			f.Log.Warn().Err(err).Msg("web ui: http.public_url is no valid origin")
		}
	}
	u.routes()
	return u
}

// favicon is the logo in the colours of a theme. Inline in a page, the same
// file takes them from the page's stylesheet.
func favicon(logo []byte, t *tui.Theme) []byte {
	return bytes.Replace(logo, []byte("</svg>"), []byte("<style>"+t.LogoCSS()+"</style></svg>"), 1)
}

func mustRead(name string) []byte {
	b, err := files.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return b
}

func (u *UI) routes() {
	on := func(pattern string) *http.ServeMux {
		if strings.HasPrefix(pattern, "/-/") {
			return u.sys
		}
		return u.mux
	}
	h := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		on(pattern).HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
			if !u.F.Cfg.AnonymousRead && viewer(r) == nil {
				http.Redirect(w, r, loginURL(r), http.StatusSeeOther)
				return
			}
			if err := fn(w, r); err != nil {
				u.fail(w, r, err)
			}
		})
	}
	// me: pages and actions that need someone signed in
	me := func(method, pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		on(pattern).HandleFunc(method+" "+pattern, func(w http.ResponseWriter, r *http.Request) {
			if viewer(r) == nil {
				http.Redirect(w, r, loginURL(r), http.StatusSeeOther)
				return
			}
			if err := fn(w, r); err != nil && method == "POST" {
				u.failPost(w, r, err)
			} else if err != nil {
				u.fail(w, r, err)
			}
		})
	}
	// admin: pages and actions of site admins
	admin := func(method, pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		me(method, pattern, func(w http.ResponseWriter, r *http.Request) error {
			if !viewer(r).SiteAdmin() {
				return store.ErrNotFound
			}
			return fn(w, r)
		})
	}
	u.sys.HandleFunc("GET /-/login", func(w http.ResponseWriter, r *http.Request) {
		if err := u.login(w, r); err != nil {
			u.fail(w, r, err)
		}
	})
	u.sys.HandleFunc("POST /-/login", func(w http.ResponseWriter, r *http.Request) {
		if err := u.loginPost(w, r); err != nil {
			u.fail(w, r, err)
		}
	})
	u.sys.HandleFunc("POST /-/login/options", func(w http.ResponseWriter, r *http.Request) {
		if err := u.passkeyOptions(w, r); err != nil {
			u.fail(w, r, err)
		}
	})
	u.sys.HandleFunc("GET /-/auth/oidc/{provider}", func(w http.ResponseWriter, r *http.Request) {
		if err := u.oidcStart(w, r); err != nil {
			u.fail(w, r, err)
		}
	})
	me("POST", "/-/auth/oidc/{provider}/link", u.oidcLink)
	u.sys.HandleFunc("GET /-/auth/oidc/{provider}/callback", func(w http.ResponseWriter, r *http.Request) {
		if err := u.oidcCallback(w, r); err != nil {
			u.fail(w, r, err)
		}
	})
	me("GET", "/-/verify", u.verify)
	me("POST", "/-/verify", u.verify)
	me("GET", "/-/account/security", u.security)
	me("POST", "/-/account/security", u.saveSecurity)
	me("POST", "/-/logout", u.logout)
	me("GET", "/-/sessions", u.sessions)
	me("POST", "/-/sessions/revoke-others", u.endOtherSessions)
	me("POST", "/-/sessions/{id}/end", u.endSession)
	me("GET", "/-/new", u.newRepo)
	me("POST", "/-/new", u.newRepo)
	me("GET", "/-/inbox", u.inbox)
	me("POST", "/-/inbox/read", u.inboxRead)
	me("POST", "/-/preview", u.preview)
	me("GET", "/-/new/mirror", u.newMirror)
	me("POST", "/-/new/mirror", u.newMirror)
	for _, p := range []string{"/-/account", "/-/account/{section}"} {
		me("GET", p, u.account)
		me("POST", p, u.saveAccount)
	}
	me("GET", "/-/orgs", u.orgs)
	me("POST", "/-/orgs", u.orgs)
	me("GET", "/-/orgs/{org}", u.org)
	me("POST", "/-/orgs/{org}", u.saveOrg)
	admin("GET", "/-/admin", u.server)
	admin("POST", "/-/admin", u.server)
	admin("GET", "/-/admin/users", u.users)
	admin("POST", "/-/admin/users", u.users)
	admin("GET", "/-/admin/users/{user}", u.user)
	admin("POST", "/-/admin/users/{user}", u.saveUser)
	admin("GET", "/-/admin/runners", u.runners)
	admin("POST", "/-/admin/runners", u.saveRunner)
	h("/-/activity", u.activity)
	h(picturePath+"{name}", u.picture)
	h(store.AttachmentPath+"{uid}", u.attachment)
	me("POST", picturePath+"{name}", u.savePicture)
	if u.F.Cfg.Packages.Enabled {
		h("/-/packages", u.packages)
		h("/-/packages/{owner}/{type}/{name...}", u.pkg)
		me("POST", "/-/packages/{owner}/{type}/{name...}", u.savePkg)
		me("GET", "/-/signing-key/{owner}/{kind}", u.signingKey)
		h("/{owner}/{repo}/packages", u.repoPackages)
	}

	h("/{$}", u.home)
	h("/-/search", u.search)
	h("/-/repos", u.findRepos)
	h("/{owner}", u.owner)
	h("/{owner}/{$}", u.owner)
	const R = "/{owner}/{repo}"
	h(R, u.code)
	h(R+"/{$}", u.code)
	h(R+"/tree/{rest...}", u.code)
	h(R+"/blob/{rest...}", u.blob)
	h(R+"/blame/{rest...}", u.blame)
	h(R+"/archive/{rest...}", u.archive)
	me("GET", R+"/edit/{rest...}", u.editFile)
	me("POST", R+"/edit/{rest...}", u.saveFile)
	me("GET", R+"/new/{rest...}", u.newFile)
	me("POST", R+"/new/{rest...}", u.saveFile)
	me("POST", R+"/delete/{rest...}", u.deleteFile)
	h(R+"/raw/{rest...}", u.raw)
	h(R+"/commits", u.commits)
	h(R+"/commits/{rest...}", u.commits)
	h(R+"/commit/{sha}", u.commit)
	h(R+"/branches", u.refs)
	h(R+"/tags", u.refs)
	h(R+"/issues", u.issues)
	h(R+"/issues/{n}", u.issue)
	h(R+"/pulls", u.issues)
	h(R+"/pulls/{n}", u.issue)
	h(R+"/pulls/{n}/{view}", u.issue)
	h(R+"/board", u.board)
	h(R+"/runs", u.runs)
	h(R+"/runs/{n}", u.run)
	h(R+"/deployments", u.deployments)
	h(R+"/releases", u.releases)
	h(R+"/wiki", u.wiki)
	h(R+"/wiki/{page...}", u.wiki)
	h(R+"/runs/{n}/jobs/{id}/log", u.rawLog)
	h(R+"/runs/{n}/artifacts/{id}", u.artifact)
	h(R+"/runs/{n}/artifacts/{id}/files", u.artifactFiles)
	h(R+"/runs/{n}/artifacts/{id}/files/{path...}", u.artifactFileEntry)

	me("GET", R+"/fork", u.fork)
	me("POST", R+"/fork", u.fork)
	me("POST", R+"/watch", u.watch)
	me("GET", R+"/issues/new", u.newIssue)
	me("POST", R+"/issues/new", u.newIssue)
	me("GET", R+"/pulls/new", u.newPull)
	me("POST", R+"/pulls/new", u.newPull)
	me("POST", R+"/attachments", u.upload)
	me("POST", R+"/issues/{n}/{action}", u.issueAction)
	me("POST", R+"/pulls/{n}/{action}", u.issueAction)
	me("GET", R+"/pulls/{n}/conflicts", u.conflicts)
	me("POST", R+"/pulls/{n}/conflicts", u.resolveConflicts)
	me("POST", R+"/runs", u.trigger)
	h(R+"/runs/lint", u.lint)
	h(R+"/runs/active", u.active)
	h(R+"/runs/trends", u.reportTrends)
	h(R+"/runs/analytics", u.analytics)
	h(R+"/runs/{n}/jobs/{id}/spec", u.spec)
	h(R+"/activity", u.repoActivity)
	for _, p := range []string{R + "/settings", R + "/settings/{section}"} {
		me("GET", p, u.settings)
		me("POST", p, u.saveSettings)
	}
	me("POST", R+"/branches", u.saveRefs)
	me("POST", R+"/tags", u.saveRefs)
	me("POST", R+"/commit/{sha}/{action}", u.commitAction)
	me("GET", R+"/releases/new", u.newRelease)
	me("POST", R+"/releases/new", u.newRelease)
	me("GET", R+"/releases/edit", u.editRelease)
	me("POST", R+"/releases/edit", u.editRelease)
	me("POST", R+"/releases", u.deleteRelease)
	me("POST", R+"/board", u.saveBoard)
	me("POST", R+"/wiki", u.saveWiki)
	me("POST", R+"/wiki/{page...}", u.saveWiki)
	me("POST", R+"/runs/{n}/{action}", u.runAction)
	me("POST", R+"/deployments/rollback", u.rollbackDeployment)
	me("POST", R+"/deployments/stop", u.stopDeploymentEnv)
	for _, m := range []*http.ServeMux{u.mux, u.sys} {
		m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { u.fail(w, r, store.ErrNotFound) })
	}
}

// repoPages are the path segments after owner/name that belong to the web UI.
var repoPages = map[string]bool{"tree": true, "blob": true, "edit": true, "new": true, "delete": true, "raw": true, "commits": true, "commit": true, "branches": true,
	"tags": true, "issues": true, "pulls": true, "board": true, "runs": true, "deployments": true, "releases": true, "wiki": true, "fork": true, "watch": true,
	"settings": true, "packages": true, "activity": true, "attachments": true}

// Owns reports whether a request is certainly for a web page. Ask before
// looking for git requests: those are recognised by names anywhere in the
// path, which files in a repository may have too (…/tree/main/objects/x).
func Owns(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		return false
	}
	seg := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 4)
	return seg[0] == "-" || len(seg) > 2 && repoPages[seg[2]]
}

const csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' https: data:; connect-src 'self'; " +
	"form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

func (u *UI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	if u.secure() {
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
	}
	if name, ok := strings.CutPrefix(r.URL.Path, "/-/assets/"); ok {
		u.asset(w, r, name)
		return
	}
	h.Set("Cache-Control", "private, no-store")
	r, err := u.withSession(r)
	if err != nil {
		u.fail(w, r, err)
		return
	}
	if r.Method == http.MethodPost {
		if err := u.cross.Check(r); err != nil {
			u.fail(w, r, errCrossSite)
			return
		}
		limit := int64(4 << 20)
		if strings.HasPrefix(r.URL.Path, picturePath) {
			limit = forge.MaxAvatarUpload + 1<<16 // and the rest of the form
		}
		files := takesFiles(r) && viewer(r) != nil
		if files {
			limit = u.formLimit()
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		if err := r.ParseForm(); err != nil {
			u.failPost(w, r, err)
			return
		}
		if files && !strings.HasSuffix(r.URL.Path, "/attachments") { // that one reads its file itself
			if err := r.ParseMultipartForm(1 << 20); err != nil { // the rest waits on the disk
				u.failPost(w, r, err)
				return
			}
			defer r.MultipartForm.RemoveAll()
		}
	}
	if strings.HasPrefix(r.URL.Path, "/-/") {
		u.sys.ServeHTTP(w, r)
		return
	}
	u.mux.ServeHTTP(w, r)
}

func (u *UI) asset(w http.ResponseWriter, r *http.Request, name string) {
	a, ok := u.assets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", a.typ)
	if a.typ == "image/svg+xml" { // the favicons carry their colours in a <style>
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	}
	w.Header().Add("Vary", "Accept-Encoding")
	if r.URL.Query().Get("v") == u.ver {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if len(a.gz) > 0 && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("ETag", `"`+u.ver+`-gz"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.gz))
		return
	}
	w.Header().Set("ETag", `"`+u.ver+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.body))
}

// ---------------------------------------------------------------- pages

// page is what the layout needs; every page's data embeds it.
type page struct {
	Site   string
	Title  string
	Theme  string
	Ver    string
	Query  string // the search box
	Repo   *repoHead
	Me     *store.User // who is signed in
	Unread int
	Login  string // where to sign in and come back
	Saved  bool   // the change just made worked
	Pkgs   bool   // the package registry is on
	// Version of frg, for signed-in users: strangers needn't know which
	// version's weaknesses to try.
	Version string
}

type repoHead struct {
	*store.Repo
	Tab         string
	Issues, PRs int
	HasWiki     bool
	SSHURL      string // only for signed-in users: strangers don't need to know where SSH listens
	HTTPURL     string
	Access      store.Access
	Watching    bool
	SignedIn    bool
	Role        store.Access  // Access, or what it would be if the repository weren't archived
	Manages     bool          // may change the settings, also of an archived repository
	Pull        *store.Mirror // what it follows, if it is a mirror
	Packages    bool
	Active      activeRuns
}

// activeRuns are the pipelines at work in a repository.
type activeRuns struct {
	Path            string // of the repository
	Running, Queued int
}

func (h *repoHead) IsAdmin() bool { return h.SignedIn && h.Manages }

// CanCancel: pipelines can be stopped in an archived repository too.
func (h *repoHead) CanCancel() bool { return h.SignedIn && h.Role >= store.AccessWrite }

// CanDiscuss: everybody who signed in may open issues and comment.
func (h *repoHead) CanDiscuss() bool { return h.SignedIn && !h.Archived }

// CanPush: mirrors only change with the repository they follow.
func (h *repoHead) CanPush() bool { return h.CanWrite() && !h.Mirror }

func (h *repoHead) CanWrite() bool { return h.SignedIn && h.Access >= store.AccessWrite }

func (h *repoHead) Path() string { return "/" + h.FullName() }

func (u *UI) page(r *http.Request, title string) page {
	theme, me := u.F.Cfg.Theme, viewer(r)
	if me != nil {
		if t := u.F.Store.UserTheme(r.Context(), me.ID); t != "" {
			theme = t
		}
	}
	t, _ := tui.ThemeByName(theme)
	p := page{Me: me, Login: loginURL(r), Site: u.F.Cfg.Name, Title: title,
		Theme: t.Name, Ver: u.ver,
		Saved: r.URL.Query().Has("saved"), Pkgs: u.F.Cfg.Packages.Enabled}
	if me != nil {
		p.Unread = u.F.UnreadCount(r.Context(), me)
		p.Version = Version
	}
	return p
}

// render executes a page into memory first, so that a failing template can
// still become an error page.
func (u *UI) render(w http.ResponseWriter, code int, name string, data any) error {
	var b bytes.Buffer
	if err := u.pages[name].Execute(&b, data); err != nil {
		return fmt.Errorf("template %s: %w", name, err)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	w.Write(b.Bytes())
	return nil
}

type errorPage struct {
	page
	Code int
	Msg  string
	Back string // the form that didn't work
}

var errCrossSite = errors.New("request from another site")

func (u *UI) fail(w http.ResponseWriter, r *http.Request, err error) {
	data := errorPage{page: u.page(r, "Not found"), Code: http.StatusNotFound, Msg: "There is nothing here, or it isn't public."}
	switch {
	case errors.Is(err, errCrossSite):
		data.Title, data.Code, data.Msg = "Refused", http.StatusForbidden, "This request came from another site."
	case errors.Is(err, forge.ErrRateLimited):
		data.Title, data.Code, data.Msg = "Too many requests", http.StatusTooManyRequests, "Too many requests. Please wait a moment and try again."
	case errors.Is(err, store.ErrNotFound), errors.Is(err, gitx.ErrNotFound), errors.Is(err, forge.ErrNotFound),
		errors.Is(err, forge.ErrForbidden), errors.Is(err, gitx.ErrBadArg):
	case r.Context().Err() != nil:
		return // the client left
	default:
		u.F.Log.Error().Err(err).Str("path", r.URL.Path).Msg("web ui")
		data.Title, data.Code, data.Msg = "Error", http.StatusInternalServerError, "Something went wrong. The server log has the details."
	}
	if err := u.render(w, data.Code, "error", data); err != nil {
		http.Error(w, data.Msg, data.Code)
	}
}

// repo resolves the request's repository as an anonymous client sees it.
func (u *UI) repo(r *http.Request, tab, title string) (page, *gitx.Repo, error) {
	ctx := r.Context()
	rp, acc, err := u.F.ResolveRepo(ctx, viewer(r), r.PathValue("owner")+"/"+r.PathValue("repo"), store.AccessRead)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, forge.ErrNotFound) && !errors.Is(err, forge.ErrForbidden) {
			return page{}, nil, err
		}
		return page{}, nil, store.ErrNotFound
	}
	rpCopy := *rp
	rpCopy.ForkOfName = u.F.VisibleForkOf(ctx, viewer(r), rp)
	full := rpCopy.FullName()
	if title != "" {
		title += " · "
	}
	p := u.page(r, title+full)
	p.Repo = &repoHead{Repo: &rpCopy, Tab: tab, Access: acc, SignedIn: p.Me != nil, HasWiki: u.F.HasWiki(&rpCopy),
		HTTPURL: u.F.Cfg.HTTPCloneURL(full), Pull: u.mirrorOf(ctx, &rpCopy), Packages: u.F.Cfg.Packages.Enabled}
	if p.Me != nil {
		p.Repo.SSHURL = u.F.Cfg.SSHCloneURL(full)
		p.Repo.Role, p.Repo.Manages = u.F.RoleIn(ctx, p.Me, rp), u.F.CanManageRepo(ctx, p.Me, rp)
		p.Repo.Watching = u.F.Store.IsWatching(ctx, p.Me.ID, rp.ID)
	}
	if p.Repo.Active, err = u.activeRuns(ctx, &rpCopy); err != nil {
		return page{}, nil, err
	}
	p.Repo.Issues, p.Repo.PRs, err = u.F.Store.CountOpen(ctx, rp.ID)
	return p, u.F.Git(rp), err
}

func (u *UI) activeRuns(ctx context.Context, rp *store.Repo) (a activeRuns, err error) {
	a.Path = "/" + rp.FullName()
	a.Running, a.Queued, err = u.F.Store.ActiveRuns(ctx, rp.ID)
	return a, err
}

// active is the part of a repository's header that open pages keep up to date.
func (u *UI) active(w http.ResponseWriter, r *http.Request) error {
	rp, _, err := u.F.ResolveRepo(r.Context(), viewer(r), r.PathValue("owner")+"/"+r.PathValue("repo"), store.AccessRead)
	if err != nil {
		return err
	}
	a, err := u.activeRuns(r.Context(), rp)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	if err := u.pages["runs"].ExecuteTemplate(&b, "active", a); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b.Bytes())
	return nil
}

// suggestion is a forge.PRSuggestion with the page to open the pull request on.
type suggestion struct {
	forge.PRSuggestion
	Link string
}

// suggestions are the pull requests that whoever looks at p may want to open.
// Without them, the page is still fine.
func (u *UI) suggestions(ctx context.Context, p page) (out []suggestion) {
	ss, err := u.F.PRSuggestions(ctx, p.Me, p.Repo.Repo)
	if err != nil {
		u.F.Log.Warn().Err(err).Str("repo", p.Repo.FullName()).Msg("web ui: suggesting pull requests")
	}
	for _, s := range ss {
		out = append(out, suggestion{s, escapePath("/"+s.Into+"/pulls/new") + "?" + url.Values{"head": {s.Head}}.Encode()})
	}
	return out
}

// ---------------------------------------------------------------- refs in URLs

// refPath is a branch, tag or commit and a path in it, as in
// /owner/name/tree/REF/PATH.
type refPath struct {
	Name string // as in URLs
	Rev  string // for git: a full ref name, or a commit
	SHA  string // resolved 40-char commit SHA when available from refs
	Path string
	Kind string // branch | tag | commit
}

func escapePath(p string) string { return (&url.URL{Path: p}).EscapedPath() }

func isSHA(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// splitRef separates REF/PATH. Refs may contain slashes, so the longest
// branch or tag that fits wins. refs are those of gitx.RefMap.
func splitRef(ctx context.Context, g *gitx.Repo, refs map[string]string, rest, defBranch string) (refPath, error) {
	rest = strings.Trim(rest, "/")
	if rest == "" {
		rest = defBranch
	}
	segs := strings.Split(rest, "/")
	for i := len(segs); i > 0; i-- {
		name, p := strings.Join(segs[:i], "/"), strings.Join(segs[i:], "/")
		if sha, ok := refs["refs/heads/"+name]; ok {
			return refPath{name, "refs/heads/" + name, sha, p, "branch"}, nil
		}
		if sha, ok := refs["refs/tags/"+name]; ok {
			return refPath{name, "refs/tags/" + name, sha, p, "tag"}, nil
		}
	}
	if isSHA(segs[0]) {
		sha, err := g.ResolveRef(ctx, segs[0])
		if err != nil {
			return refPath{}, err
		}
		return refPath{segs[0], sha, sha, strings.Join(segs[1:], "/"), "commit"}, nil
	}
	return refPath{}, store.ErrNotFound
}
