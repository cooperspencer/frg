package store

import (
	"context"
	"path/filepath"
	"testing"
)

// TestClosesOfOldPullRequests: an upgrade finds the issues that the pull
// requests from before it close.
func TestClosesOfOldPullRequests(t *testing.T) {
	// Not parallel: changes the migrations.
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "frg.db")
	oldDB(t, path, closesVersion-1)
	at(t, migrations[:closesVersion-1], func() {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := s.db.Exec(`INSERT INTO repos(id,owner_id,name,created_at,updated_at) VALUES (1,1,'r',0,0);
			INSERT INTO issues(id,repo_id,number,author_id,title,body,state,is_pr,created_at,updated_at) VALUES
				(1,1,1,1,'issue','',         'open',  0,0,0),
				(2,1,2,1,'open', 'Fixes #1', 'open',  1,0,0),
				(3,1,3,1,'done', 'Fixes #1', 'merged',1,0,0),
				(4,1,4,1,'other','see #1',   'open',  1,0,0);
			INSERT INTO pull_requests(issue_id,head_repo_id,head_branch,base_branch) VALUES (2,1,'a','main'),(3,1,'b','main'),(4,1,'c','main')`); err != nil {
			t.Fatal(err)
		}
	})
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ls, err := s.PRsClosing(ctx, 1, 1)
	if err != nil || len(ls) != 1 || ls[0].Number != 2 || ls[0].Closed {
		t.Errorf("%+v, %v", ls, err)
	}
}
