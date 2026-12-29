package ci

import (
	"bytes"
	"testing"
)

func FuzzParsePipeline(f *testing.F) {
	f.Add([]byte("on:\n  push:\n    branches: [main]\njobs:\n  build:\n    image: alpine\n    steps:\n      - run: echo ok\n"))
	f.Add([]byte("x-a: &a\n  k: v\njobs:\n  b:\n    <<: *a\n    steps:\n      - run: true\n"))
	f.Add([]byte("jobs:\n  a:\n    matrix:\n      go: [\"1.25\", \"1.26\"]\n    steps:\n      - run: echo ${{ matrix.go }}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		_, _ = Parse(data)
	})
}

func FuzzGlobMatch(f *testing.F) {
	f.Add("**/*.go", "internal/ci/spec.go")
	f.Add("src/**/test/*.txt", "src/a/b/c/test/foo.txt")
	f.Add("[a-z]*", "hello")
	f.Fuzz(func(t *testing.T, pattern, name string) {
		_ = globMatch(pattern, name)
		_ = MatchGlob(pattern, name)
	})
}

func FuzzDebugProtoFrame(f *testing.F) {
	var buf bytes.Buffer
	_ = WriteDebugFrame(&buf, DebugFrameData, []byte("ls -la\n"))
	f.Add(buf.Bytes())
	f.Add([]byte{DebugFrameResize, 0, 0, 0, 4, 0, 80, 0, 24})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = ReadDebugFrame(bytes.NewReader(data))
	})
}
