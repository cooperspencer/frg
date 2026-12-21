package sshd

import (
	"testing"

	"github.com/charmbracelet/colorprofile"
)

func TestEnvColorProfile(t *testing.T) {
	cases := []struct {
		name string
		term string
		env  sshEnviron
		want colorprofile.Profile
	}{
		{"empty term", "", nil, colorprofile.Ascii},
		{"dumb term", "dumb", sshEnviron{"TERM=dumb"}, colorprofile.Ascii},
		{"xterm-256color default", "xterm-256color", sshEnviron{"TERM=xterm-256color"}, colorprofile.ANSI256},
		{"xterm-256color truecolor", "xterm-256color", sshEnviron{"TERM=xterm-256color", "COLORTERM=truecolor"}, colorprofile.TrueColor},
		{"tmux-256color default", "tmux-256color", sshEnviron{"TERM=tmux-256color"}, colorprofile.ANSI256},
		{"tmux-256color truecolor", "tmux-256color", sshEnviron{"TERM=tmux-256color", "COLORTERM=truecolor"}, colorprofile.TrueColor},
		{"screen-256color stays 256", "screen-256color", sshEnviron{"TERM=screen-256color", "COLORTERM=truecolor"}, colorprofile.ANSI256},
		{"ghostty truecolor", "xterm-ghostty", sshEnviron{"TERM=xterm-ghostty"}, colorprofile.TrueColor},
		{"no_color disables truecolor", "tmux-256color", sshEnviron{"TERM=tmux-256color", "COLORTERM=truecolor", "NO_COLOR=1"}, colorprofile.ASCII},
	}
	for _, tc := range cases {
		if got := envColorProfile(tc.term, tc.env); got != tc.want {
			t.Errorf("%s: envColorProfile(%q, %v) = %v, want %v", tc.name, tc.term, tc.env, got, tc.want)
		}
	}
}

func TestShortHelpers(t *testing.T) {
	if got := short("", 8); got != "" {
		t.Errorf("short empty = %q", got)
	}
	if got := short("abc", 8); got != "abc" {
		t.Errorf("short(<n) = %q", got)
	}
	if got := short("0123456789abcdef", 8); got != "01234567" {
		t.Errorf("short(>n) = %q", got)
	}
	if got := shortDigest(""); got != "" {
		t.Errorf("shortDigest empty = %q", got)
	}
	if got := shortDigest("sha256:abc"); got != "abc" {
		t.Errorf("shortDigest short = %q", got)
	}
	if got := shortDigest("sha256:0123456789abcdef0123"); got != "0123456789ab" {
		t.Errorf("shortDigest full = %q", got)
	}
	if got := shortDigest("short"); got != "short" {
		t.Errorf("shortDigest without prefix = %q", got)
	}
}

func TestEnvDarkBackground(t *testing.T) {
	cases := []struct {
		name string
		env  sshEnviron
		want bool
	}{
		{"default", nil, true},
		{"frg light", sshEnviron{"FRG_THEME=light"}, false},
		{"legacy light", sshEnviron{"FORGE_THEME=light"}, false},
		{"both light", sshEnviron{"FRG_THEME=light", "FORGE_THEME=light"}, false},
		{"frg light beats legacy dark", sshEnviron{"FORGE_THEME=dark", "FRG_THEME=light"}, false},
		{"frg dark beats legacy light", sshEnviron{"FORGE_THEME=light", "FRG_THEME=dark"}, true},
		{"frg dark beats colorfgbg", sshEnviron{"COLORFGBG=0;15", "FRG_THEME=dark"}, true},
		{"colorfgbg light", sshEnviron{"COLORFGBG=0;15"}, false},
	}
	for _, tc := range cases {
		if got := envDarkBackground(tc.env); got != tc.want {
			t.Errorf("%s: envDarkBackground(%v) = %v, want %v", tc.name, tc.env, got, tc.want)
		}
	}
}
