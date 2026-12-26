package webui

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
)

// ---------------------------------------------------------------- profile pictures

const picturePath = "/-/picture/"

// pictureFuncs give templates the address of a picture, "" without one.
func (u *UI) pictureFuncs() map[string]any {
	link := func(name, ver string) string {
		if ver == "" {
			return ""
		}
		return picturePath + url.PathEscape(name) + "?v=" + ver
	}
	m := map[string]any{
		"picture": func(name string) string { return link(name, u.F.Store.AvatarVersion(context.Background(), name)) },
		// a commit names its author, but only the address says which account that is
		"authorpicture": func(email string) string { return link(u.F.Store.AvatarByEmail(context.Background(), email)) },
	}
	maps.Copy(m, funcs)
	return m
}

func (u *UI) picture(w http.ResponseWriter, r *http.Request) error {
	a, err := u.F.Store.Avatar(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	h := w.Header()
	h.Set("Content-Type", a.Type)
	if r.URL.Query().Get("v") == a.Version {
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	w.Write(a.Data)
	return nil
}

func (u *UI) savePicture(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	owner, err := u.F.Store.UserByName(ctx, r.PathValue("name"))
	if err != nil {
		return err
	}
	if !u.F.CanManageOwnerSecrets(ctx, me, owner) { // before reading the file
		return forge.ErrForbidden
	}
	var file []byte
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(forge.MaxAvatarUpload + 1<<20); err != nil {
			return err
		}
		defer r.MultipartForm.RemoveAll()
		if f, _, err := r.FormFile("picture"); err == nil {
			file, err = io.ReadAll(f)
			f.Close()
			if err != nil {
				return err
			}
		}
	}
	if r.FormValue("do") == "remove" {
		err = u.F.DeleteAvatar(ctx, me, owner)
	} else {
		err = u.F.SetAvatar(ctx, me, owner, file)
	}
	if err != nil {
		return err
	}
	return saved(w, r, localPath(r.FormValue("next")))
}
