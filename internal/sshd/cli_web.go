package sshd

import (
	"fmt"

	"github.com/cooperspencer/frg/internal/store"
)

type webLoginCmd struct{}

func (webLoginCmd) Run(c *CLI) error {
	if !c.F.Cfg.Web.Enabled {
		return fmt.Errorf("the web UI is disabled on this server")
	}
	if err := c.needUser(); err != nil {
		return err
	}
	if c.PubKey == nil {
		return fmt.Errorf("sign in with your SSH key: %s web-login", c.F.Cfg.SSHCommand())
	}
	_, k, err := c.F.AuthKey(c.Ctx, c.PubKey)
	if err != nil {
		return err
	}
	code, err := c.F.Store.CreateWebLogin(c.Ctx, k.ID)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s/-/login?code=%s\n", c.F.Cfg.HTTP.PublicURL, code)
	fmt.Fprintf(c.Err, "Open this link to sign in as %s. It works once, for %d minutes. Don't share it.\n", c.User.Name, int(store.WebLoginTTL.Minutes()))
	return nil
}
