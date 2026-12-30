package web

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/linuxpkg"
	"github.com/cooperspencer/frg/internal/store"
)

// Linux package repositories served under /api/packages/{owner}/:
//
// Debian / APT:
//   GET    /api/packages/{owner}/debian/repository.key
//   GET    /api/packages/{owner}/debian/dists/{dist}/InRelease
//   GET    /api/packages/{owner}/debian/dists/{dist}/Release
//   GET    /api/packages/{owner}/debian/dists/{dist}/Release.gpg
//   GET    /api/packages/{owner}/debian/dists/{dist}/{comp}/binary-{arch}/Packages[.gz]
//   GET    /api/packages/{owner}/debian/pool/{dist}/{comp}/{name}/{file}
//   PUT    /api/packages/{owner}/debian/pool/{dist}/{comp}/upload (or /{file})
//   DELETE /api/packages/{owner}/debian/pool/{dist}/{comp}/{name}/{file}
//
// RPM / YUM / DNF (optional {group}, e.g. el9 or centos/el9):
//   GET    /api/packages/{owner}/rpm/repository.key
//   GET    /api/packages/{owner}/rpm.repo
//   GET    /api/packages/{owner}/rpm/{group}.repo
//   GET    /api/packages/{owner}/rpm/[{group}/]repodata/repomd.xml[.asc]
//   GET    /api/packages/{owner}/rpm/[{group}/]repodata/{file}
//   GET    /api/packages/{owner}/rpm/[{group}/]packages/{arch}/{file}
//   PUT    /api/packages/{owner}/rpm[/upload | /{group}[/upload | /{file}]]
//   DELETE /api/packages/{owner}/rpm/[{group}/]packages/{arch}/{file}
//
// Alpine / APK:
//   GET    /api/packages/{owner}/alpine/key
//   GET    /api/packages/{owner}/alpine/{branch}/{repo}/{arch}/APKINDEX.tar.gz
//   GET    /api/packages/{owner}/alpine/{branch}/{repo}/{arch}/{file}
//   PUT    /api/packages/{owner}/alpine/{branch}/{repo}[/{file}]
//   DELETE /api/packages/{owner}/alpine/{branch}/{repo}/{arch}/{file}

func (s *Server) linuxPackageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/packages/{owner}/debian/", s.debianDispatch)
	mux.HandleFunc("GET /api/packages/{owner}/rpm.repo", s.rpmRootRepoFile)
	mux.HandleFunc("/api/packages/{owner}/rpm", s.rpmDispatch)
	mux.HandleFunc("/api/packages/{owner}/rpm/", s.rpmDispatch)
	mux.HandleFunc("/api/packages/{owner}/alpine/", s.alpineDispatch)
}

func writeAuthChallenge(w http.ResponseWriter, err error) {
	w.Header().Set("WWW-Authenticate", `Basic realm="frg"`)
	if err == nil {
		err = errUnauthorized
	} else if !errors.Is(err, errUnauthorized) {
		err = fmt.Errorf("%w: %v", errUnauthorized, err)
	}
	writeErr(w, err)
}

func writeUploadErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrExists):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, forge.ErrPackageTooLarge), errors.Is(err, forge.ErrPackageQuotaExceeded):
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
	default:
		writeErr(w, err)
	}
}

func writeBytes(w http.ResponseWriter, r *http.Request, contentType string, data []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(data)
	}
}

func (s *Server) linuxOwner(w http.ResponseWriter, r *http.Request) (forge.PkgActor, *store.User, bool) {
	a, err := s.pkgActor(r)
	if err != nil {
		writeAuthChallenge(w, err)
		return forge.PkgActor{}, nil, false
	}
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead
	if anonymous(a) && (!isRead || !s.F.Cfg.AnonymousRead) {
		writeAuthChallenge(w, nil)
		return forge.PkgActor{}, nil, false
	}
	owner, err := s.F.Store.UserByName(r.Context(), r.PathValue("owner"))
	if err != nil {
		writeErr(w, store.ErrNotFound)
		return forge.PkgActor{}, nil, false
	}
	// Reject unauthorized write/upload requests BEFORE staging potentially large
	// uploads to disk or parsing untrusted archive headers.
	if !isRead && !s.F.CanStagePackageUpload(r.Context(), a, owner) {
		writeErr(w, forge.ErrForbidden)
		return forge.PkgActor{}, nil, false
	}
	return a, owner, true
}

func (s *Server) serveSigningKey(w http.ResponseWriter, r *http.Request, a forge.PkgActor, owner *store.User, kind string) {
	// Never trigger expensive RSA-3072 / OpenPGP key generation on unauthenticated
	// or unauthorized GET requests; only owner/org-admin/site-admin may lazily create.
	var (
		k   *store.PkgSigningKey
		err error
	)
	if a.User != nil && s.F.CanManageOwnerSecrets(r.Context(), a.User, owner) {
		k, err = s.F.SigningPublicKey(r.Context(), owner, kind)
	} else {
		k, err = s.F.ExistingSigningPublicKey(r.Context(), owner, kind)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if kind == store.SigningKeyRSA {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", s.F.AlpineKeyName(owner.Name)))
		writeBytes(w, r, "application/x-pem-file", []byte(k.PublicKey))
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", strings.ToLower(owner.Name)+".asc"))
	writeBytes(w, r, "application/pgp-keys", []byte(k.PublicKey))
}

func (s *Server) serveLinuxFile(w http.ResponseWriter, r *http.Request, a forge.PkgActor, owner *store.User, fl *store.LinuxPkgFile, contentType string) {
	if s.F.PackageAccess(r.Context(), a, owner, fl.Type, fl.PackageName) < store.AccessRead {
		if anonymous(a) {
			writeAuthChallenge(w, nil)
		} else {
			writeErr(w, store.ErrNotFound)
		}
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fl.Filename))
	w.Header().Set("X-Checksum-Sha256", strings.TrimPrefix(fl.Digest, "sha256:"))
	s.serveBlob(w, r, fl.Digest, contentType)
}

func (s *Server) handleMetaErr(w http.ResponseWriter, a forge.PkgActor, hasHidden bool, err error) {
	if errors.Is(err, forge.ErrNotFound) && anonymous(a) && hasHidden {
		writeAuthChallenge(w, nil)
		return
	}
	writeErr(w, err)
}

// ---------------------------------------------------------------- Debian / APT

func (s *Server) debianDispatch(w http.ResponseWriter, r *http.Request) {
	a, owner, ok := s.linuxOwner(w, r)
	if !ok {
		return
	}
	prefix := "/api/packages/" + r.PathValue("owner") + "/debian/"
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead

	// GET .../debian/repository.key
	if rest == "repository.key" {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.serveSigningKey(w, r, a, owner, store.SigningKeyPGP)
		return
	}

	parts := strings.Split(strings.Trim(rest, "/"), "/")

	// dists/{dist}/Release | InRelease | Release.gpg
	// dists/{dist}/{comp}/binary-{arch}/Packages | Packages.gz
	if len(parts) >= 3 && parts[0] == "dists" {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		dist := parts[1]
		if !linuxpkg.ValidDebDistOrComp(dist) {
			writeErr(w, store.ErrNotFound)
			return
		}
		needSign := len(parts) == 3 && (parts[2] == "InRelease" || parts[2] == "Release.gpg")
		data, hasHidden, err := s.F.DebianDistMetadata(r.Context(), a, owner, dist, needSign)
		if err != nil {
			s.handleMetaErr(w, a, hasHidden, err)
			return
		}
		switch len(parts) {
		case 3:
			switch parts[2] {
			case "Release":
				writeBytes(w, r, "text/plain; charset=utf-8", data.Release)
			case "InRelease":
				writeBytes(w, r, "text/plain; charset=utf-8", data.InRelease)
			case "Release.gpg":
				writeBytes(w, r, "application/pgp-signature", data.ReleaseGPG)
			default:
				writeErr(w, store.ErrNotFound)
			}
		case 5:
			comp := parts[2]
			arch, ok := strings.CutPrefix(parts[3], "binary-")
			if !ok {
				writeErr(w, store.ErrNotFound)
				return
			}
			idx, ok := data.Indexes[comp+"/"+arch]
			if !ok {
				writeErr(w, store.ErrNotFound)
				return
			}
			switch parts[4] {
			case "Packages":
				writeBytes(w, r, "text/plain; charset=utf-8", idx.Plain)
			case "Packages.gz":
				writeBytes(w, r, "application/gzip", idx.Gzip)
			default:
				writeErr(w, store.ErrNotFound)
			}
		default:
			writeErr(w, store.ErrNotFound)
		}
		return
	}

	// pool/{dist}/{comp}/...
	if len(parts) >= 3 && parts[0] == "pool" {
		dist, comp := parts[1], parts[2]
		switch r.Method {
		case http.MethodPut:
			// PUT .../pool/{dist}/{comp}, .../pool/{dist}/{comp}/upload, or .../pool/{dist}/{comp}/{file}
			if len(parts) != 3 && len(parts) != 4 {
				writeErr(w, store.ErrNotFound)
				return
			}
			fl, meta, err := s.F.UploadDebian(r.Context(), a, owner, dist, comp, r.Body, queryBool(r, "replace"))
			if err != nil {
				writeUploadErr(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{
				"package":      owner.Name + "/" + meta.Package,
				"version":      meta.Version,
				"architecture": meta.Architecture,
				"distribution": dist,
				"component":    comp,
				"file":         fl.Filename,
				"size":         fl.Size,
				"sha256":       meta.SHA256,
				"url":          fmt.Sprintf("%s/pool/%s/%s/%s/%s", s.F.DebianBaseURL(owner.Name), dist, comp, meta.Package, fl.Filename),
			})
			return
		case http.MethodGet, http.MethodHead:
			if len(parts) != 5 {
				writeErr(w, store.ErrNotFound)
				return
			}
			fl, err := s.F.Store.LinuxFileDeb(r.Context(), owner.ID, dist, comp, parts[3], parts[4])
			if err != nil {
				writeErr(w, err)
				return
			}
			s.serveLinuxFile(w, r, a, owner, fl, "application/vnd.debian.binary-package")
			return
		case http.MethodDelete:
			if len(parts) != 5 {
				writeErr(w, store.ErrNotFound)
				return
			}
			fl, err := s.F.Store.LinuxFileDeb(r.Context(), owner.ID, dist, comp, parts[3], parts[4])
			if err != nil {
				writeErr(w, err)
				return
			}
			if err := s.F.DeleteLinuxFile(r.Context(), a, owner, fl); err != nil {
				writeErr(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
	}

	writeErr(w, store.ErrNotFound)
}

// ---------------------------------------------------------------- RPM / YUM / DNF

func (s *Server) rpmRootRepoFile(w http.ResponseWriter, r *http.Request) {
	_, owner, ok := s.linuxOwner(w, r)
	if !ok {
		return
	}
	s.writeRPMRepoFile(w, r, owner, "")
}

func (s *Server) writeRPMRepoFile(w http.ResponseWriter, r *http.Request, owner *store.User, group string) {
	id := strings.ToLower(s.F.Cfg.Name + "-" + owner.Name)
	name := fmt.Sprintf("%s - %s", s.F.Cfg.Name, owner.Name)
	if group != "" {
		id += "-" + strings.ReplaceAll(group, "/", "-")
		name += " (" + group + ")"
	}
	keyURL := fmt.Sprintf("%s/api/packages/%s/rpm/repository.key", s.F.Cfg.HTTP.PublicURL, owner.Name)
	body := linuxpkg.BuildRPMRepoFile(id, name, s.F.RPMBaseURL(owner.Name, group), keyURL)
	writeBytes(w, r, "text/plain; charset=utf-8", []byte(body))
}

func (s *Server) rpmDispatch(w http.ResponseWriter, r *http.Request) {
	a, owner, ok := s.linuxOwner(w, r)
	if !ok {
		return
	}
	base := "/api/packages/" + r.PathValue("owner") + "/rpm"
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, base), "/")
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead

	// GET .../rpm/repository.key
	if rest == "repository.key" {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.serveSigningKey(w, r, a, owner, store.SigningKeyPGP)
		return
	}

	// PUT upload: /rpm, /rpm/upload, /rpm/{file}.rpm, /rpm/{group}, /rpm/{group}/upload, /rpm/{group}/{file}.rpm
	if r.Method == http.MethodPut {
		group := rest
		if group == "upload" || strings.HasSuffix(group, ".rpm") && !strings.Contains(group, "/") {
			group = ""
		} else if strings.HasSuffix(group, "/upload") {
			group = strings.TrimSuffix(group, "/upload")
		} else if i := strings.LastIndex(group, "/"); i >= 0 && strings.HasSuffix(group[i+1:], ".rpm") {
			group = group[:i]
		}
		fl, meta, err := s.F.UploadRPM(r.Context(), a, owner, group, r.Body, queryBool(r, "replace"))
		if err != nil {
			writeUploadErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"package": owner.Name + "/" + meta.Name,
			"version": fl.Version,
			"arch":    meta.Arch,
			"group":   group,
			"file":    fl.Filename,
			"size":    fl.Size,
			"sha256":  meta.SHA256,
			"url":     fmt.Sprintf("%s/packages/%s/%s", s.F.RPMBaseURL(owner.Name, group), meta.Arch, fl.Filename),
		})
		return
	}

	// GET .../rpm/{group}.repo
	if isRead && strings.HasSuffix(rest, ".repo") {
		group := strings.TrimSuffix(rest, ".repo")
		if !linuxpkg.ValidRPMGroup(group) {
			writeErr(w, store.ErrNotFound)
			return
		}
		s.writeRPMRepoFile(w, r, owner, group)
		return
	}

	// GET .../[{group}/]repodata/{file}
	if group, file, ok := splitRPMSection(rest, "repodata"); ok {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !linuxpkg.ValidRPMGroup(group) || strings.Contains(file, "/") {
			writeErr(w, store.ErrNotFound)
			return
		}
		data, hasHidden, err := s.F.RPMGroupMetadata(r.Context(), a, owner, group, file == "repomd.xml.asc")
		if err != nil {
			s.handleMetaErr(w, a, hasHidden, err)
			return
		}
		rd := data.Repodata
		switch file {
		case "repomd.xml":
			writeBytes(w, r, "application/xml; charset=utf-8", rd.RepomdXML)
		case "repomd.xml.asc":
			writeBytes(w, r, "application/pgp-signature", data.RepomdASC)
		case rd.PrimaryName, "primary.xml.gz":
			writeBytes(w, r, "application/gzip", rd.PrimaryGZ)
		case rd.FilelistsName, "filelists.xml.gz":
			writeBytes(w, r, "application/gzip", rd.FilelistsGZ)
		case rd.OtherName, "other.xml.gz":
			writeBytes(w, r, "application/gzip", rd.OtherGZ)
		default:
			writeErr(w, store.ErrNotFound)
		}
		return
	}

	// GET/DELETE .../[{group}/]packages/{arch}/{file}
	if group, sub, ok := splitRPMSection(rest, "packages"); ok {
		arch, filename, hasFile := strings.Cut(sub, "/")
		if !hasFile || strings.Contains(filename, "/") || !linuxpkg.ValidRPMGroup(group) {
			writeErr(w, store.ErrNotFound)
			return
		}
		fl, err := s.F.Store.LinuxFileRPM(r.Context(), owner.ID, group, arch, filename)
		if err != nil {
			writeErr(w, err)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.serveLinuxFile(w, r, a, owner, fl, "application/x-rpm")
		case http.MethodDelete:
			if err := s.F.DeleteLinuxFile(r.Context(), a, owner, fl); err != nil {
				writeErr(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}

	writeErr(w, store.ErrNotFound)
}

// splitRPMSection splits "[<group>/]<section>/<tail>" into (group, tail, true).
func splitRPMSection(rest, section string) (group, tail string, ok bool) {
	if strings.HasPrefix(rest, section+"/") {
		return "", strings.TrimPrefix(rest, section+"/"), true
	}
	needle := "/" + section + "/"
	if i := strings.Index(rest, needle); i > 0 {
		return rest[:i], rest[i+len(needle):], true
	}
	return "", "", false
}

// ---------------------------------------------------------------- Alpine / APK

func (s *Server) alpineDispatch(w http.ResponseWriter, r *http.Request) {
	a, owner, ok := s.linuxOwner(w, r)
	if !ok {
		return
	}
	prefix := "/api/packages/" + r.PathValue("owner") + "/alpine/"
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, prefix), "/")
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead

	// GET .../alpine/key
	if rest == "key" {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.serveSigningKey(w, r, a, owner, store.SigningKeyRSA)
		return
	}

	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		writeErr(w, store.ErrNotFound)
		return
	}
	branch, repo := parts[0], parts[1]

	switch r.Method {
	case http.MethodPut:
		// PUT .../alpine/{branch}/{repo} or .../alpine/{branch}/{repo}/{file}
		if len(parts) != 2 && len(parts) != 3 {
			writeErr(w, store.ErrNotFound)
			return
		}
		fl, meta, err := s.F.UploadAlpine(r.Context(), a, owner, branch, repo, r.Body, queryBool(r, "replace"))
		if err != nil {
			writeUploadErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"package":    owner.Name + "/" + meta.Name,
			"version":    meta.Version,
			"arch":       meta.Arch,
			"branch":     branch,
			"repository": repo,
			"file":       fl.Filename,
			"size":       fl.Size,
			"sha256":     strings.TrimPrefix(fl.Digest, "sha256:"),
			"checksum":   meta.Checksum,
			"url":        fmt.Sprintf("%s/%s/%s", s.F.AlpineBaseURL(owner.Name, branch, repo), meta.Arch, fl.Filename),
		})
		return

	case http.MethodGet, http.MethodHead:
		if len(parts) != 4 {
			writeErr(w, store.ErrNotFound)
			return
		}
		arch, file := parts[2], parts[3]
		if !linuxpkg.ValidAPKBranchOrRepo(branch) || !linuxpkg.ValidAPKBranchOrRepo(repo) || !linuxpkg.ValidAPKBranchOrRepo(arch) {
			writeErr(w, store.ErrNotFound)
			return
		}
		if file == "APKINDEX.tar.gz" {
			idx, hasHidden, err := s.F.AlpineRepoIndex(r.Context(), a, owner, branch, repo, arch)
			if err != nil {
				s.handleMetaErr(w, a, hasHidden, err)
				return
			}
			writeBytes(w, r, "application/gzip", idx)
			return
		}
		fl, err := s.F.Store.LinuxFileAlpine(r.Context(), owner.ID, branch, repo, arch, file)
		if err != nil {
			writeErr(w, err)
			return
		}
		s.serveLinuxFile(w, r, a, owner, fl, "application/octet-stream")
		return

	case http.MethodDelete:
		if len(parts) != 4 {
			writeErr(w, store.ErrNotFound)
			return
		}
		fl, err := s.F.Store.LinuxFileAlpine(r.Context(), owner.ID, branch, repo, parts[2], parts[3])
		if err != nil {
			writeErr(w, err)
			return
		}
		if err := s.F.DeleteLinuxFile(r.Context(), a, owner, fl); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
