package web

import (
	"cmp"
	"net/http"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

type gpgKeyDTO struct {
	ID          int64      `json:"id"`
	KeyID       string     `json:"key_id"`
	Fingerprint string     `json:"fingerprint"`
	SubkeyIDs   []string   `json:"subkey_ids"`
	Emails      []string   `json:"emails"`
	PrimaryUID  string     `json:"primary_uid,omitempty"`
	PublicKey   string     `json:"public_key"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

func toGPGKey(k store.GPGKey) gpgKeyDTO {
	d := gpgKeyDTO{
		ID:          k.ID,
		KeyID:       k.KeyID,
		Fingerprint: k.Fingerprint,
		SubkeyIDs:   k.SubkeyIDs,
		Emails:      k.Emails,
		PrimaryUID:  k.PrimaryUID,
		PublicKey:   k.PublicKey,
		ExpiresAt:   optTime(k.ExpiresAt),
		CreatedAt:   k.CreatedAt,
	}
	if d.SubkeyIDs == nil {
		d.SubkeyIDs = []string{}
	}
	if d.Emails == nil {
		d.Emails = []string{}
	}
	return d
}

func (s *Server) listSelfGPGKeys(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	ks, err := s.F.GPGKeys(r.Context(), u.ID)
	if err != nil {
		return err
	}
	out := make([]gpgKeyDTO, 0, len(ks))
	for _, k := range ks {
		out = append(out, toGPGKey(k))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) addSelfGPGKey(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	var req struct {
		ArmoredPublicKey string `json:"armored_public_key"`
		PublicKey        string `json:"public_key"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	k, err := s.F.AddGPGKey(r.Context(), u, u, cmp.Or(req.ArmoredPublicKey, req.PublicKey))
	if err != nil {
		return err
	}
	writeJSON(w, 201, toGPGKey(*k))
	return nil
}

func (s *Server) deleteSelfGPGKey(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	if err := s.F.DeleteGPGKey(r.Context(), u, id); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) listUserGPGKeys(w http.ResponseWriter, r *http.Request, u *store.User) error {
	target, err := s.F.Store.UserByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	ks, err := s.F.GPGKeys(r.Context(), target.ID)
	if err != nil {
		return err
	}
	out := make([]gpgKeyDTO, 0, len(ks))
	for _, k := range ks {
		out = append(out, toGPGKey(k))
	}
	writeJSON(w, 200, out)
	return nil
}
