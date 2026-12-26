package sshd

import (
	"fmt"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type mfaCmds struct {
	Status mfaStatusCmd `cmd:"" help:"Show the passkeys and codes that protect signing in to the web UI."`
	Reset  mfaResetCmd  `cmd:"" help:"Remove them all, after losing a device, and sign out every browser."`
}

type mfaStatusCmd struct {
	User string `arg:"" optional:"" help:"Someone else (admins only)."`
}

type mfaResetCmd struct {
	User string `arg:"" optional:"" help:"Someone else (admins only)."`
}

// mfaUser is who a command is about: the caller, or for admins anyone.
func (c *CLI) mfaUser(name string) (*store.User, error) {
	if err := c.needUser(); err != nil {
		return nil, err
	}
	if name == "" {
		if c.PubKey == nil { // frg admin acts as some admin: don't guess whom it is about
			return nil, fmt.Errorf("say whose: a user name")
		}
		return c.User, nil
	}
	if name != c.User.Name && !c.User.SiteAdmin() {
		return nil, forge.ErrForbidden
	}
	u, err := c.F.Store.UserByName(c.Ctx, name)
	if err != nil {
		return nil, fmt.Errorf("user %s: %w", name, err)
	}
	if u.IsOrg {
		return nil, fmt.Errorf("%s is an organization", u.Name)
	}
	return u, nil
}

func (x mfaStatusCmd) Run(c *CLI) error {
	u, err := c.mfaUser(x.User)
	if err != nil {
		return err
	}
	m, err := c.F.MFA(c.Ctx, u.ID)
	if err != nil {
		return err
	}
	if !m.On() {
		fmt.Fprintf(c.Out, "%s has no second factor\n", u.Name)
		return nil
	}
	for _, p := range m.Passkeys {
		used := "never used"
		if p.LastUsed.Unix() > 0 {
			used = "used " + p.LastUsed.Format("2006-01-02")
		}
		fmt.Fprintf(c.Out, "passkey         %s (added %s, %s)\n", p.Name, p.CreatedAt.Format("2006-01-02"), used)
	}
	if m.App {
		fmt.Fprintln(c.Out, "app codes       on")
	}
	fmt.Fprintf(c.Out, "recovery codes  %d left\n", m.Recovery)
	return nil
}

func (x mfaResetCmd) Run(c *CLI) error {
	u, err := c.mfaUser(x.User)
	if err != nil {
		return err
	}
	m, err := c.F.MFA(c.Ctx, u.ID)
	if err != nil {
		return err
	}
	if !m.On() {
		fmt.Fprintf(c.Out, "%s has no second factor\n", u.Name)
		return nil
	}
	if err := c.F.ResetMFA(c.Ctx, c.User, u); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "removed the second factor of %s and signed out their browsers\n", u.Name)
	return nil
}
