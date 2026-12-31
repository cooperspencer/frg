package forge

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// Accounts, site admins and runners. Interfaces only call these methods, never
// the store, so that the same checks apply everywhere (people_test.go sees to
// it). Changes to who may do what are logged with who made them; those to a
// single repository show up in its activity instead.

// audit starts the log entry for a change made by actor. It always emits via
// the dedicated audit logger (tagged "audit": true) regardless of log.level.
func (f *Forge) audit(actor *store.User) *zerolog.Event {
	by := "system"
	if actor != nil {
		by = actor.Name
	}
	return f.auditLog.Info().Str("by", by)
}

// UpdateProfile changes the full name and email address of a user (by
// themselves or a site admin) or an organization (by its owners or a site
// admin).
func (f *Forge) UpdateProfile(ctx context.Context, actor, u *store.User, fullName, email string) error {
	return f.UpdateAccount(ctx, actor, u, fullName, email, nil)
}

// UpdateAccount changes the full name, email address, and optional email
// notification preference of a user (by themselves or a site admin) or an
// organization (by its owners or a site admin).
func (f *Forge) UpdateAccount(ctx context.Context, actor, u *store.User, fullName, email string, emailNotifications *bool) error {
	if !f.CanManageOwnerSecrets(ctx, actor, u) {
		return ErrForbidden
	}
	email = strings.TrimSpace(email)
	if strings.ContainsAny(email, "\r\n\x00") {
		return errors.New("invalid email address")
	}
	if emailNotifications != nil && *emailNotifications {
		if u.IsOrg {
			return errors.New("organizations cannot enable email notifications")
		}
		if email == "" {
			return errors.New("an email address is required to enable email notifications")
		}
		if _, err := mail.ParseAddress(email); err != nil {
			return fmt.Errorf("invalid email address: %w", err)
		}
	}
	if err := f.Store.SetProfile(ctx, u.ID, fullName, email); err != nil {
		return err
	}
	nextNotif := u.EmailNotifications
	notifChanged := false
	if emailNotifications != nil {
		nextNotif = *emailNotifications
		notifChanged = true
	} else if email == "" && u.EmailNotifications {
		nextNotif = false
		notifChanged = true
	}
	if notifChanged {
		if err := f.Store.SetEmailNotifications(ctx, u.ID, nextNotif); err != nil {
			return err
		}
		if nextNotif != u.EmailNotifications {
			f.audit(actor).Str("user", u.Name).Bool("email_notifications", nextNotif).Msg("email notifications changed")
		}
		u.EmailNotifications = nextNotif
	}
	// commits signed by an address are attributed to whoever claims it
	if email != u.Email {
		f.audit(actor).Str("user", u.Name).Str("old", u.Email).Str("new", email).Msg("email address changed")
	}
	u.FullName, u.Email = fullName, email
	return nil
}

// SetEmailNotifications enables or disables outbound email notifications for u.
func (f *Forge) SetEmailNotifications(ctx context.Context, actor, u *store.User, on bool) error {
	return f.UpdateAccount(ctx, actor, u, u.FullName, u.Email, &on)
}

// SetAdmin makes u a site admin, or takes that away. Site admins can't do it
// to themselves, and one always remains.
func (f *Forge) SetAdmin(ctx context.Context, actor, u *store.User, on bool) error {
	if err := requireAdmin(actor); err != nil {
		return err
	}
	if actor.ID == u.ID {
		return errors.New("you cannot change your own admin flag; another admin can")
	}
	if u.IsOrg && on {
		return errors.New("an organization can't be an admin")
	}
	if err := f.Store.SetAdmin(ctx, u.ID, on); err != nil {
		return err
	}
	u.IsAdmin = on
	f.audit(actor).Str("user", u.Name).Bool("admin", on).Msg("site admin changed")
	f.recordAuditDB(ctx, actor, "user.set_admin", u.Name, "ok", "", fmt.Sprintf("admin=%v", on))
	return nil
}

// canAddKeys: keys are ways into an account, so only its user and site admins
// add them. Organizations don't sign in.
func canAddKeys(actor, u *store.User) error {
	if actor == nil || u == nil || (actor.Grant != nil && len(actor.Grant.Repos) > 0) || (actor.ID != u.ID && !actor.SiteAdmin()) {
		return ErrForbidden
	}
	if u.IsOrg {
		return errors.New("an organization has no keys")
	}
	return nil
}

// CanManageRunner reports whether actor may inspect, drain, rotate, or delete rn.
func (f *Forge) CanManageRunner(ctx context.Context, actor *store.User, rn *store.Runner) bool {
	if actor == nil {
		return false
	}
	if actor.SiteAdmin() && (actor.Grant == nil || len(actor.Grant.Repos) == 0) {
		return true
	}
	switch rn.Scope {
	case store.RunnerScopeOrg:
		if rn.OwnerID == 0 {
			return false
		}
		org, err := f.Store.UserByID(ctx, rn.OwnerID)
		if err != nil || !org.IsOrg {
			return false
		}
		return f.CanManageOrg(ctx, actor, org)
	case store.RunnerScopeRepo:
		if rn.RepoID == 0 {
			return false
		}
		r, err := f.Store.RepoByID(ctx, rn.RepoID)
		if err != nil {
			return false
		}
		return f.AccessLevel(ctx, actor, r) >= store.AccessAdmin
	}
	return false
}

// CreateRunner registers an instance-scoped runner and returns its token (site admins).
func (f *Forge) CreateRunner(ctx context.Context, actor *store.User, name string, labels []string, access RunnerAccess) (string, error) {
	if err := requireAdmin(actor); err != nil {
		return "", err
	}
	all, ids, err := f.runnerRepoIDs(ctx, access.Repos)
	if err != nil {
		return "", err
	}
	tok, err := f.Store.CreateRunner(ctx, name, labels)
	if err != nil {
		return "", err
	}
	r, err := f.Store.RunnerByToken(ctx, tok)
	if err != nil {
		return "", err
	}
	if err = f.Store.SetRunnerRepos(ctx, r.ID, all, ids); err == nil {
		err = f.Store.SetRunnerProtected(ctx, r.ID, access.Protected)
	}
	if err != nil {
		f.Store.DeleteRunner(ctx, r.ID)
		return "", err
	}
	f.audit(actor).Str("runner", name).Str("scope", store.RunnerScopeInstance).Strs("labels", labels).Strs("repos", access.Repos).Bool("protected", access.Protected).Msg("runner created")
	return tok, nil
}

// CreateOrgRunner registers an organization-scoped runner (org owners or site admins).
func (f *Forge) CreateOrgRunner(ctx context.Context, actor, org *store.User, name string, labels []string, protected bool) (string, error) {
	if org == nil || !org.IsOrg {
		return "", ErrNotFound
	}
	if !f.CanManageOwnerSecrets(ctx, actor, org) {
		return "", ErrForbidden
	}
	tok, err := f.Store.CreateScopedRunner(ctx, name, store.RunnerScopeOrg, org.ID, 0, labels)
	if err != nil {
		return "", err
	}
	rn, err := f.Store.RunnerByToken(ctx, tok)
	if err != nil {
		return "", err
	}
	if protected {
		if err := f.Store.SetRunnerProtected(ctx, rn.ID, true); err != nil {
			f.Store.DeleteRunner(ctx, rn.ID)
			return "", err
		}
	}
	f.audit(actor).Str("runner", name).Str("scope", store.RunnerScopeOrg).Str("org", org.Name).Strs("labels", labels).Bool("protected", protected).Msg("org runner created")
	return tok, nil
}

// CreateRepoRunner registers a project-scoped runner (repo admins or site admins).
func (f *Forge) CreateRepoRunner(ctx context.Context, actor *store.User, repo *store.Repo, name string, labels []string, protected bool) (string, error) {
	if f.AccessLevel(ctx, actor, repo) < store.AccessAdmin {
		return "", ErrForbidden
	}
	tok, err := f.Store.CreateScopedRunner(ctx, name, store.RunnerScopeRepo, 0, repo.ID, labels)
	if err != nil {
		return "", err
	}
	rn, err := f.Store.RunnerByToken(ctx, tok)
	if err != nil {
		return "", err
	}
	if protected {
		if err := f.Store.SetRunnerProtected(ctx, rn.ID, true); err != nil {
			f.Store.DeleteRunner(ctx, rn.ID)
			return "", err
		}
	}
	f.audit(actor).Str("runner", name).Str("scope", store.RunnerScopeRepo).Str("repo", repo.FullName()).Strs("labels", labels).Bool("protected", protected).Msg("repo runner created")
	return tok, nil
}

// CreateRunnerRegToken issues a short-lived single-use registration token
// scoped to instance, org, or repo for `frg runner register`.
func (f *Forge) CreateRunnerRegToken(ctx context.Context, actor *store.User, scope string, org *store.User, repo *store.Repo, labels []string, protected bool, ttl time.Duration) (string, *store.RunnerRegToken, error) {
	var ownerID, repoID int64
	switch scope {
	case "", store.RunnerScopeInstance:
		scope = store.RunnerScopeInstance
		if err := requireAdmin(actor); err != nil {
			return "", nil, err
		}
	case store.RunnerScopeOrg:
		if org == nil || !org.IsOrg {
			return "", nil, ErrNotFound
		}
		if !f.CanManageOwnerSecrets(ctx, actor, org) {
			return "", nil, ErrForbidden
		}
		ownerID = org.ID
	case store.RunnerScopeRepo:
		if repo == nil {
			return "", nil, ErrNotFound
		}
		if f.AccessLevel(ctx, actor, repo) < store.AccessAdmin {
			return "", nil, ErrForbidden
		}
		repoID = repo.ID
	default:
		return "", nil, fmt.Errorf("invalid runner scope %q", scope)
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	if ttl > 24*time.Hour {
		ttl = 24 * time.Hour
	}
	tok, rt, err := f.Store.CreateRunnerRegToken(ctx, scope, ownerID, repoID, labels, protected, ttl)
	if err != nil {
		return "", nil, err
	}
	f.AuditEvent(ctx, actor, "runner.reg_token.create", scope, "ok", "", fmt.Sprintf("owner_id=%d repo_id=%d protected=%v", ownerID, repoID, protected))
	return tok, rt, nil
}

// RegisterRunner exchanges a short-lived registration token for a dedicated
// runner bearer credential.
func (f *Forge) RegisterRunner(ctx context.Context, regToken, name string, labels []string) (*store.Runner, string, error) {
	rn, tok, err := f.Store.ConsumeRunnerRegToken(ctx, regToken, name, labels)
	if err != nil {
		return nil, "", err
	}
	f.AuditEvent(ctx, nil, "runner.register", rn.Name, "ok", "", "scope="+rn.Scope)
	return rn, tok, nil
}

// changeRunner is what the changes to an existing runner share.
func (f *Forge) changeRunner(ctx context.Context, actor *store.User, id int64, change func(e *zerolog.Event) error) error {
	r, err := f.Store.RunnerByID(ctx, id)
	if err != nil {
		return err
	}
	if !f.CanManageRunner(ctx, actor, r) {
		return ErrForbidden
	}
	e := f.audit(actor).Str("runner", r.Name)
	if err := change(e); err != nil {
		e.Discard()
		return err
	}
	e.Msg("runner changed")
	if f.Store != nil {
		by := "system"
		var actorID int64
		if actor != nil {
			by = actor.Name
			actorID = actor.ID
		}
		_ = f.Store.RecordAuditLog(context.WithoutCancel(ctx), store.AuditEntry{
			ActorID: actorID, Actor: by, Action: "runner.change", Target: r.Name, Outcome: "ok",
		})
	}
	f.CI.Runners.Changed(id) // it may take other jobs now, or none
	return nil
}

// SetRunnerLabels replaces the labels given to a runner on the server.
func (f *Forge) SetRunnerLabels(ctx context.Context, actor *store.User, id int64, labels []string) error {
	return f.changeRunner(ctx, actor, id, func(e *zerolog.Event) error {
		e.Strs("labels", labels)
		return f.Store.SetRunnerLabels(ctx, id, labels)
	})
}

// SetRunnerEnabled decides whether a runner gets jobs.
func (f *Forge) SetRunnerEnabled(ctx context.Context, actor *store.User, id int64, on bool) error {
	return f.changeRunner(ctx, actor, id, func(e *zerolog.Event) error {
		e.Bool("enabled", on)
		return f.Store.SetRunnerEnabled(ctx, id, on)
	})
}

// SetRunnerDraining puts a runner into or out of drain mode. A draining runner
// stops claiming new jobs while letting currently running jobs finish.
func (f *Forge) SetRunnerDraining(ctx context.Context, actor *store.User, id int64, draining bool) error {
	return f.changeRunner(ctx, actor, id, func(e *zerolog.Event) error {
		e.Bool("draining", draining)
		return f.Store.SetRunnerDraining(ctx, id, draining)
	})
}

// RotateRunnerToken replaces a runner's authentication token and immediately
// revokes the old credential.
func (f *Forge) RotateRunnerToken(ctx context.Context, actor *store.User, id int64) (string, error) {
	var tok string
	err := f.changeRunner(ctx, actor, id, func(e *zerolog.Event) error {
		var rerr error
		tok, rerr = f.Store.RotateRunnerToken(ctx, id)
		e.Bool("token_rotated", true)
		return rerr
	})
	return tok, err
}

// DeleteRunner removes a runner; its token stops working.
func (f *Forge) DeleteRunner(ctx context.Context, actor *store.User, id int64) error {
	return f.changeRunner(ctx, actor, id, func(e *zerolog.Event) error {
		e.Bool("deleted", true)
		return f.Store.DeleteRunner(ctx, id)
	})
}

// OrgRunners lists organization-scoped runners for org.
func (f *Forge) OrgRunners(ctx context.Context, actor, org *store.User) ([]*store.Runner, error) {
	if org == nil || !org.IsOrg {
		return nil, ErrNotFound
	}
	if !f.CanViewOrg(ctx, actor, org) {
		return nil, ErrForbidden
	}
	return f.Store.RunnersByOwner(ctx, org.ID)
}

// RepoRunners lists project-scoped runners for repo.
func (f *Forge) RepoRunners(ctx context.Context, actor *store.User, repo *store.Repo) ([]*store.Runner, error) {
	if f.AccessLevel(ctx, actor, repo) < store.AccessRead {
		return nil, ErrForbidden
	}
	return f.Store.RunnersByRepo(ctx, repo.ID)
}
