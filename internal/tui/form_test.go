package tui

import (
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestConfirmName(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]bool{
		"webapp": true, "acme/webapp": true, " webapp ": true,
		"": false, "web": false, "other/webapp": false, "acme": false,
	} {
		if got := confirmName(in, "webapp", "acme/webapp"); got != want {
			t.Errorf("confirmName(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestFormCheckbox(t *testing.T) {
	t.Parallel()

	ctx := &Ctx{St: stylesFor(colorprofile.TrueColor)}
	var got map[string]string
	f := NewForm(ctx, "x", []*Field{{Label: "Name", Value: "a"}, {Label: "LFS", Checkbox: true, Placeholder: "Use LFS"}},
		func(v map[string]string) (tea.Cmd, error) { got = v; return nil, nil })
	f.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !strings.Contains(ansi.Strip(f.View()), "[ ] Use LFS") {
		t.Errorf("unchecked view:\n%s", ansi.Strip(f.View()))
	}
	f.Update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	if !strings.Contains(ansi.Strip(f.View()), "[✓] Use LFS") {
		t.Errorf("checked view:\n%s", ansi.Strip(f.View()))
	}
	f.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // last field: submits
	if got["LFS"] != "true" || got["Name"] != "a" {
		t.Errorf("values: %v", got)
	}
	g := NewForm(ctx, "x", []*Field{{Label: "LFS", Checkbox: true, Value: "true"}}, func(v map[string]string) (tea.Cmd, error) { got = v; return nil, nil })
	g.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	g.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	if got["LFS"] != "false" {
		t.Errorf("pre-checked then toggled: %v", got)
	}
}

func TestFormArrowNavigation(t *testing.T) {
	t.Parallel()

	ctx := &Ctx{St: stylesFor(colorprofile.TrueColor)}
	defer ctx.St.Close()
	f := NewForm(ctx, "Open pull request", []*Field{
		{Label: "From", Options: []string{"feat", "main"}},
		{Label: "Title", Value: "hello"},
		{Label: "Body", Value: "line1\nline2", Multiline: true},
	}, func(map[string]string) (tea.Cmd, error) { return nil, nil })
	f.SetSize(80, 30)
	f.Init()

	// up at first field clamps
	f.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if f.focus != 0 {
		t.Fatalf("up at first field: focus=%d", f.focus)
	}
	// down moves across non-multiline fields
	f.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if f.focus != 1 {
		t.Fatalf("down to second field: focus=%d", f.focus)
	}
	f.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if f.focus != 0 {
		t.Fatalf("up back to first field: focus=%d", f.focus)
	}
	// move down into multiline field; up/down stay inside textarea while tab leaves it
	f.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	f.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if f.focus != 2 {
		t.Fatalf("down into multiline field: focus=%d", f.focus)
	}
	f.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if f.focus != 2 {
		t.Fatalf("up inside multiline field should not leave textarea: focus=%d", f.focus)
	}
	f.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if f.focus != 1 {
		t.Fatalf("shift+tab from multiline field: focus=%d", f.focus)
	}
}

var reverseVideo = regexp.MustCompile(`\x1b\[7[;m]`)

// TestFormCursorVisible: the cursor is drawn with the session's renderer.
// lipgloss's global renderer (what bubbles uses by default) sees no terminal
// on the server, as in this test, and would drop the reverse video.
func TestFormCursorVisible(t *testing.T) {
	t.Parallel()

	ctx := &Ctx{St: stylesFor(colorprofile.TrueColor)}
	for _, fl := range []*Field{{Label: "Name", Value: "ab"}, {Label: "Body", Value: "ab", Multiline: true}} {
		f := NewForm(ctx, "x", []*Field{fl}, func(map[string]string) (tea.Cmd, error) { return nil, nil })
		f.SetSize(80, 30)
		f.Init()
		if v := f.View(); !reverseVideo.MatchString(v) {
			t.Errorf("%s: no cursor (reverse video) in\n%q", fl.Label, v)
		}
	}
}
