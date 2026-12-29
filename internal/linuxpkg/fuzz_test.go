package linuxpkg

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzParseDebControl(f *testing.F) {
	f.Add([]byte("Package: hello\nVersion: 1.0-1\nArchitecture: amd64\nDescription: hi\n continuation\n"))
	f.Add([]byte("Package: a\nPackage: b\nVersion: 1.0\nArchitecture: all\n"))
	f.Add([]byte("Filename: evil\nPackage: ok\nVersion: 1:2.3-4~bpo1\nArchitecture: arm64\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		_, _ = parseDebControl(data)
	})
}

func FuzzParseAPK(f *testing.F) {
	f.Add([]byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00})
	f.Add([]byte("not an apk"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		p := filepath.Join(t.TempDir(), "fuzz.apk")
		if err := os.WriteFile(p, data, 0o600); err != nil {
			return
		}
		_, _ = ParseAPK(p)
	})
}
