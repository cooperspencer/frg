package store

import (
	"context"
	"path/filepath"
	"testing"
)

// Upgrading removes the credentials that older versions wrote to the activity
// of a repository, and nothing else.
func TestSecurityMigrationRedactsWebhookURLsInEvents(t *testing.T) {
	const redacts = 51
	path := filepath.Join(t.TempDir(), "frg.db")
	events := []struct{ kind, was, want string }{
		{"settings", "bob added a webhook to https://hooks.example/services/T0/B0/x?y=1", "bob added a webhook to https://hooks.example"},
		{"settings", "bob removed the webhook to http://hooks.example:8080/a", "bob removed the webhook to http://hooks.example:8080"},
		{"settings", "bob added a webhook to https://hooks.example", "bob added a webhook to https://hooks.example"},
		{"settings", "bob added a webhook to https://hooks.example?token=x", "bob added a webhook to https://hooks.example"},
		{"settings", "bob added a push mirror to https://git.example/a/b.git?token=x", "bob added a push mirror to https://git.example/a/b.git"},
		{"repo", "bob created bob/app as a mirror of https://git.example/a/b.git?token=x", "bob created bob/app as a mirror of https://git.example/a/b.git"},
		{"settings", "bob added a push mirror to git@git.example:a/b.git", "bob added a push mirror to git@git.example:a/b.git"},
		{"issue", "bob opened issue #1: how? see https://a.example/b added a webhook to https://a.example/b?c", "bob opened issue #1: how? see https://a.example/b added a webhook to https://a.example/b?c"},
	}
	at(t, migrations[:redacts-1], func() {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for _, e := range events {
			if _, err := s.db.Exec(`INSERT INTO events(kind, summary, created_at) VALUES (?,?,0)`, e.kind, e.was); err != nil {
				t.Fatal(err)
			}
		}
	})
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, e := range events {
		var got string
		if err := s.read.QueryRowContext(context.Background(), `SELECT summary FROM events WHERE id=?`, i+1).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != e.want {
			t.Errorf("%q became %q, want %q", e.was, got, e.want)
		}
	}
}
