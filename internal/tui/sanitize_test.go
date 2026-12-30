package tui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
)

func TestSanitizeText(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain utf8 with middle dot", "hello · world © ✓\n\tline2", "hello · world © ✓\n\tline2"},
		{"sgr stripped", "\x1b[31mred\x1b[0m plain", "red plain"},
		{"osc52 bel", "a\x1b]52;c;cHduZWQ=\x07b", "ab"},
		{"osc52 st", "a\x1b]52;c;cHduZWQ=\x1b\\b", "ab"},
		{"osc8 hyperlink", "\x1b]8;;https://evil.example\x07click\x1b]8;;\x07", "click"},
		{"osc0 title", "\x1b]0;fake title\x07ok", "ok"},
		{"csi cursor/clear/query", "\x1b[2J\x1b[H\x1b[6n\x1b[>c\x1b[?1049hhi", "hi"},
		{"dcs and apc", "x\x1bP+q544e\x1b\\y\x1b_Ga=T;data\x1b\\z", "xyz"},
		{"esc ris and charset", "\x1bc\x1b(0\x1b7hello\x1b8", "hello"},
		{"utf8 c1 csi and osc", "a\xc2\x9b2Jb\xc2\x9d52;c;YQ==\xc2\x9cc\xc2\x85d", "abcd"},
		{"c0 controls and del", "a\x00\x07\x08\r\x0b\x0c\x7fb", "ab"},
		{"unterminated osc stops at newline", "bad\x1b]0;unterminated\nsafe", "bad\nsafe"},
	}
	for _, tc := range cases {
		if got := SanitizeText(tc.in); got != tc.want {
			t.Errorf("%s: SanitizeText(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestSanitizeSGR(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"keeps basic and truecolor sgr", "\x1b[1;31merr\x1b[0m \x1b[38;2;10;20;30mhi\x1b[m \x1b[4:3mu\x1b[0m", "\x1b[1;31merr\x1b[0m \x1b[38;2;10;20;30mhi\x1b[m \x1b[4:3mu\x1b[0m"},
		{"strips osc and non-sgr csi", "\x1b[32mok\x1b[0m\x1b]52;c;YQ==\x07\x1b[2J\x1b[6n!", "\x1b[32mok\x1b[0m!"},
		{"strips c1 csi even ending in m", "a\xc2\x9b31mred", "ared"},
		{"strips csi with intermediate before m", "a\x1b[1 mred", "ared"},
		{"strips overly long sgr", "a\x1b[" + strings.Repeat("0;", 40) + "0mb", "ab"},
		{"strips dcs/apc/esc", "\x1bc\x1bPfoo\x1b\\\x1b_bar\x1b\\ok", "ok"},
	}
	for _, tc := range cases {
		if got := SanitizeSGR(tc.in); got != tc.want {
			t.Errorf("%s: SanitizeSGR(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}

	// Verify streaming byte-by-byte produces the exact same output across chunks.
	in := "\x1b[32mok\x1b[0m · \x1b]52;c;cHduZWQ=\x07\x1b]8;;https://evil\x1b\\link\x1b]8;;\x1b\\\x1b[2J\xc2\x9bHdone"
	var buf bytes.Buffer
	sw := NewSGRSanitizer(&buf)
	for i := 0; i < len(in); i++ {
		if _, err := sw.Write([]byte{in[i]}); err != nil {
			t.Fatal(err)
		}
	}
	want := "\x1b[32mok\x1b[0m · linkdone"
	if buf.String() != want {
		t.Errorf("streaming Sanitizer = %q, want %q", buf.String(), want)
	}
}

func TestTUIRenderersStripDangerousEscapes(t *testing.T) {
	t.Parallel()

	st := NewStyles(colorprofile.TrueColor, true)

	// CI log: keeps SGR color, strips OSC 52 and CSI clear screen.
	logOut := renderTerminal("step\r\x1b[32mPASS\x1b[0m\x1b]52;c;cHduZWQ=\x07\x1b[2J", 80, nil)
	if !strings.Contains(logOut, "\x1b[32mPASS\x1b[0m") {
		t.Errorf("renderTerminal lost SGR color: %q", logOut)
	}
	if strings.Contains(logOut, "52;c") || strings.Contains(logOut, "\x1b[2J") || strings.Contains(logOut, "\x1b]") {
		t.Errorf("renderTerminal leaked escape sequence: %q", logOut)
	}

	// Untrusted diff / code / markdown must strip OSC, CSI, and untrusted SGR.
	payload := "\x1b]52;c;cHduZWQ=\x07\x1b[2J\x1b[8mhidden\x1b[0m"
	for name, out := range map[string]string{
		"Highlight":     st.Highlight("a.txt", payload),
		"HighlightDiff": st.HighlightDiff("a.txt", "+ "+payload),
		"colorDiff":     st.colorDiff("+ "+payload, 80),
		"Markdown":      st.Markdown("# "+payload+"\n\n"+payload, 80),
	} {
		if strings.Contains(out, "\x1b]") || strings.Contains(out, "52;c") || strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\x1b[8m") {
			t.Errorf("%s leaked escape sequence: %q", name, out)
		}
		if !strings.Contains(out, "hidden") {
			t.Errorf("%s dropped plain text: %q", name, out)
		}
	}
}
