package runner

import (
	"fmt"
	"io"
	"os"
)

// What a job leaves behind or prints is read by the runner itself, which has
// other jobs too: it must neither wait nor run out of memory because of it.

// openRegular opens a file of the workspace for reading. Containers can still
// run while their files are collected, so whatever was a file a moment ago may
// be a FIFO by now, and opening one would wait for a writer forever.
func openRegular(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", rel)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

// maxTail is how much of the output of probes and services is kept.
const maxTail = 8 << 10

// tail keeps the end of what is written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > maxTail {
		p = p[len(p)-maxTail:]
	}
	if len(t.b)+len(p) > 2*maxTail { // move rarely
		t.b = append(t.b[:0], t.b[max(0, len(t.b)-maxTail):]...)
	}
	t.b = append(t.b, p...)
	return n, nil
}

func (t *tail) String() string { return string(t.b[max(0, len(t.b)-maxTail):]) }

// spool holds what a container sends in a temporary file, up to max bytes.
type spool struct {
	f    *os.File
	left int64
	full func() // called when there is more
}

func newSpool(max int64, full func()) (*spool, error) {
	f, err := os.CreateTemp("", "frg-sync-*")
	if err != nil {
		return nil, err
	}
	return &spool{f: f, left: max, full: full}, nil
}

func (s *spool) Write(p []byte) (int, error) {
	if int64(len(p)) > s.left {
		s.left = -1 // it stays incomplete, whatever still arrives
		s.full()
		return 0, fmt.Errorf("the workspace is too large to copy")
	}
	n, err := s.f.Write(p)
	s.left -= int64(n)
	if err != nil {
		s.left = -1
		s.full()
	}
	return n, err
}

// reader returns everything that was written, or false if some is missing.
func (s *spool) reader() (io.Reader, bool) {
	if s.left < 0 {
		return nil, false
	}
	_, err := s.f.Seek(0, io.SeekStart)
	return s.f, err == nil
}

func (s *spool) remove() {
	s.f.Close()
	os.Remove(s.f.Name())
}
