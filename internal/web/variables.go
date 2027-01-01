package web

import (
	"errors"
	"net/http"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func variablesJSON(vs []forge.VariableInfo) []map[string]any {
	out := []map[string]any{}
	for _, v := range vs {
		m := map[string]any{"name": v.Name, "value": v.Value, "created_at": v.CreatedAt, "updated_at": v.UpdatedAt, "scope": "repo"}
		if v.Owner != "" {
			m["scope"], m["owner"], m["overridden"] = "owner", v.Owner, v.Overridden
		}
		out = append(out, m)
	}
	return out
}

// variableValue reads {"value": ...}, which may be empty but not missing.
func variableValue(r *http.Request) (string, error) {
	var req struct {
		Value *string `json:"value"`
	}
	if err := decode(r, &req); err != nil {
		return "", err
	}
	if req.Value == nil {
		return "", errors.New("value is required")
	}
	return *req.Value, nil
}

func (s *Server) listVariables(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	vs, err := s.F.RepoVariables(r.Context(), u, rp)
	if err != nil {
		return err
	}
	writeJSON(w, 200, variablesJSON(vs))
	return nil
}

func (s *Server) putVariable(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	value, err := variableValue(r)
	if err != nil {
		return err
	}
	if err := s.F.SetRepoVariable(r.Context(), u, rp, r.PathValue("name"), value); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) deleteVariable(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	if err := s.F.DeleteRepoVariable(r.Context(), u, rp, r.PathValue("name")); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) listOwnerVariables(w http.ResponseWriter, r *http.Request, u *store.User) error {
	o, err := s.secretOwner(r, u)
	if err != nil {
		return err
	}
	vs, err := s.F.OwnerVariables(r.Context(), u, o)
	if err != nil {
		return err
	}
	out := variablesJSON(vs)
	for _, v := range out {
		v["scope"] = "owner"
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) putOwnerVariable(w http.ResponseWriter, r *http.Request, u *store.User) error {
	o, err := s.secretOwner(r, u)
	if err != nil {
		return err
	}
	value, err := variableValue(r)
	if err != nil {
		return err
	}
	if err := s.F.SetOwnerVariable(r.Context(), u, o, r.PathValue("variable"), value); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) deleteOwnerVariable(w http.ResponseWriter, r *http.Request, u *store.User) error {
	o, err := s.secretOwner(r, u)
	if err != nil {
		return err
	}
	if err := s.F.DeleteOwnerVariable(r.Context(), u, o, r.PathValue("variable")); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
