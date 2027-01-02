package webui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// Repository settings, for its admins. Every form posts "do" (what to do) and
// mostly "id" (with what).

// line reads a one-line field; a form can send line breaks in it anyway.
func line(r *http.Request, name string) string {
	return strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, r.PostFormValue(name)))
}

// text reads a field with several lines.
func text(r *http.Request, name string) string {
	return strings.ReplaceAll(r.PostFormValue(name), "\r\n", "\n")
}

func ticked(r *http.Request, name string) bool { return r.PostFormValue(name) != "" }

// keepOr is a checkbox that only ever adds: not ticked, everything stays as is.
func keepOr(on bool) *bool {
	if !on {
		return nil
	}
	return &on
}

func formID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil {
		return 0, store.ErrNotFound
	}
	return id, nil
}

// confirmed checks the name typed before something is deleted for good.
func confirmed(r *http.Request, names ...string) error {
	if !slices.Contains(names, line(r, "confirm")) {
		return errors.New("the name you typed doesn't match, so nothing was deleted")
	}
	return nil
}

// saved goes to a page that says so.
func saved(w http.ResponseWriter, r *http.Request, to string) error {
	return see(w, r, escapePath(to)+"?saved")
}

// adminRepo resolves a repository the viewer may administer.
func (u *UI) adminRepo(r *http.Request) (page, *gitx.Repo, error) {
	p, g, err := u.repo(r, "settings", "Settings")
	if err == nil && !p.Repo.IsAdmin() {
		err = forge.ErrForbidden
	}
	return p, g, err
}

var intervals = []string{"10m", "1h", "8h", "1d"}

type mirrorForm struct {
	*store.Mirror
	Every     string
	Intervals []string
}

func newMirrorForm(m *store.Mirror) mirrorForm {
	f := mirrorForm{Mirror: m, Every: forge.FormatInterval(m.Interval), Intervals: intervals}
	if m.Direction == forge.MirrorPush {
		f.Intervals = append([]string{"0"}, f.Intervals...)
	}
	if !slices.Contains(f.Intervals, f.Every) {
		f.Intervals = append(slices.Clone(f.Intervals), f.Every)
	}
	return f
}

// Pull: whether the repository follows the remote.
func (f mirrorForm) Pull() bool { return f.Direction == forge.MirrorPull }

// hookForm is a webhook (or a new one) with the events to choose from.
type hookForm struct {
	*store.Webhook
	All []string
}

// Wants tells whether the webhook gets event.
func (h hookForm) Wants(event string) bool { return slices.Contains(h.Events, event) }

func newHookForm(h *store.Webhook) hookForm { return hookForm{Webhook: h, All: forge.WebhookEvents} }

type envForm struct {
	store.Environment
	Secrets   []forge.SecretInfo
	Variables []store.EnvironmentVariable
}

func splitListField(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func (u *UI) settings(w http.ResponseWriter, r *http.Request) error {
	return u.settingsPage(w, r, "")
}

// settingsPage shows a section of the settings; secret is the secret of a
// webhook that was just added, shown only then.
func (u *UI) settingsPage(w http.ResponseWriter, r *http.Request, secret string) error {
	ctx := r.Context()
	p, g, err := u.adminRepo(r)
	if err != nil {
		return err
	}
	rp := p.Repo.Repo
	d := struct {
		page
		Section      string
		Branches     []string
		LFSFiles     int
		LFSSize      int64
		LFSLocks     []*store.LFSLock
		Use          forge.ArtifactUsage
		CacheUse     forge.CacheUsage
		Caches       []store.CacheEntry
		CI           any // the server's settings
		Collabs      []store.Collaborator
		Rules        []protect.Rule
		NewRule      protect.Rule
		NewTags      protect.Rule
		Targets      []string             // who can get the repository
		Secrets      []forge.SecretInfo   // the repository's
		Inherited    []forge.SecretInfo   // its owner's
		Refs         []string             // whose runs get protected ones
		Variables    []forge.VariableInfo // the repository's
		TheirVars    []forge.VariableInfo // its owner's
		Environments []envForm
		Mirrors      []mirrorForm
		NewMirror    mirrorForm
		Hooks        []hookForm
		NewHook      hookForm
		Secret       string
		Hook         *store.Webhook    // whose deliveries are shown
		Sent         []*store.Delivery // its deliveries
		Delivery     *store.Delivery   // one shown in full
	}{page: p, Section: r.PathValue("section"), CI: u.F.Cfg.CI, NewRule: protect.Rule{Pattern: rp.DefaultBranch, BlockOnChanges: true}, NewTags: protect.Rule{Pattern: protect.TagPrefix}}
	switch d.Section {
	case "":
		refs, err := g.RefMap(ctx)
		if err != nil {
			return err
		}
		d.Branches = listRefs(refs).Branches
		if d.Targets, err = u.F.TransferTargets(ctx, p.Me, rp); err != nil {
			return err
		}
		if d.Use, err = u.F.ArtifactUsage(ctx, rp); err != nil {
			return err
		}
		if d.CacheUse, err = u.F.CacheUsage(ctx, rp); err != nil {
			return err
		}
		if d.Caches, err = u.F.ListCaches(ctx, p.Me, rp); err != nil {
			return err
		}
		if d.LFSFiles, d.LFSSize, err = u.F.Store.LFSUsage(ctx, rp.ID); err != nil {
			return err
		}
		if d.LFSLocks, _, err = u.F.ListLFSLocks(ctx, p.Me, rp, "", "", "", forge.DefaultLFSLockLimit); err != nil {
			return err
		}
	case "access":
		if d.Collabs, err = u.F.Store.Collaborators(ctx, rp.ID); err != nil {
			return err
		}
	case "branches":
		if d.Rules, err = u.F.Protections(ctx, p.Me, rp); err != nil {
			return err
		}
	case "secrets":
		all, err := u.F.RepoSecrets(ctx, p.Me, rp)
		if err != nil {
			return err
		}
		for _, s := range all {
			if s.Owner == "" {
				d.Secrets = append(d.Secrets, s)
			} else {
				d.Inherited = append(d.Inherited, s)
			}
		}
		if d.Refs, err = u.F.SecretRefs(ctx, p.Me, rp); err != nil {
			return err
		}
	case "variables":
		all, err := u.F.RepoVariables(ctx, p.Me, rp)
		if err != nil {
			return err
		}
		for _, v := range all {
			if v.Owner == "" {
				d.Variables = append(d.Variables, v)
			} else {
				d.TheirVars = append(d.TheirVars, v)
			}
		}
	case "environments":
		envs, err := u.F.Environments(ctx, p.Me, rp)
		if err != nil {
			return err
		}
		for _, e := range envs {
			ss, err := u.F.EnvironmentSecrets(ctx, p.Me, rp, e.Name)
			if err != nil {
				return err
			}
			vs, _ := u.F.EnvironmentVariables(ctx, p.Me, rp, e.Name)
			d.Environments = append(d.Environments, envForm{Environment: e, Secrets: ss, Variables: vs})
		}
	case "mirrors":
		ms, err := u.F.Mirrors(ctx, p.Me, rp)
		if err != nil {
			return err
		}
		for _, m := range ms {
			d.Mirrors = append(d.Mirrors, newMirrorForm(m))
		}
		d.NewMirror = newMirrorForm(&store.Mirror{Direction: forge.MirrorPush})
	case "hooks":
		if err := u.hookSection(r, rp, &d.Hooks, &d.Hook, &d.Sent, &d.Delivery); err != nil {
			return err
		}
		d.NewHook, d.Secret = newHookForm(&store.Webhook{Events: []string{"push"}, Active: true}), secret
		if secret != "" {
			noStore(w)
		}
	default:
		return store.ErrNotFound
	}
	return u.render(w, 200, "settings", d)
}

func (u *UI) saveSettings(w http.ResponseWriter, r *http.Request) error {
	p, g, err := u.adminRepo(r)
	if err != nil {
		return err
	}
	at := p.Repo.Path() + "/settings"
	section, do := r.PathValue("section"), r.PostFormValue("do")
	if section == "secrets" || section == "variables" || section == "environments" || section == "access" || section == "branches" || section == "hooks" || section == "mirrors" || (section == "" && (do == "delete" || do == "transfer")) {
		if err := u.fresh(r); err != nil {
			return err
		}
	}
	switch section {
	case "":
		switch do {
		case "save":
			err = u.saveRepo(r, p.Repo.Repo, g)
		case "lfs-unlock":
			var id int64
			if id, err = formID(r); err == nil {
				_, err = u.F.DeleteLFSLock(r.Context(), p.Me, p.Repo.Repo, id, true)
			}
		case "delete-cache":
			var id int64
			if id, err = formID(r); err == nil {
				err = u.F.DeleteCache(r.Context(), p.Me, p.Repo.Repo, id)
			}
		case "purge-caches":
			_, err = u.F.PurgeRepoCaches(r.Context(), p.Me, p.Repo.Repo)
		case "rename":
			err = u.F.RenameRepo(r.Context(), p.Me, p.Repo.Repo, line(r, "name"))
			at = p.Repo.Path() + "/settings"
		case "transfer":
			err = u.F.TransferRepo(r.Context(), p.Me, p.Repo.Repo, line(r, "owner"))
			at = p.Repo.Path() + "/settings"
		case "archive", "unarchive":
			err = u.F.SetArchived(r.Context(), p.Me, p.Repo.Repo, do == "archive")
		case "delete":
			if err = confirmed(r, p.Repo.Name, p.Repo.FullName()); err == nil {
				err = u.F.DeleteRepo(r.Context(), p.Me, p.Repo.Repo)
			}
			if err == nil {
				return see(w, r, "/")
			}
		default:
			err = store.ErrNotFound
		}
	case "access":
		err = u.saveAccess(r, p, do)
	case "branches":
		err = u.saveRule(r, p, do)
	case "secrets":
		switch do {
		case "set":
			err = u.F.SetRepoSecret(r.Context(), p.Me, p.Repo.Repo, line(r, "name"), text(r, "value"), keepOr(ticked(r, "protected")))
		case "protect", "unprotect":
			err = u.F.ProtectRepoSecret(r.Context(), p.Me, p.Repo.Repo, r.PostFormValue("id"), do == "protect")
		case "remove":
			err = u.F.DeleteRepoSecret(r.Context(), p.Me, p.Repo.Repo, r.PostFormValue("id"))
		default:
			err = store.ErrNotFound
		}
	case "variables":
		switch do {
		case "var-set":
			err = u.F.SetRepoVariable(r.Context(), p.Me, p.Repo.Repo, line(r, "name"), text(r, "value"))
		case "var-remove":
			err = u.F.DeleteRepoVariable(r.Context(), p.Me, p.Repo.Repo, r.PostFormValue("id"))
		default:
			err = store.ErrNotFound
		}
	case "environments":
		err = u.saveEnvironment(r, p, do)
	case "mirrors":
		err = u.saveMirror(r, p, do)
	case "hooks":
		var secret string
		if secret, err = u.saveHook(r, p, do); err == nil && secret != "" {
			return u.settingsPage(w, r, secret)
		}
		if err == nil && (do == "ping" || do == "redeliver") { // to its deliveries
			return see(w, r, escapePath(at+"/hooks")+"?hook="+url.QueryEscape(r.PostFormValue("id"))+"&saved")
		}
	default:
		err = store.ErrNotFound
	}
	if err != nil {
		return err
	}
	if section != "" {
		at += "/" + section
	}
	return saved(w, r, at)
}

func (u *UI) saveRepo(r *http.Request, rp *store.Repo, g *gitx.Repo) error {
	c := *rp
	c.Description, c.DefaultBranch = line(r, "description"), line(r, "branch")
	c.Private, c.LFS = ticked(r, "private"), ticked(r, "lfs")
	var err error
	if c.KeepLogDays, err = forge.ParseKeepDays(line(r, "keep_logs")); err != nil {
		return err
	}
	if c.KeepArtifactDays, err = forge.ParseKeepDays(line(r, "keep_artifacts")); err != nil {
		return err
	}
	if _, err := g.ResolveRef(r.Context(), "refs/heads/"+c.DefaultBranch); err != nil && !g.IsEmpty(r.Context()) {
		return fmt.Errorf("branch %q does not exist", c.DefaultBranch)
	}
	return u.F.UpdateRepo(r.Context(), viewer(r), &c)
}

func (u *UI) saveAccess(r *http.Request, p page, do string) error {
	switch do {
	case "set":
		return u.F.SetCollaborator(r.Context(), p.Me, p.Repo.Repo, line(r, "user"), r.PostFormValue("role"))
	case "remove":
		id, err := formID(r)
		if err != nil {
			return err
		}
		return u.F.RemoveCollaborator(r.Context(), p.Me, p.Repo.Repo, id)
	}
	return store.ErrNotFound
}

func (u *UI) saveEnvironment(r *http.Request, p page, do string) error {
	ctx, rp := r.Context(), p.Repo.Repo
	switch do {
	case "set":
		wait, err := forge.ParseEnvironmentWait(line(r, "wait"))
		if err != nil {
			return err
		}
		reqApp := 1
		if s := line(r, "required_approvals"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil {
				return errors.New("required approvals must be a number")
			}
			reqApp = n
		}
		_, err = u.F.SetEnvironment(ctx, p.Me, rp, store.Environment{
			Name:              line(r, "name"),
			URL:               line(r, "url"),
			Refs:              splitListField(text(r, "refs")),
			Approvers:         splitListField(text(r, "approvers")),
			RequiredApprovals: reqApp,
			WaitSeconds:       wait,
			AllowSelfApprove:  ticked(r, "allow_self_approve"),
			ProtectedOnly:     ticked(r, "protected_only"),
			Locked:            ticked(r, "locked"),
		})
		return err
	case "remove":
		return u.F.DeleteEnvironment(ctx, p.Me, rp, r.PostFormValue("id"))
	case "secret-set":
		return u.F.SetEnvironmentSecret(ctx, p.Me, rp, line(r, "env"), line(r, "name"), text(r, "value"))
	case "secret-remove":
		return u.F.DeleteEnvironmentSecret(ctx, p.Me, rp, line(r, "file"), r.PostFormValue("id"))
	case "var-set":
		return u.F.SetEnvironmentVariable(ctx, p.Me, rp, line(r, "env"), line(r, "name"), text(r, "value"))
	case "var-remove":
		return u.F.DeleteEnvironmentVariable(ctx, p.Me, rp, line(r, "file"), r.PostFormValue("id"))
	}
	return store.ErrNotFound
}

func (u *UI) saveRule(r *http.Request, p page, do string) error {
	old := r.PostFormValue("id") // the rule's pattern
	switch do {
	case "set":
		rule := protect.Rule{Pattern: line(r, "pattern"), Push: r.PostFormValue("push"), Checks: strings.Split(line(r, "checks"), ","),
			AllowForce: ticked(r, "force"), AllowDelete: ticked(r, "delete"), BlockOnChanges: ticked(r, "changes"), BlockOnThreads: ticked(r, "threads"),
			RequireSigned: ticked(r, "signed"), MergeResult: ticked(r, "merge_result"), AdminBypass: ticked(r, "bypass"),
			BlockOnSecrets: ticked(r, "block_secrets"), BlockOnTestFailures: ticked(r, "block_test_failures")}
		if ticked(r, "tags") {
			rule.Pattern = protect.TagPattern(rule.Pattern)
		}
		if n := line(r, "approvals"); n != "" {
			var err error
			if rule.Approvals, err = strconv.Atoi(n); err != nil {
				return errors.New("required approvals must be a number")
			}
		}
		if s := line(r, "max_critical_vulns"); s != "" {
			v, err := strconv.Atoi(s)
			if err != nil {
				return errors.New("max critical vulnerabilities must be a number")
			}
			rule.MaxCriticalVulns = &v
		}
		if s := line(r, "max_high_vulns"); s != "" {
			v, err := strconv.Atoi(s)
			if err != nil {
				return errors.New("max high vulnerabilities must be a number")
			}
			rule.MaxHighVulns = &v
		}
		if s := line(r, "min_coverage"); s != "" {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return errors.New("minimum coverage must be a number")
			}
			rule.MinCoverage = &v
		}
		if s := line(r, "max_coverage_drop"); s != "" {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return errors.New("max coverage drop must be a number")
			}
			rule.MaxCoverageDrop = &v
		}
		if err := rule.Validate(); err != nil {
			return err
		}
		if err := u.F.SetProtection(r.Context(), p.Me, p.Repo.Repo, rule); err != nil {
			return err
		}
		if old == "" || old == rule.Pattern {
			return nil
		}
		return u.F.RemoveProtection(r.Context(), p.Me, p.Repo.Repo, old)
	case "remove":
		return u.F.RemoveProtection(r.Context(), p.Me, p.Repo.Repo, old)
	}
	return store.ErrNotFound
}

func mirrorOptions(r *http.Request) (forge.MirrorOptions, error) {
	d, err := forge.ParseInterval(line(r, "interval"))
	return forge.MirrorOptions{URL: line(r, "url"), Username: line(r, "username"), Password: line(r, "password"),
		Interval: d, RunCI: ticked(r, "ci")}, err
}

func (u *UI) saveMirror(r *http.Request, p page, do string) error {
	ctx, rp := r.Context(), p.Repo.Repo
	if do == "add" {
		o, err := mirrorOptions(r)
		if err == nil {
			_, err = u.F.AddPushMirror(ctx, p.Me, rp, o)
		}
		return err
	}
	id, err := formID(r)
	if err != nil {
		return err
	}
	switch do {
	case "save":
		o, err := mirrorOptions(r)
		if err != nil {
			return err
		}
		return u.F.UpdateMirror(ctx, p.Me, rp, id, o)
	case "sync":
		return u.F.SyncMirrorNow(ctx, p.Me, rp, id)
	case "remove":
		return u.F.RemoveMirror(ctx, p.Me, rp, id)
	}
	return store.ErrNotFound
}

// hookSection loads the webhooks, and with ?hook= the deliveries of one,
// with ?delivery= one of them in full.
func (u *UI) hookSection(r *http.Request, rp *store.Repo, hooks *[]hookForm, hook **store.Webhook, sent *[]*store.Delivery, one **store.Delivery) error {
	ctx, me, sc := r.Context(), viewer(r), forge.WebhookScope{Repo: rp}
	hs, err := u.F.Webhooks(ctx, me, sc)
	if err != nil {
		return err
	}
	for _, h := range hs {
		*hooks = append(*hooks, newHookForm(h))
	}
	id, err := strconv.ParseInt(r.URL.Query().Get("hook"), 10, 64)
	if err != nil {
		return nil
	}
	if *hook, err = u.F.Webhook(ctx, me, sc, id); err != nil {
		return err
	}
	if *sent, err = u.F.WebhookDeliveries(ctx, me, sc, id); err != nil {
		return err
	}
	if did, err := strconv.ParseInt(r.URL.Query().Get("delivery"), 10, 64); err == nil {
		if *one, err = u.F.WebhookDelivery(ctx, me, sc, id, did); err != nil {
			return err
		}
	}
	return nil
}

func hookOptions(r *http.Request) forge.WebhookOptions {
	return forge.WebhookOptions{URL: line(r, "url"), Secret: line(r, "secret"), Events: r.PostForm["events"], Active: ticked(r, "active")}
}

// saveHook changes webhooks; it returns the secret of one that it added.
func (u *UI) saveHook(r *http.Request, p page, do string) (string, error) {
	ctx, sc := r.Context(), forge.WebhookScope{Repo: p.Repo.Repo}
	if do == "add" {
		o := hookOptions(r)
		_, secret, err := u.F.AddWebhook(ctx, p.Me, sc, o)
		if o.Secret != "" {
			secret = "" // they know it
		}
		return secret, err
	}
	id, err := formID(r)
	if err != nil {
		return "", err
	}
	switch do {
	case "save":
		return "", u.F.UpdateWebhook(ctx, p.Me, sc, id, hookOptions(r))
	case "ping":
		_, err = u.F.PingWebhook(ctx, p.Me, sc, id)
		return "", err
	case "redeliver":
		did, err := strconv.ParseInt(r.PostFormValue("delivery"), 10, 64)
		if err != nil {
			return "", store.ErrNotFound
		}
		_, err = u.F.RedeliverWebhook(ctx, p.Me, sc, id, did)
		return "", err
	case "remove":
		return "", u.F.RemoveWebhook(ctx, p.Me, sc, id)
	}
	return "", store.ErrNotFound
}

type newMirrorPage struct {
	page
	Owners           []string
	Owner, Name, Err string
	Private          bool
	Form             mirrorForm
}

// newMirror creates a repository that follows another one.
func (u *UI) newMirror(w http.ResponseWriter, r *http.Request) error {
	own, err := u.owners(r)
	if err != nil {
		return err
	}
	d := newMirrorPage{page: u.page(r, "New mirror"), Owners: own, Private: true}
	m := &store.Mirror{Direction: forge.MirrorPull, Interval: forge.DefaultMirrorInterval}
	if r.Method == http.MethodPost {
		d.Owner, d.Name, d.Private = line(r, "owner"), line(r, "name"), ticked(r, "private")
		o, err := mirrorOptions(r)
		if err == nil {
			var rp *store.Repo
			if rp, err = u.F.CreatePullMirror(r.Context(), d.Me, d.Owner, d.Name, "", d.Private, o); err == nil {
				return see(w, r, escapePath("/"+rp.FullName()))
			}
		}
		d.Err = err.Error()
		m.URL, m.Username, m.Interval, m.RunCI = o.URL, o.Username, o.Interval, o.RunCI
	}
	d.Form = newMirrorForm(m)
	code := 200
	if d.Err != "" {
		code = http.StatusUnprocessableEntity
	}
	return u.render(w, code, "newmirror", d)
}

// ---------------------------------------------------------------- activity

func (u *UI) repoActivity(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "activity", "Activity")
	if err != nil {
		return err
	}
	evs, err := u.F.Store.RepoEvents(r.Context(), p.Repo.ID, 300)
	if err != nil {
		return err
	}
	return u.renderEvents(w, p, evs)
}

func (u *UI) activity(w http.ResponseWriter, r *http.Request) error {
	evs, err := u.F.Feed(r.Context(), viewer(r), 200)
	if err != nil {
		return err
	}
	return u.renderEvents(w, u.page(r, "Activity"), evs)
}

func (u *UI) renderEvents(w http.ResponseWriter, p page, evs []store.Event) error {
	return u.render(w, 200, "activity", struct {
		page
		Events []store.Event
	}{p, evs})
}

// mirrorOf describes where a mirror comes from, for its header.
func (u *UI) mirrorOf(ctx context.Context, rp *store.Repo) *store.Mirror {
	if !rp.Mirror {
		return nil
	}
	m, err := u.F.Store.PullMirror(ctx, rp.ID)
	if err != nil {
		return nil
	}
	m.URL = logging.RedactURL(m.URL) // every reader sees it
	return m
}
