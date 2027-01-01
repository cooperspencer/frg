package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

// ---------------------------------------------------------------- files in issues and comments

// uploads tells the editor whether it can take files, and how large.
type uploads struct {
	On    bool
	Max   int64 // bytes, 0 = no limit
	Limit string
}

func (u *UI) uploads() uploads {
	c := u.F.Cfg.Attachments
	up := uploads{On: c.Enabled, Max: u.F.MaxAttachmentBytes()}
	if up.Max > 0 {
		up.Limit = fmt.Sprintf("up to %d MB", c.MaxFileMB)
	}
	return up
}

// takesFiles reports whether a request is for an upload, or for a form with an
// editor that files can be added to without a script.
func takesFiles(r *http.Request) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		return false
	}
	seg := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 4)
	return len(seg) > 2 && seg[0] != "-" && (seg[2] == "issues" || seg[2] == "pulls" || seg[2] == "attachments")
}

// formLimit is how large such a request may be: one file, and the rest of it.
func (u *UI) formLimit() int64 {
	if n := u.F.MaxAttachmentBytes(); n > 0 {
		return n + 4<<20
	}
	return 1 << 62
}

// addFiles stores the files of a form sent without a script, and adds them to
// the end of its text.
func (u *UI) addFiles(r *http.Request, rp *store.Repo, text string) (string, error) {
	if r.MultipartForm == nil {
		return text, nil
	}
	for _, h := range r.MultipartForm.File["files"] {
		f, err := h.Open()
		if err != nil {
			return text, err
		}
		a, err := u.F.AddAttachment(r.Context(), viewer(r), rp, h.Filename, f)
		f.Close()
		if err != nil {
			return text, fmt.Errorf("%s: %w", h.Filename, err)
		}
		text = strings.TrimSpace(text + "\n\n" + forge.AttachmentMarkdown(a))
	}
	return text, nil
}

// upload takes a file from the editor's script, which puts the answer's
// Markdown into the text.
func (u *UI) upload(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "issues", "")
	if err != nil {
		return err
	}
	parts, err := r.MultipartReader()
	if err != nil {
		return err
	}
	part, err := parts.NextPart()
	if errors.Is(err, io.EOF) || err == nil && part.FormName() != "file" {
		return errors.New("choose a file first")
	} else if err != nil {
		return err
	}
	a, err := u.F.AddAttachment(r.Context(), viewer(r), p.Repo.Repo, part.FileName(), part)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	return json.NewEncoder(w).Encode(map[string]string{"markdown": forge.AttachmentMarkdown(a)})
}

func (u *UI) attachment(w http.ResponseWriter, r *http.Request) error {
	a, rc, err := u.F.OpenAttachment(r.Context(), viewer(r), nil, r.PathValue("uid"))
	if err != nil {
		return err
	}
	defer rc.Close()
	ServeAttachment(w, r, a, rc)
	return nil
}

// ServeAttachment sends a file. Anybody may have uploaded it, so only pictures
// are shown, and nothing in it can run.
func ServeAttachment(w http.ResponseWriter, r *http.Request, a *store.Attachment, rc io.ReadCloser) {
	h := w.Header()
	h.Set("Content-Type", a.Type)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	show := "attachment"
	if forge.IsPicture(a) {
		show = "inline"
	}
	if d := mime.FormatMediaType(show, map[string]string{"filename": a.Name}); d != "" {
		show = d
	}
	h.Set("Content-Disposition", show)
	h.Set("Cache-Control", "private, max-age=3600") // not for good: access to the repository can end
	h.Set("ETag", `"`+a.SHA256+`"`)
	storage.Serve(w, r, rc, "", a.CreatedAt, a.Size)
}
