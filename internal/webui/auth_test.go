package webui

import "testing"

func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"/a/b?x=1#y": "/a/b?x=1#y", "/": "/",
		"": "/", "a": "/", "https://evil.example": "/", "//evil.example": "/", "/\\evil.example": "/", "/\t/evil.example": "/", "javascript:alert(1)": "/",
	} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q, want %q", in, got, want)
		}
	}
}
