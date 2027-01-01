package forge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/cooperspencer/frg/internal/store"
)

// Limits for text that people write, in bytes. It is kept in the database and
// loaded for everybody who opens the page it is on, and whoever can read a
// public repository can open issues and comment.
const (
	maxTitleBytes = 1 << 10  // titles, and descriptions of repositories
	maxTextBytes  = 64 << 10 // descriptions of issues, comments, reviews
	maxNotesBytes = 1 << 20  // release notes, which need write access
	maxLabelBytes = 4 << 10  // all labels of an issue

	// People without write access can't add to a discussion beyond these.
	maxThreadComments = 2000
	maxThreadBytes    = 4 << 20
)

var errThreadFull = errors.New("this discussion is full: only people with write access can still comment, please open a new issue")

func checkSize(what, s string, limit int) error {
	if len(s) > limit {
		return fmt.Errorf("%s is too long: %d bytes, at most %d", what, len(s), limit)
	}
	return nil
}

// cutText shortens s to limit bytes without cutting a character in half.
func cutText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func checkIssueText(title, body string) error {
	if err := checkSize("the title", title, maxTitleBytes); err != nil {
		return err
	}
	return checkSize("the description", body, maxTextBytes)
}

// checkIssueEdit lets what is longer already, from before there was a limit,
// stay as it is.
func checkIssueEdit(old, i *store.Issue) error {
	title, body := i.Title, i.Body
	if title == old.Title {
		title = ""
	}
	if body == old.Body {
		body = ""
	}
	if err := checkIssueText(title, body); err != nil {
		return err
	}
	if labels := strings.Join(i.Labels, ","); labels != strings.Join(old.Labels, ",") {
		return checkSize("the list of labels", labels, maxLabelBytes)
	}
	return nil
}

// checkThread refuses comments of people without write access once a
// discussion is very long. Others can always answer, review and approve.
func (f *Forge) checkThread(ctx context.Context, acc store.Access, i *store.Issue) error {
	if acc >= store.AccessWrite {
		return nil
	}
	n, size, err := f.Store.ThreadSize(ctx, i.ID)
	if err != nil {
		return err
	}
	if n >= maxThreadComments || size >= maxThreadBytes {
		return errThreadFull
	}
	return nil
}
