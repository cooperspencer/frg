package webui

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func (u *UI) archive(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "code", "")
	if err != nil {
		return err
	}
	ref, format, ok := forge.CutArchiveFormat(r.PathValue("rest"))
	if !ok {
		return store.ErrNotFound
	}
	return SendArchive(w, r, u.F, p.Me, p.Repo.Repo, ref, format)
}

type sentWriter struct {
	w    io.Writer
	head bool // only the headers are wanted
	sent bool
}

func (s *sentWriter) Write(p []byte) (int, error) {
	s.sent = true
	if s.head {
		return 0, io.ErrClosedPipe // ends git
	}
	return s.w.Write(p)
}

// SendArchive answers with the files of a repository, or returns an error if
// nothing was sent yet.
func SendArchive(w http.ResponseWriter, r *http.Request, f *forge.Forge, me *store.User, rp *store.Repo, ref, format string) error {
	if n := f.Cfg.Git.TimeoutSeconds; n > 0 { // a client that stops reading doesn't hold a slot forever
		rc := http.NewResponseController(w)
		_ = rc.SetWriteDeadline(time.Now().Add(time.Duration(n+5) * time.Second))
		defer rc.SetWriteDeadline(time.Time{})
	}
	out := &sentWriter{w: w, head: r.Method == http.MethodHead}
	h := w.Header()
	err := f.SourceArchive(r.Context(), me, rp, ref, format, func(name string) io.Writer {
		h.Set("Content-Type", map[string]string{"zip": "application/zip", "tar.gz": "application/gzip"}[format])
		h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
		h.Set("X-Content-Type-Options", "nosniff")
		return out
	})
	if err == nil || out.head && out.sent {
		return nil
	}
	if out.sent {
		panic(http.ErrAbortHandler) // a proper end would look like all of it
	}
	h.Del("Content-Type")
	h.Del("Content-Disposition")
	return err
}
