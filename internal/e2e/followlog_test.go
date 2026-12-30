package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

// TestFollowLogInterfaces: the API and the command line follow a log to its
// end, and stop when the token or key is taken away.
func TestFollowLogInterfaces(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	f := a.f
	reader, err := f.Store.UserByName(ctx, "reader")
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := f.Store.UserByName(ctx, "owner")
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	pk, _ := gossh.NewPublicKey(pub)
	if err := f.AddKey(ctx, reader, string(gossh.MarshalAuthorizedKey(pk))); err != nil {
		t.Fatal(err)
	}
	start := func() (*store.Run, *store.Job) {
		t.Helper()
		run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: a.r.ID, Pipeline: "ci", Trigger: "push"}, 0, []store.NewJob{{Key: "build", Name: "build", Spec: "{}"}})
		if err != nil {
			t.Fatal(err)
		}
		jobs, _ := f.Store.Jobs(ctx, run.ID)
		return run, jobs[0]
	}
	// both return once the first line has arrived
	overHTTP := func(j *store.Job) (first string, rest func() (string, error)) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s%s/jobs/%d/log?follow=true", a.url, repoAPI, j.ID), nil)
		req.Header.Set("Authorization", "Bearer "+a.tokens["reader"])
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		if res.StatusCode != 200 {
			t.Fatal(res.Status)
		}
		f.Logs.Append(j.ID, []byte("first\n"))
		br := bufio.NewReader(res.Body)
		first, _ = br.ReadString('\n')
		return first, func() (string, error) { b, err := io.ReadAll(br); return string(b), err }
	}
	overSSH := func(run *store.Run, j *store.Job) (first string, rest func() (string, error)) {
		pr, pw := io.Pipe()
		var errb bytes.Buffer
		c := &sshd.CLI{F: f, User: reader, PubKey: pk, In: strings.NewReader(""), Out: pw, Err: &errb, Ctx: ctx}
		go func() {
			if code := c.Run([]string{"ci", "logs", "-f", "owner/app", fmt.Sprint(run.Number)}); code != 0 {
				pw.CloseWithError(fmt.Errorf("exit %d: %s", code, errb.String()))
			}
			pw.Close()
		}()
		f.Logs.Append(j.ID, []byte("first\n"))
		br := bufio.NewReader(pr)
		first, _ = br.ReadString('\n')
		return first, func() (string, error) { b, err := io.ReadAll(br); return string(b), err }
	}

	want := strings.Repeat("more output\n", 100000)
	for _, name := range []string{"api", "cli"} {
		run, j := start()
		var first string
		var rest func() (string, error)
		if name == "api" {
			first, rest = overHTTP(j)
		} else {
			first, rest = overSSH(run, j)
		}
		for i := 0; i < len(want); i += 12000 {
			f.Logs.Append(j.ID, []byte(want[i:i+12000]))
		}
		if err := f.CancelRun(ctx, owner, a.r, run); err != nil {
			t.Fatal(err)
		}
		if got, err := rest(); first != "first\n" || got != want || err != nil {
			t.Errorf("%s: %q, %d of %d bytes, %v", name, first, len(got), len(want), err)
		}
	}

	run, j := start()
	_, api := overHTTP(j)
	_, cli := overSSH(run, j)
	ts, _ := f.Store.AccessTokens(ctx, reader.ID)
	if err := f.Store.DeleteAccessToken(ctx, reader.ID, ts[0].ID); err != nil {
		t.Fatal(err)
	}
	ks, _ := f.Store.SSHKeys(ctx, reader.ID)
	if err := f.Store.DeleteSSHKey(ctx, reader.ID, ks[0].ID); err != nil {
		t.Fatal(err)
	}
	f.CI.Advance(ctx, run.ID) // checked at once if the run changes, else within 30 seconds
	f.Logs.Append(j.ID, []byte("secret\n"))
	if got, err := api(); err == nil {
		t.Errorf("the API goes on without a token: %q", got)
	}
	if got, err := cli(); err == nil || !strings.Contains(err.Error(), "exit 1") {
		t.Errorf("the command goes on without a key: %q, %v", got, err)
	}
}
