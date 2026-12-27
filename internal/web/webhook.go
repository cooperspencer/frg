package web

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type webhookDTO struct {
	ID         int64      `json:"id"`
	URL        string     `json:"url"`
	Events     []string   `json:"events"`
	Active     bool       `json:"active"`
	Secret     string     `json:"secret,omitempty"` // only when it was created or set
	Created    time.Time  `json:"created"`
	LastStatus string     `json:"last_status,omitempty"`
	LastCode   int        `json:"last_code,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
	LastAt     *time.Time `json:"last_at,omitempty"`
}

func toWebhook(h *store.Webhook) webhookDTO {
	return webhookDTO{ID: h.ID, URL: h.URL, Events: h.Events, Active: h.Active, Created: h.CreatedAt,
		LastStatus: h.LastStatus, LastCode: h.LastCode, LastError: h.LastError, LastAt: timePtr(h.LastAt)}
}

type deliveryDTO struct {
	ID           int64           `json:"id"`
	Event        string          `json:"event"`
	Status       string          `json:"status"`
	Attempts     int             `json:"attempts"`
	NextAttempt  *time.Time      `json:"next_attempt,omitempty"`
	RedeliveryOf int64           `json:"redelivery_of,omitempty"`
	Created      time.Time       `json:"created"`
	LastAttempt  *time.Time      `json:"last_attempt,omitempty"`
	Code         int             `json:"code,omitempty"`
	Error        string          `json:"error,omitempty"`
	DurationMS   int64           `json:"duration_ms,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
	Response     string          `json:"response,omitempty"`
}

func toDelivery(d *store.Delivery, full bool) deliveryDTO {
	out := deliveryDTO{ID: d.ID, Event: d.Event, Status: d.Status, Attempts: d.Attempts, NextAttempt: timePtr(d.NextAt), RedeliveryOf: d.RedeliveryOf,
		Created: d.CreatedAt, LastAttempt: timePtr(d.LastAt), Code: d.Code, Error: d.Error, DurationMS: d.Duration.Milliseconds()}
	if full {
		out.Payload, out.Response = json.RawMessage(d.Payload), d.Response
	}
	return out
}

type webhookReq struct {
	URL    *string  `json:"url"`
	Secret string   `json:"secret"`
	Events []string `json:"events"`
	Active *bool    `json:"active"`
}

// webhookScope is the repository of a .../hooks path, or the owner of a
// /api/v1/users/{name}/hooks path.
func (s *Server) webhookScope(r *http.Request, u *store.User) (forge.WebhookScope, error) {
	if r.PathValue("repo") != "" {
		rp, err := s.repo(r, u, store.AccessRead)
		return forge.WebhookScope{Repo: rp}, err
	}
	o, err := s.secretOwner(r, u)
	return forge.WebhookScope{Owner: o}, err
}

func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sc, err := s.webhookScope(r, u)
	if err != nil {
		return err
	}
	hs, err := s.F.Webhooks(r.Context(), u, sc)
	if err != nil {
		return err
	}
	out := []webhookDTO{}
	for _, h := range hs {
		out = append(out, toWebhook(h))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) createWebhook(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sc, err := s.webhookScope(r, u)
	if err != nil {
		return err
	}
	var req webhookReq
	if err := decode(r, &req); err != nil {
		return err
	}
	o := forge.WebhookOptions{Secret: req.Secret, Events: req.Events, Active: req.Active == nil || *req.Active}
	if req.URL != nil {
		o.URL = *req.URL
	}
	h, secret, err := s.F.AddWebhook(r.Context(), u, sc, o)
	if err != nil {
		return err
	}
	out := toWebhook(h)
	out.Secret = secret
	writeJSON(w, 201, out)
	return nil
}

func (s *Server) patchWebhook(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sc, err := s.webhookScope(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	h, err := s.F.Webhook(r.Context(), u, sc, id)
	if err != nil {
		return err
	}
	var req webhookReq
	if err := decode(r, &req); err != nil {
		return err
	}
	o := forge.WebhookOptions{URL: h.URL, Secret: req.Secret, Events: h.Events, Active: h.Active}
	if req.URL != nil {
		o.URL = *req.URL
	}
	if req.Events != nil {
		o.Events = req.Events
	}
	if req.Active != nil {
		o.Active = *req.Active
	}
	if err := s.F.UpdateWebhook(r.Context(), u, sc, id, o); err != nil {
		return err
	}
	if h, err = s.F.Webhook(r.Context(), u, sc, id); err != nil {
		return err
	}
	writeJSON(w, 200, toWebhook(h))
	return nil
}

func (s *Server) deleteWebhook(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sc, err := s.webhookScope(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	return noContent(w, s.F.RemoveWebhook(r.Context(), u, sc, id))
}

func (s *Server) pingWebhook(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sc, err := s.webhookScope(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	n, err := s.F.PingWebhook(r.Context(), u, sc, id)
	if err != nil {
		return err
	}
	writeJSON(w, 202, map[string]int64{"delivery": n})
	return nil
}

func (s *Server) listDeliveries(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sc, err := s.webhookScope(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	ds, err := s.F.WebhookDeliveries(r.Context(), u, sc, id)
	if err != nil {
		return err
	}
	out := []deliveryDTO{}
	for _, d := range ds {
		out = append(out, toDelivery(d, false))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) getDelivery(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sc, err := s.webhookScope(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	did, err := pathInt(r, "delivery")
	if err != nil {
		return err
	}
	d, err := s.F.WebhookDelivery(r.Context(), u, sc, id, did)
	if err != nil {
		return err
	}
	writeJSON(w, 200, toDelivery(d, true))
	return nil
}

func (s *Server) redeliver(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sc, err := s.webhookScope(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	did, err := pathInt(r, "delivery")
	if err != nil {
		return err
	}
	n, err := s.F.RedeliverWebhook(r.Context(), u, sc, id, did)
	if err != nil {
		return err
	}
	writeJSON(w, 202, map[string]int64{"delivery": n})
	return nil
}
