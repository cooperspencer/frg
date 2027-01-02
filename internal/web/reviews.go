package web

import (
	"net/http"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

type reviewRequestDTO struct {
	User  string    `json:"user"`
	State string    `json:"state"` // waiting | approved | changes_requested
	By    string    `json:"requested_by"`
	At    time.Time `json:"requested_at"`
}

func toReviewRequests(rs []store.ReviewRequest) []reviewRequestDTO {
	out := []reviewRequestDTO{}
	for _, r := range rs {
		state := "waiting"
		switch r.Answer {
		case "approve":
			state = "approved"
		case "changes":
			state = "changes_requested"
		}
		out = append(out, reviewRequestDTO{r.User, state, r.By, r.At})
	}
	return out
}

func (s *Server) requestReviews(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	var req struct {
		Reviewers []string `json:"reviewers"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	asked, err := s.F.RequestReviews(r.Context(), u, rp, i, req.Reviewers)
	if err != nil {
		return err
	}
	writeJSON(w, 201, map[string][]string{"asked": asked})
	return nil
}

func (s *Server) withdrawReviewRequest(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	if err := s.F.WithdrawReviewRequest(r.Context(), u, rp, i, r.PathValue("user")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// reviewsWanted: GET /api/v1/user/review-requests
func (s *Server) reviewsWanted(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	ws, err := s.F.ReviewsWanted(r.Context(), u)
	if err != nil {
		return err
	}
	type wanted struct {
		Repo   string    `json:"repo"`
		Number int64     `json:"number"`
		Title  string    `json:"title"`
		Author string    `json:"author"`
		By     string    `json:"requested_by"`
		At     time.Time `json:"requested_at"`
	}
	out := []wanted{}
	for _, x := range ws {
		out = append(out, wanted{x.Repo.FullName(), x.Issue.Number, x.Issue.Title, x.Issue.Author, x.By, x.At})
	}
	writeJSON(w, 200, out)
	return nil
}
