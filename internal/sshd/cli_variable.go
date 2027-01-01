package sshd

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type variableCmds struct {
	List variableListCmd `cmd:"" help:"List CI variables (of a repository, or a user's/organization's inherited ones)."`
	Get  variableGetCmd  `cmd:"" help:"Print the value of a variable, as pipelines of the repository see it."`
	Set  variableSetCmd  `cmd:"" help:"Set a variable (the value is read from stdin if omitted)."`
	Rm   variableRmCmd   `cmd:"" help:"Delete a variable."`
}

// variables lists those of "owner/name", which writers may read, or of a bare
// "owner".
func (c *CLI) variables(target string) ([]forge.VariableInfo, error) {
	if strings.Contains(target, "/") {
		r, err := c.repo(target, store.AccessWrite)
		if err != nil {
			return nil, err
		}
		return c.F.RepoVariables(c.Ctx, c.User, r)
	}
	_, o, err := c.secretTarget(target)
	if err != nil {
		return nil, err
	}
	return c.F.OwnerVariables(c.Ctx, c.User, o)
}

type variableListCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
}

func (x *variableListCmd) Run(c *CLI) error {
	vs, err := c.variables(x.Target)
	if err != nil {
		return err
	}
	w := c.table()
	for _, v := range vs {
		from := ""
		if v.Owner != "" {
			from = "\tinherited from " + v.Owner
			if v.Overridden {
				from += " (overridden by repo)"
			}
		}
		fmt.Fprintf(w, "%s\t%s%s\n", v.Name, oneLine(v.Value), from)
	}
	return w.Flush()
}

// oneLine writes out line ends and other control characters, such as \n.
// "variable get" prints a value as it is.
func oneLine(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

type variableGetCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	Name   string `arg:""`
}

func (x *variableGetCmd) Run(c *CLI) error {
	vs, err := c.variables(x.Target)
	if err != nil {
		return err
	}
	for _, v := range vs {
		if !v.Overridden && strings.EqualFold(v.Name, x.Name) {
			fmt.Fprintln(c.Out, v.Value)
			return nil
		}
	}
	return fmt.Errorf("no variable named %q", x.Name)
}

type variableSetCmd struct {
	Target string   `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	Name   string   `arg:""`
	Value  []string `arg:"" optional:"" help:"The value (default: read from stdin)."`
}

func (x *variableSetCmd) Run(c *CLI) error {
	r, o, err := c.secretTarget(x.Target)
	if err != nil {
		return err
	}
	value := strings.Join(x.Value, " ")
	if len(x.Value) == 0 {
		b, err := io.ReadAll(io.LimitReader(c.In, forge.MaxVariableValue+3)) // and a line end
		if err != nil {
			return err
		}
		value = strings.TrimRight(string(b), "\r\n")
	}
	if r != nil {
		err = c.F.SetRepoVariable(c.Ctx, c.User, r, x.Name, value)
	} else {
		err = c.F.SetOwnerVariable(c.Ctx, c.User, o, x.Name, value)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Out, "variable", strings.ToUpper(x.Name), "saved")
	return nil
}

type variableRmCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	Name   string `arg:""`
}

func (x *variableRmCmd) Run(c *CLI) error {
	r, o, err := c.secretTarget(x.Target)
	if err != nil {
		return err
	}
	if r != nil {
		return c.F.DeleteRepoVariable(c.Ctx, c.User, r, x.Name)
	}
	return c.F.DeleteOwnerVariable(c.Ctx, c.User, o, x.Name)
}
