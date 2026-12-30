package forge

import (
	"context"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
)

func TestWatchPruningAndNotificationAccessFiltering(t *testing.T) {
	t.Parallel()

	f := newTestMirrorForge(t)
	ctx := context.Background()

	alice, err := f.Store.CreateUser(ctx, "alice", true, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	carol, err := f.Store.CreateUser(ctx, "carol", true, false)
	if err != nil {
		t.Fatal(err)
	}

	assertNoNotifs := func(label string, u *store.User) {
		t.Helper()
		if evs, err := f.Notifications(ctx, u, 50); err != nil || len(evs) != 0 {
			t.Errorf("%s: Forge.Notifications = %d, %v; want 0", label, len(evs), err)
		}
		if n := f.UnreadCount(ctx, u); n != 0 {
			t.Errorf("%s: Forge.UnreadCount = %d; want 0", label, n)
		}
		if evs, err := f.Store.Notifications(ctx, u.ID, 50); err != nil || len(evs) != 0 {
			t.Errorf("%s: Store.Notifications = %d, %v; want 0", label, len(evs), err)
		}
		if n := f.Store.UnreadCount(ctx, u.ID); n != 0 {
			t.Errorf("%s: Store.UnreadCount = %d; want 0", label, n)
		}
	}

	// 1. Public repo made private prunes non-member watches and hides notifications.
	pub, err := f.CreateRepo(ctx, alice, "alice", "pub", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Watch(ctx, bob.ID, pub.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.RecordEvent(ctx, pub.ID, alice.ID, "push", "public push"); err != nil {
		t.Fatal(err)
	}
	if n := f.UnreadCount(ctx, bob); n != 1 {
		t.Fatalf("bob unread before private = %d, want 1", n)
	}
	pub.Private = true
	if err := f.UpdateRepo(ctx, alice, pub); err != nil {
		t.Fatal(err)
	}
	if f.Store.IsWatching(ctx, bob.ID, pub.ID) {
		t.Error("bob's watch was not pruned when repo became private")
	}
	if !f.Store.IsWatching(ctx, alice.ID, pub.ID) {
		t.Error("owner's watch was unexpectedly pruned")
	}
	if err := f.Store.RecordEvent(ctx, pub.ID, alice.ID, "push", "secret push"); err != nil {
		t.Fatal(err)
	}
	assertNoNotifs("repo made private", bob)

	// 2. Removed collaborator loses watch and notifications on private repo.
	priv, err := f.CreateRepo(ctx, alice, "alice", "priv", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, priv.ID, bob.ID, "read"); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Watch(ctx, bob.ID, priv.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.RecordEvent(ctx, priv.ID, alice.ID, "issue", "collab issue"); err != nil {
		t.Fatal(err)
	}
	if n := f.UnreadCount(ctx, bob); n != 1 {
		t.Fatalf("bob unread as collab = %d, want 1", n)
	}
	if err := f.Store.RemoveCollaborator(ctx, priv.ID, bob.ID); err != nil {
		t.Fatal(err)
	}
	if f.Store.IsWatching(ctx, bob.ID, priv.ID) {
		t.Error("removed collaborator watch was not pruned")
	}
	if err := f.Store.RecordEvent(ctx, priv.ID, alice.ID, "issue", "after collab removal"); err != nil {
		t.Fatal(err)
	}
	assertNoNotifs("collaborator removed", bob)

	// 3. Removed org member loses watch and notifications on private org repo.
	org, err := f.CreateOrg(ctx, alice, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetOrgMember(ctx, org.ID, bob.ID, "member"); err != nil {
		t.Fatal(err)
	}
	orgRepo, err := f.CreateRepo(ctx, alice, "acme", "secret", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Watch(ctx, bob.ID, orgRepo.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.RecordEvent(ctx, orgRepo.ID, alice.ID, "push", "org push"); err != nil {
		t.Fatal(err)
	}
	if n := f.UnreadCount(ctx, bob); n != 1 {
		t.Fatalf("bob unread as org member = %d, want 1", n)
	}
	if err := f.Store.RemoveOrgMember(ctx, org.ID, bob.ID); err != nil {
		t.Fatal(err)
	}
	if f.Store.IsWatching(ctx, bob.ID, orgRepo.ID) {
		t.Error("removed org member watch was not pruned")
	}
	if err := f.Store.RecordEvent(ctx, orgRepo.ID, alice.ID, "push", "after org removal"); err != nil {
		t.Fatal(err)
	}
	assertNoNotifs("org member removed", bob)

	// 4. Demoted site admin loses watch and notifications on private repo.
	if err := f.Store.Watch(ctx, carol.ID, priv.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.RecordEvent(ctx, priv.ID, alice.ID, "push", "admin watched push"); err != nil {
		t.Fatal(err)
	}
	if n := f.UnreadCount(ctx, carol); n != 1 {
		t.Fatalf("carol unread as admin = %d, want 1", n)
	}
	carol.IsAdmin = false
	if err := f.Store.SetAdmin(ctx, carol.ID, carol.IsAdmin); err != nil {
		t.Fatal(err)
	}
	if f.Store.IsWatching(ctx, carol.ID, priv.ID) {
		t.Error("demoted admin watch was not pruned")
	}
	if err := f.Store.RecordEvent(ctx, priv.ID, alice.ID, "push", "after admin demotion"); err != nil {
		t.Fatal(err)
	}
	assertNoNotifs("admin demoted", carol)

	// 5. Repo-scoped token only sees notifications within Grant.Repos.
	pub1, _ := f.CreateRepo(ctx, alice, "alice", "pub1", "", false)
	pub2, _ := f.CreateRepo(ctx, alice, "alice", "pub2", "", false)
	f.Store.Watch(ctx, bob.ID, pub1.ID, true)
	f.Store.Watch(ctx, bob.ID, pub2.ID, true)
	f.Store.RecordEvent(ctx, pub1.ID, alice.ID, "push", "p1")
	f.Store.RecordEvent(ctx, pub2.ID, alice.ID, "push", "p2")

	scopedBob := *bob
	g, err := GrantFrom("issues:read", "alice/pub1")
	if err != nil {
		t.Fatal(err)
	}
	scopedBob.Grant = g
	evs, err := f.Notifications(ctx, &scopedBob, 50)
	if err != nil || len(evs) != 1 || evs[0].Repo != "alice/pub1" {
		t.Errorf("scoped token Notifications = %+v, %v; want only alice/pub1", evs, err)
	}
	if n := f.UnreadCount(ctx, &scopedBob); n != 1 {
		t.Errorf("scoped token UnreadCount = %d, want 1", n)
	}
}
