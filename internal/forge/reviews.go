package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cooperspencer/frg/internal/store"
)

// WantedReview is a pull request that waits for the actor's review.
type WantedReview struct {
	store.WantedReview
	Repo *store.Repo
}

// Path is the web UI's path of the repository.
func (w WantedReview) Path() string { return "/" + w.Repo.FullName() }

// SplitNames reads names separated by commas or spaces.
func SplitNames(s string) []string {
	return strings.FieldsFunc(s, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' || c == '\n' || c == '\r' })
}

// MayRequestReviews: the author of an open pull request and people with write
// access ask for reviews.
func (f *Forge) MayRequestReviews(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) bool {
	if i == nil || i.RepoID != r.ID || !i.IsPR || i.State != "open" || !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) {
		return false
	}
	acc := f.AccessLevel(ctx, actor, r)
	return acc >= store.AccessWrite || (acc >= store.AccessRead && actor.ID == i.AuthorID)
}

// SuggestedReviewers names people to ask for a review of i. Only those with
// write access learn who else has it; other authors have to know whom to ask.
func (f *Forge) SuggestedReviewers(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) ([]string, error) {
	if !f.MayRequestReviews(ctx, actor, r, i) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, nil
	}
	names, err := f.Store.SuggestedReviewers(ctx, r, i.AuthorID, 200)
	return slices.DeleteFunc(names, func(n string) bool { return n == actor.Name }), err
}

// RequestReviews asks people with write access to review a pull request, and
// notifies them even if they don't watch the repository. Asking again is for
// new commits, and after they requested changes: until then nobody is notified
// twice. It returns the names of those who were asked now.
func (f *Forge) RequestReviews(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, names []string) ([]string, error) {
	if i == nil || i.RepoID != r.ID {
		return nil, store.ErrNotFound
	}
	if !i.IsPR {
		return nil, errors.New("reviews apply to pull requests only")
	}
	if i.State != "open" {
		return nil, fmt.Errorf("the pull request is %s", i.State)
	}
	if !f.MayRequestReviews(ctx, actor, r, i) {
		return nil, ErrForbidden
	}
	if len(names) == 0 {
		return nil, errors.New("name somebody to ask for a review")
	}
	if len(names) > store.MaxReviewRequests {
		return nil, fmt.Errorf("at most %d people can be asked to review a pull request", store.MaxReviewRequests)
	}
	var users []*store.User
	for _, name := range names {
		u, err := f.Store.UserByName(ctx, name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		switch {
		case err != nil || u.IsOrg || f.Store.AccessLevel(ctx, u, r) < store.AccessWrite:
			return nil, fmt.Errorf("%s can't review this: there is no such user with write access to %s", name, r.FullName())
		case u.ID == i.AuthorID:
			return nil, fmt.Errorf("%s is the author and can't review it", u.Name)
		case u.ID == actor.ID:
			return nil, errors.New("you can review it without asking yourself")
		}
		users = append(users, u)
	}
	asked, err := f.Store.RequestReviews(ctx, i, actor.ID, users, func(names []string) string {
		return fmt.Sprintf("%s asked %s to review PR #%d: %s", actor.Name, strings.Join(names, ", "), i.Number, i.Title)
	})
	if err != nil {
		return nil, err
	}
	if len(asked) == 0 {
		return nil, fmt.Errorf("%s: already asked about this version, or approved it", strings.Join(names, ", "))
	}
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return asked, nil
}

// WithdrawReviewRequest no longer asks somebody for a review. That takes write
// access: authors without it could otherwise ask, and notify, over and over.
func (f *Forge) WithdrawReviewRequest(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, name string) error {
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	u, err := f.Store.UserByName(ctx, name)
	if err != nil {
		return err
	}
	ok, err := f.Store.WithdrawReviewRequest(ctx, i.ID, u.ID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s wasn't asked for a review", u.Name)
	}
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}

// ReviewsWanted lists the open pull requests that wait for the actor's review,
// the longest waiting first, in repositories where they can still give one.
func (f *Forge) ReviewsWanted(ctx context.Context, actor *store.User) ([]WantedReview, error) {
	if actor == nil {
		return nil, nil
	}
	ws, err := f.Store.ReviewsWanted(ctx, actor.ID, 200)
	if err != nil {
		return nil, err
	}
	self := *actor
	self.Grant = nil // a token that only reads shows the list, too
	repos := map[int64]*store.Repo{}
	var out []WantedReview
	for _, w := range ws {
		r, seen := repos[w.Issue.RepoID]
		if !seen {
			r, err = f.Store.RepoByID(ctx, w.Issue.RepoID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if err != nil || !actor.Grant.Covers(r.Owner, r.Name) || f.AccessLevel(ctx, actor, r) < store.AccessRead || f.Store.AccessLevel(ctx, &self, r) < store.AccessWrite {
				r = nil
			}
			repos[w.Issue.RepoID] = r
		}
		if r != nil {
			out = append(out, WantedReview{w, r})
		}
	}
	return out, nil
}
