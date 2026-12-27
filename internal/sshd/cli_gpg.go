package sshd

import (
	"fmt"
	"io"
	"strings"
)

type gpgCmds struct {
	List gpgListCmd `cmd:"" help:"List your GPG keys."`
	Add  gpgAddCmd  `cmd:"" help:"Add a GPG public key (pass - or pipe from stdin)."`
	Rm   gpgRmCmd   `cmd:"" help:"Remove a GPG key."`
}

type gpgListCmd struct{}

func (gpgListCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	ks, err := c.F.GPGKeys(c.Ctx, c.User.ID)
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "ID\tKEY ID\tEMAILS\tEXPIRES\tADDED")
	for _, k := range ks {
		exp := "never"
		if !k.ExpiresAt.IsZero() {
			exp = ts(k.ExpiresAt)
		}
		emails := strings.Join(k.Emails, ", ")
		if emails == "" {
			emails = "-"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", k.ID, k.KeyID, emails, exp, ts(k.CreatedAt))
	}
	return w.Flush()
}

type gpgAddCmd struct {
	Key string `arg:"" optional:"" default:"-" help:"ASCII-armored GPG public key, or - to read from stdin (default)."`
}

func (x *gpgAddCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	armored, err := c.readGPGArg(x.Key)
	if err != nil {
		return err
	}
	k, err := c.F.AddGPGKey(c.Ctx, c.User, c.User, armored)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "GPG key %s added\n", k.KeyID)
	return nil
}

type gpgRmCmd struct {
	ID string `arg:"" name:"id" help:"See gpg list."`
}

func (x *gpgRmCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	id, err := atoi64(x.ID, "GPG key id")
	if err != nil {
		return err
	}
	return c.F.DeleteGPGKey(c.Ctx, c.User, id)
}

type userAddGPGCmd struct {
	Name string `arg:""`
	Key  string `arg:"" optional:"" default:"-" help:"ASCII-armored GPG public key, or - to read from stdin (default)."`
}

func (x *userAddGPGCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	u, err := c.F.Store.UserByName(c.Ctx, x.Name)
	if err != nil {
		return err
	}
	armored, err := c.readGPGArg(x.Key)
	if err != nil {
		return err
	}
	k, err := c.F.AddGPGKey(c.Ctx, c.User, u, armored)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "GPG key %s added to %s\n", k.KeyID, u.Name)
	return nil
}

func (c *CLI) readGPGArg(arg string) (string, error) {
	if arg != "" && arg != "-" {
		return arg, nil
	}
	if c.In == nil {
		return "", fmt.Errorf("pipe an ASCII-armored GPG public key on stdin, e.g.: gpg --armor --export <id> | %s gpg add", c.Prog)
	}
	data, err := io.ReadAll(io.LimitReader(c.In, 1<<20))
	return string(data), err
}
