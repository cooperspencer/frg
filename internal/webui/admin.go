package webui

import (
	"errors"
	"fmt"
	"net/http"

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
		User *store.User
		Keys []store.SSHKey
		GPG  []store.GPGKey
		MFA  forge.MFA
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
	return u.render(w, 200, "user", d)
}

func (u *UI) saveUser(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	x, err := u.F.Store.UserByName(ctx, r.PathValue("user"))
	if err != nil {
		return err
	}
	do := r.PostFormValue("do")
	if x.IsOrg && do != "rename" && do != "delete" {
		return errors.New("an organization has no keys and can't be an admin")
	}
	if do == "key" || do == "admin" || do == "mfa" { // ways into an account
		if err := u.fresh(r); err != nil {
			return err
		}
	}
	switch do {
	case "mfa":
		err = u.F.ResetMFA(ctx, me, x)
	case "key":
		err = u.F.AddKeyWithAccess(ctx, me, x, line(r, "key"), r.PostFormValue("access"))
	case "gpg":
		_, err = u.F.AddGPGKey(ctx, me, x, text(r, "key"))
	case "rename":
		err = u.F.RenameUser(ctx, me, x, line(r, "name"))
	case "admin":
		err = u.F.SetAdmin(ctx, me, x, r.PostFormValue("id") == "yes")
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
	Runners []runnerRow
	Command string // starts the runner just created; shown once
}

type runnerRow struct {
	*store.Runner
	Serves string
}

func (u *UI) runnersPage(r *http.Request) (runnersPage, error) {
	d := runnersPage{page: u.page(r, "Runners")}
	rs, err := u.F.Store.Runners(r.Context())
	for _, rn := range rs {
		d.Runners = append(d.Runners, runnerRow{rn, u.F.RunnerRepos(rn)})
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
		d.Command = fmt.Sprintf("frg runner --server %s --token %s", u.F.Cfg.HTTP.PublicURL, tok)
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
		Version string
		Users   int
		GC      *forge.GCStats
	}{page: u.page(r, "Server"), Version: Version}
	if r.Method == http.MethodPost {
		if r.PostFormValue("do") != "gc" {
			return store.ErrNotFound
		}
		st, err := u.F.GCPackages(r.Context())
		if err != nil {
			return err
		}
		d.GC = &st
	}
	var err error
	if d.Users, err = u.F.Store.CountUsers(r.Context()); err != nil {
		return err
	}
	return u.render(w, 200, "server", d)
}
