package forge

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
)

func TestLFSLocksService(t *testing.T) {
	t.Parallel()

	f := newTestMirrorForge(t)
	ctx := context.Background()

	alice, err := f.Store.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	carol, err := f.Store.CreateUser(ctx, "carol", false, false)
	if err != nil {
		t.Fatal(err)
	}
	outsider, err := f.Store.CreateUser(ctx, "outsider", false, false)
	if err != nil {
		t.Fatal(err)
	}

	r, err := f.CreateRepoWith(ctx, alice, "alice", "assets", "", RepoOptions{Private: true, LFS: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, alice, r, bob.Name, "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, alice, r, carol.Name, "read"); err != nil {
		t.Fatal(err)
	}

	// LFS disabled: CreateLFSLock fails with ErrLFSDisabled.
	if _, err := f.CreateLFSLock(ctx, alice, r, "art/hero.psd", ""); !errors.Is(err, ErrLFSDisabled) {
		t.Fatalf("create lock with LFS disabled = %v, want ErrLFSDisabled", err)
	}

	r.LFS = true
	if err := f.UpdateRepo(ctx, alice, r); err != nil {
		t.Fatal(err)
	}

	// Authorization checks on CreateLFSLock.
	if _, err := f.CreateLFSLock(ctx, nil, r, "art/hero.psd", ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("anonymous lock = %v, want ErrForbidden", err)
	}
	if _, err := f.CreateLFSLock(ctx, carol, r, "art/hero.psd", ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("reader lock = %v, want ErrForbidden", err)
	}
	if _, err := f.CreateLFSLock(ctx, outsider, r, "art/hero.psd", ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("outsider lock = %v, want ErrForbidden", err)
	}

	// Path validation & normalization.
	for _, bad := range []string{"", "   ", "/abs/file.bin", "\\win\\file.bin", "..", "../escape", "a/../b", "dir/", ".", "a\x00b", "a\nb"} {
		if _, err := f.CreateLFSLock(ctx, alice, r, bad, ""); err == nil {
			t.Errorf("CreateLFSLock accepted invalid path %q", bad)
		}
	}

	// Normalized path succeeds.
	l1, err := f.CreateLFSLock(ctx, alice, r, "./art//hero.psd", "refs/heads/main")
	if err != nil {
		t.Fatalf("CreateLFSLock: %v", err)
	}
	if l1.Path != "art/hero.psd" || l1.Owner != "alice" || l1.OwnerID != alice.ID {
		t.Fatalf("unexpected lock: %+v", l1)
	}

	// Duplicate lock returns existing lock + ErrLFSLockConflict.
	existing, err := f.CreateLFSLock(ctx, bob, r, "art/hero.psd", "")
	if !errors.Is(err, ErrLFSLockConflict) {
		t.Fatalf("duplicate lock err = %v, want ErrLFSLockConflict", err)
	}
	if existing == nil || existing.ID != l1.ID || existing.Owner != "alice" {
		t.Fatalf("conflict lock = %+v, want %+v", existing, l1)
	}

	// Bob creates a second lock.
	l2, err := f.CreateLFSLock(ctx, bob, r, "audio/theme.wav", "")
	if err != nil {
		t.Fatalf("bob CreateLFSLock: %v", err)
	}

	// ListLFSLocks: outsider denied, reader allowed, filters and pagination work.
	if _, _, err := f.ListLFSLocks(ctx, outsider, r, "", "", "", 10); !errors.Is(err, ErrForbidden) {
		t.Errorf("outsider ListLFSLocks = %v, want ErrForbidden", err)
	}
	page1, next, err := f.ListLFSLocks(ctx, carol, r, "", "", "", 1)
	if err != nil || len(page1) != 1 || page1[0].ID != l1.ID || next == "" {
		t.Fatalf("page1 = %+v, next=%q, err=%v", page1, next, err)
	}
	page2, next2, err := f.ListLFSLocks(ctx, carol, r, "", "", next, 1)
	if err != nil || len(page2) != 1 || page2[0].ID != l2.ID || next2 != "" {
		t.Fatalf("page2 = %+v, next=%q, err=%v", page2, next2, err)
	}
	byPath, _, err := f.ListLFSLocks(ctx, carol, r, "./audio/theme.wav", "", "", 10)
	if err != nil || len(byPath) != 1 || byPath[0].ID != l2.ID {
		t.Fatalf("byPath = %+v, err=%v", byPath, err)
	}
	byID, _, err := f.ListLFSLocks(ctx, carol, r, "", fmt.Sprint(l1.ID), "", 10)
	if err != nil || len(byID) != 1 || byID[0].ID != l1.ID {
		t.Fatalf("byID = %+v, err=%v", byID, err)
	}
	if _, _, err := f.ListLFSLocks(ctx, carol, r, "", "", "bad-cursor", 10); err == nil {
		t.Error("expected error for invalid cursor")
	}

	// VerifyLFSLocks: reader denied, writer partitions ours vs theirs.
	if _, _, _, err := f.VerifyLFSLocks(ctx, carol, r, "", 10); !errors.Is(err, ErrForbidden) {
		t.Errorf("reader VerifyLFSLocks = %v, want ErrForbidden", err)
	}
	ours, theirs, _, err := f.VerifyLFSLocks(ctx, bob, r, "", 10)
	if err != nil || len(ours) != 1 || ours[0].ID != l2.ID || len(theirs) != 1 || theirs[0].ID != l1.ID {
		t.Fatalf("bob VerifyLFSLocks: ours=%+v theirs=%+v err=%v", ours, theirs, err)
	}

	// DeleteLFSLock permissions:
	// - non-admin writer cannot unlock another user's lock even with force=true
	if _, err := f.DeleteLFSLock(ctx, bob, r, l1.ID, false); !errors.Is(err, ErrForbidden) {
		t.Errorf("bob unlock alice's lock (force=false) = %v, want ErrForbidden", err)
	}
	if _, err := f.DeleteLFSLock(ctx, bob, r, l1.ID, true); !errors.Is(err, ErrForbidden) {
		t.Errorf("bob unlock alice's lock (force=true) = %v, want ErrForbidden", err)
	}
	// - admin cannot unlock another user's lock without force=true
	if _, err := f.DeleteLFSLock(ctx, alice, r, l2.ID, false); !errors.Is(err, ErrForbidden) {
		t.Errorf("alice unlock bob's lock (force=false) = %v, want ErrForbidden", err)
	}
	// - admin with code:write-only token (no admin scope) cannot force-unlock others
	writeOnly := *alice
	g, err := GrantFrom("code:write", "")
	if err != nil {
		t.Fatal(err)
	}
	writeOnly.Grant = g
	if _, err := f.DeleteLFSLock(ctx, &writeOnly, r, l2.ID, true); !errors.Is(err, ErrForbidden) {
		t.Errorf("write-only token force unlock bob's lock = %v, want ErrForbidden", err)
	}
	// - admin CAN unlock someone else's lock when force=true
	del2, err := f.DeleteLFSLock(ctx, alice, r, l2.ID, true)
	if err != nil || del2.ID != l2.ID {
		t.Fatalf("admin force unlock = %+v, %v", del2, err)
	}
	// - disabling LFS still allows owner to unlock existing lock
	r.LFS = false
	if err := f.UpdateRepo(ctx, alice, r); err != nil {
		t.Fatal(err)
	}
	del1, err := f.DeleteLFSLock(ctx, alice, r, l1.ID, false)
	if err != nil || del1.ID != l1.ID {
		t.Fatalf("owner unlock after LFS off = %+v, %v", del1, err)
	}
	// - unlocking again returns ErrNotFound
	if _, err := f.DeleteLFSLock(ctx, alice, r, l1.ID, false); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unlock missing lock = %v, want ErrNotFound", err)
	}
}
