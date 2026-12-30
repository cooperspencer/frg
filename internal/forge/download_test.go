package forge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// TestJobDownloads: a job gets the artifacts that it selects from jobs that it
// needs in the same run, and no others.
func TestJobDownloads(t *testing.T) {
	t.Parallel()

	e := newLoopEnv(t)
	f, ctx := e.f, context.Background()
	spec := func(s ci.JobSpec) string { b, _ := json.Marshal(s); return string(b) }
	deploy := ci.JobSpec{Key: "deploy", Needs: []string{"build"}, Downloads: []ci.Download{
		{Job: "build", Artifacts: []string{"app"}, Matrix: map[string]string{"os": "mac"}, Path: "in"},
	}}
	newRun := func() []*store.Job {
		run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: e.r.ID, Pipeline: "p", Trigger: "push"}, e.admin.ID, []store.NewJob{
			{Key: "build", Name: "build (os=linux)", Spec: spec(ci.JobSpec{Key: "build", Matrix: map[string]string{"os": "linux"}})},
			{Key: "build", Name: "build (os=mac)", Spec: spec(ci.JobSpec{Key: "build", Matrix: map[string]string{"os": "mac"}})},
			{Key: "lint", Name: "lint", Spec: spec(ci.JobSpec{Key: "lint"})},
			{Key: "deploy", Name: "deploy", Spec: spec(deploy), Needs: []string{"build"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		js, err := f.Store.Jobs(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return js
	}
	js := newRun()
	var arts []*store.Artifact
	for _, j := range js[:3] {
		j = e.assign(j.ID)
		a, err := f.SaveArtifact(ctx, j, "app", false, strings.NewReader(j.Name), -1)
		if err != nil {
			t.Fatal(err)
		}
		arts = append(arts, a)
		f.CI.JobFinished(ctx, j, store.StatusSuccess, 0)
	}
	job := e.assign(js[3].ID)

	got, err := f.JobDownloads(ctx, job, &deploy)
	if err != nil || len(got) != 1 || got[0].ID != arts[1].ID || got[0].Path != "in" || got[0].Job != "build (os=mac)" {
		t.Fatalf("downloads %+v, %v", got, err)
	}
	a, file, err := f.DownloadArtifact(ctx, job, arts[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(file)
	file.Close()
	if a.Name != "app" || string(b) != "build (os=mac)" {
		t.Errorf("got %q", b)
	}
	// other cells, jobs not needed, and other runs are refused
	other := newRun()
	o := e.assign(other[1].ID)
	oa, err := f.SaveArtifact(ctx, o, "app", false, strings.NewReader("other run"), -1)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{arts[0].ID, arts[2].ID, oa.ID, 999} {
		if _, _, err := f.DownloadArtifact(ctx, job, id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("artifact %d: %v", id, err)
		}
	}

	// what is missing fails the job with a reason
	for want, d := range map[string]ci.Download{
		`has no artifact "nope"`: {Job: "build", Artifacts: []string{"nope"}},
		"no job \"build\"":       {Job: "build", Matrix: map[string]string{"os": "bsd"}},
		"has no artifacts":       {Job: "lint"},
	} {
		s := ci.JobSpec{Needs: []string{"build", "lint"}, Downloads: []ci.Download{d}}
		if d.Job == "lint" {
			// lint's artifacts are gone
			if err := f.Store.DeleteJobArtifacts(ctx, js[2].ID); err != nil {
				t.Fatal(err)
			}
		}
		_, err := f.JobDownloads(ctx, job, &s)
		if !errors.Is(err, ErrArtifactUnavailable) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}
