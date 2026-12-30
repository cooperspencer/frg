package e2e

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/sshd"
)

// TestThemeCommand: ssh host theme lists the themes with yours marked, and
// ssh host theme NAME picks one (unknown names are refused).
func TestThemeCommand(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	run := func(args ...string) (string, int) {
		var out, errb bytes.Buffer
		c := &sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &out, Err: &errb, Ctx: ctx}
		code := c.Run(args)
		return out.String() + errb.String(), code
	}
	out, code := run("theme")
	if code != 0 || !strings.Contains(out, "* default") || !strings.Contains(out, "catppuccin-mocha") ||
		!strings.Contains(out, "monokai-pro-octagon") || !strings.Contains(out, "rose-pine-moon") || !strings.Contains(out, "rose-pine-dawn") {
		t.Fatalf("list (%d):\n%s", code, out)
	}
	if out, code := run("theme", "Nord"); code != 0 || !strings.Contains(out, "theme: nord") {
		t.Fatalf("pick (%d): %s", code, out)
	}
	if got := e.f.Store.UserTheme(ctx, e.admin.ID); got != "nord" {
		t.Fatalf("saved %q", got)
	}
	if out, _ := run("theme"); !strings.Contains(out, "* nord") {
		t.Errorf("list should mark nord:\n%s", out)
	}
	if out, code := run("theme", "solarised"); code == 0 || !strings.Contains(out, "unknown theme") {
		t.Errorf("unknown theme accepted (%d): %s", code, out)
	}
	anon := &sshd.CLI{F: e.f, In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}, Ctx: ctx}
	if anon.Run([]string{"theme", "nord"}) == 0 {
		t.Error("anonymous users have no account to save a theme to")
	}
}
