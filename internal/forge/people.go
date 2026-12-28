package forge

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// Accounts, site admins and runners. Interfaces only call these methods, never
// the store, so that the same checks apply everywhere (people_test.go sees to
// it). Changes to who may do what are logged with who made them; those to a
// single repository show up in its activity instead.

// audit starts the log entry for a change made by actor.
func (f *Forge) audit(actor *store.User) *zerolog.Event {
	by := "system"
	if actor != nil {
		by = actor.Name
	}
	return f.Log.Info().Str("by", by)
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

// CreateRunner registers a runner and returns its token (site admins). The
// runner can't connect before it has its access.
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
	f.audit(actor).Str("runner", name).Strs("labels", labels).Strs("repos", access.Repos).Bool("protected", access.Protected).Msg("runner created")
	return tok, nil
}

// changeRunner is what the changes to an existing runner share.
func (f *Forge) changeRunner(ctx context.Context, actor *store.User, id int64, change func(e *zerolog.Event) error) error {
	if err := requireAdmin(actor); err != nil {
		return err
	}
	r, err := f.Store.RunnerByID(ctx, id)
	if err != nil {
		return err
	}
	e := f.audit(actor).Str("runner", r.Name)
	if err := change(e); err != nil {
		e.Discard()
		return err
	}
	e.Msg("runner changed")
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

// DeleteRunner removes a runner; its token stops working.
func (f *Forge) DeleteRunner(ctx context.Context, actor *store.User, id int64) error {
	return f.changeRunner(ctx, actor, id, func(e *zerolog.Event) error {
		e.Bool("deleted", true)
		return f.Store.DeleteRunner(ctx, id)
	})
}
