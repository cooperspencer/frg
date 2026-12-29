package tui

import "testing"

func FuzzSanitizeSGR(f *testing.F) {
	f.Add("hello \x1b[31mred\x1b[0m world")
	f.Add("\x1b]52;c;YWJj\x07title\x1b]0;evil\x1b\\")
	f.Add("\x1bP+q544e\x1b\\unterminated\x1bPabc\nnextline")
	f.Add("\xc2\x9b31m\xc2\x9d0;evil\x07")
	f.Fuzz(func(t *testing.T, input string) {
		out := SanitizeSGR(input)
		outText := SanitizeText(input)
		// SanitizeText must never emit raw ESC bytes.
		for i := range len(outText) {
			if outText[i] == 0x1b {
				t.Fatalf("SanitizeText emitted ESC byte in %q", outText)
			}
		}
		_ = out
	})
}
