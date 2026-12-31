package webui

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// Pages for site admins; routes() lets nobody else in.

// Version is shown to site admins.
var Version = "dev"

type userRow struct {
	*store.User
	Keys int
}

func (u *UI) users(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	if r.Method == http.MethodPost {
		if err := u.fresh(r); err != nil {
			return err
		}
		n, err := u.F.AdminCreateUserWithAccess(ctx, viewer(r), line(r, "name"), line(r, "key"), r.PostFormValue("access"), ticked(r, "admin"))
		if err != nil {
			return err
		}
		return saved(w, r, "/-/admin/users/"+n.Name)
	}
	all, err := u.F.Store.ListUsers(ctx)
	if err != nil {
		return err
	}
	d := struct {
		page
		Users []userRow
	}{page: u.page(r, "Users")}
	for _, x := range all {
		ks, err := u.F.Store.SSHKeys(ctx, x.ID)
		if err != nil {
			return err
		}
		d.Users = append(d.Users, userRow{x, len(ks)})
	}
	return u.render(w, 200, "users", d)
}

func (u *UI) user(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	x, err := u.F.Store.UserByName(ctx, r.PathValue("user"))
	if err != nil {
		return err
	}
	d := struct {
		page
		User        *store.User
		Keys        []store.SSHKey
		GPG         []store.GPGKey
		MFA         forge.MFA
		PkgUsage    *forge.PackageUsage
		PkgDefaults struct {
			MaxOwnerBytes int64
			KeepDays      int
			KeepVersions  int
		}
	}{page: u.page(r, x.Name), User: x}
	if d.Keys, err = u.F.Store.SSHKeys(ctx, x.ID); err != nil {
		return err
	}
	if d.GPG, err = u.F.GPGKeys(ctx, x.ID); err != nil {
		return err
	}
	if d.MFA, err = u.F.MFA(ctx, x.ID); err != nil {
		return err
	}
	if u.F.Cfg.Packages.Enabled {
		if pu, err := u.F.PackageUsage(ctx, viewer(r), x); err == nil {
			d.PkgUsage = pu
		}
		d.PkgDefaults.MaxOwnerBytes = u.F.Cfg.Packages.MaxOwnerBytes
		d.PkgDefaults.KeepDays = u.F.Cfg.Packages.KeepDays
		d.PkgDefaults.KeepVersions = u.F.Cfg.Packages.KeepVersions
	}
	return u.render(w, 200, "user", d)
}

func parseOptInt64(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return -1, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%q must be a non-negative number (or empty for server default)", s)
	}
	return n, nil
}

func parseOptInt(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return -1, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%q must be a non-negative number (or empty for server default)", s)
	}
	return n, nil
}

func (u *UI) saveUser(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	x, err := u.F.Store.UserByName(ctx, r.PathValue("user"))
	if err != nil {
		return err
	}
	do := r.PostFormValue("do")
	if x.IsOrg && do != "rename" && do != "delete" && do != "pkg-quota" {
		return errors.New("an organization has no keys and can't be an admin")
	}
	if do == "key" || do == "delete-key" || do == "gpg" || do == "rename" || do == "admin" || do == "mfa" || do == "suspend" || do == "unsuspend" || do == "revoke-sessions" || do == "revoke-tokens" || do == "delete" { // sensitive account controls
		if err := u.fresh(r); err != nil {
			return err
		}
	}
	switch do {
	case "mfa":
		err = u.F.ResetMFA(ctx, me, x)
	case "suspend":
		err = u.F.SuspendUser(ctx, me, x, true)
	case "unsuspend":
		err = u.F.SuspendUser(ctx, me, x, false)
	case "revoke-sessions":
		err = u.F.RevokeUserSessions(ctx, me, x)
	case "revoke-tokens":
		err = u.F.RevokeUserTokens(ctx, me, x)
	case "delete-key":
		var id int64
		if id, err = formID(r); err == nil {
			err = u.F.AdminDeleteUserKey(ctx, me, x, id)
		}
	case "key":
		err = u.F.AddKeyWithAccess(ctx, me, x, line(r, "key"), r.PostFormValue("access"))
	case "gpg":
		_, err = u.F.AddGPGKey(ctx, me, x, text(r, "key"))
	case "rename":
		err = u.F.RenameUser(ctx, me, x, line(r, "name"))
	case "admin":
		err = u.F.SetAdmin(ctx, me, x, r.PostFormValue("id") == "yes")
	case "pkg-quota":
		var st store.OwnerPackageSettings
		if st.MaxBytes, err = parseOptInt64(line(r, "max_bytes")); err == nil {
			if st.KeepDays, err = parseOptInt(line(r, "keep_days")); err == nil {
				if st.KeepVersions, err = parseOptInt(line(r, "keep_versions")); err == nil {
					err = u.F.SetOwnerPackageSettings(ctx, me, x, st)
				}
			}
		}
	case "delete":
		if err = confirmed(r, x.Name); err == nil {
			err = u.F.DeleteUser(ctx, me, x)
		}
		if err == nil {
			return saved(w, r, "/-/admin/users")
		}
	default:
		err = store.ErrNotFound
	}
	if err != nil {
		return err
	}
	return saved(w, r, "/-/admin/users/"+x.Name)
}

type runnersPage struct {
	page
	Runners      []runnerRow
	Command      string // starts or registers the runner; shown once
	CommandTitle string
	CommandHint  string
}

type runnerRow struct {
	*store.Runner
	Serves   string
	Platform string
	ScopeTag string
}

func (u *UI) runnersPage(r *http.Request) (runnersPage, error) {
	d := runnersPage{page: u.page(r, "Runners")}
	rs, err := u.F.Store.Runners(r.Context())
	for _, rn := range rs {
		plat := rn.Executor
		if rn.OS != "" || rn.Arch != "" {
			oa := strings.Trim(rn.OS+"/"+rn.Arch, "/")
			if plat != "" {
				plat += " · " + oa
			} else {
				plat = oa
			}
		}
		scope := rn.Scope
		if scope == "" {
			scope = store.RunnerScopeInstance
		}
		switch scope {
		case store.RunnerScopeOrg:
			if rn.OwnerName != "" {
				scope = "org:" + rn.OwnerName
			}
		case store.RunnerScopeRepo:
			if rn.RepoName != "" {
				scope = "repo:" + rn.RepoName
			}
		}
		d.Runners = append(d.Runners, runnerRow{Runner: rn, Serves: u.F.RunnerRepos(rn), Platform: plat, ScopeTag: scope})
	}
	return d, err
}

func (u *UI) runners(w http.ResponseWriter, r *http.Request) error {
	d, err := u.runnersPage(r)
	if err != nil {
		return err
	}
	return u.render(w, 200, "runners", d)
}

func (u *UI) saveRunner(w http.ResponseWriter, r *http.Request) error {
	ctx, me, do := r.Context(), viewer(r), r.PostFormValue("do")
	if do == "create" || do == "reg-token" || do == "rotate" || do == "delete" || do == "access" || do == "labels" || do == "enable" || do == "disable" || do == "drain" || do == "undrain" {
		if err := u.fresh(r); err != nil {
			return err
		}
	}
	labels, err := store.ParseLabels(line(r, "labels"))
	if err != nil {
		return err
	}
	if do == "create" {
		tok, err := u.F.CreateRunner(ctx, me, line(r, "name"), labels, forge.RunnerAccess{Repos: forge.SplitRepos(line(r, "repos")), Protected: ticked(r, "protected")})
		if err != nil {
			return err
		}
		d, err := u.runnersPage(r)
		if err != nil {
			return err
		}
		d.CommandTitle = "Start the runner"
		d.CommandHint = "Run this on any machine with Docker, Podman, or Kubernetes. The token in it isn't shown again."
		d.Command = fmt.Sprintf("frg runner --server %s --token %s", u.F.Cfg.HTTP.PublicURL, tok)
		w.Header().Set("Cache-Control", "no-store")
		return u.render(w, 200, "runners", d)
	}
	if do == "reg-token" {
		tok, _, err := u.F.CreateRunnerRegToken(ctx, me, store.RunnerScopeInstance, nil, nil, labels, ticked(r, "protected"), 0)
		if err != nil {
			return err
		}
		d, err := u.runnersPage(r)
		if err != nil {
			return err
		}
		d.CommandTitle = "Registration token created (expires in 1 hour)"
		d.CommandHint = "Use this single-use token to self-register a runner and write its credential file. It isn't shown again."
		d.Command = fmt.Sprintf("frg register-runner --server %s --registration-token %s --name runner-1 --token-file /etc/frg/runner.token", u.F.Cfg.HTTP.PublicURL, tok)
		w.Header().Set("Cache-Control", "no-store")
		return u.render(w, 200, "runners", d)
	}
	id, err := formID(r)
	if err != nil {
		return err
	}
	switch do {
	case "labels":
		err = u.F.SetRunnerLabels(ctx, me, id, labels)
	case "access":
		err = u.F.SetRunnerAccess(ctx, me, id, forge.RunnerAccess{Repos: forge.SplitRepos(line(r, "repos")), Protected: ticked(r, "protected")})
	case "enable", "disable":
		err = u.F.SetRunnerEnabled(ctx, me, id, do == "enable")
	case "drain", "undrain":
		err = u.F.SetRunnerDraining(ctx, me, id, do == "drain")
	case "rotate":
		tok, rerr := u.F.RotateRunnerToken(ctx, me, id)
		if rerr != nil {
			return rerr
		}
		d, derr := u.runnersPage(r)
		if derr != nil {
			return derr
		}
		d.CommandTitle = "Runner token rotated"
		d.CommandHint = "The previous token has been revoked immediately. Update the runner's token file and restart it."
		d.Command = fmt.Sprintf("frg runner --server %s --token %s", u.F.Cfg.HTTP.PublicURL, tok)
		w.Header().Set("Cache-Control", "no-store")
		return u.render(w, 200, "runners", d)
	case "delete":
		err = u.F.DeleteRunner(ctx, me, id)
	default:
		err = store.ErrNotFound
	}
	if err != nil {
		return err
	}
	return saved(w, r, "/-/admin/runners")
}

func (u *UI) server(w http.ResponseWriter, r *http.Request) error {
	d := struct {
		page
		Version  string
		Users    int
		PkgUsed  int64
		PkgLimit int64
		Expired  *int64
		GC       *forge.GCStats
	}{page: u.page(r, "Server"), Version: Version}
	if r.Method == http.MethodPost {
		switch r.PostFormValue("do") {
		case "gc":
			exp, err := u.F.AdminExpirePackages(r.Context(), viewer(r))
			if err != nil {
				return err
			}
			st, err := u.F.AdminGCPackages(r.Context(), viewer(r))
			if err != nil {
				return err
			}
			d.Expired = &exp
			d.GC = &st
		default:
			return store.ErrNotFound
		}
	}
	var err error
	if d.Users, err = u.F.Store.CountUsers(r.Context()); err != nil {
		return err
	}
	if u.F.Cfg.Packages.Enabled {
		d.PkgUsed, d.PkgLimit, _ = u.F.ServerPackageUsage(r.Context(), viewer(r))
	}
	return u.render(w, 200, "server", d)
}
