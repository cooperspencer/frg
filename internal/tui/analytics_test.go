package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/forge"
)

func TestDayBars(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	passed, failed, took := dayBars([]forge.DayStats{{Passed: 8, Median: n(0)}, {}, {Passed: 1, Failed: 4, Median: n(80)}})
	if passed != "█·▁" || failed != "··▄" || took != "▁·█" {
		t.Errorf("%s %s %s", passed, failed, took)
	}
	days := make([]forge.DayStats, 90)
	days[1].Passed, days[89].Passed = 2, 1
	if passed, _, _ := dayBars(days); passed != "█"+strings.Repeat("·", 43)+"▄" {
		t.Errorf("two days to a character: %s", passed)
	}
}

func TestAnalyticsPage(t *testing.T) {
	_, _, p, _ := runPage(t)
	page := analyticsPage(p.ctx, p.repo).(*TextPage)
	page.SetSize(80, 30)
	for _, want := range []string{"last 30 days", "last 90 days", "last 7 days"} {
		if got := ansi.Strip(page.View()); !strings.Contains(got, want) || !strings.Contains(got, "No pipeline finished") {
			t.Errorf("no %q in\n%s", want, got)
		}
		if _, ok := page.handle("d"); !ok {
			t.Fatal("d isn't handled")
		}
		page.Update(refreshMsg{})
	}

	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	took := int64(83)
	stats := forge.RunStats{Runs: 4, Passed: 3, Failed: 1, Median: &took, P95: &took, Wait: &took, RunnerSeconds: 7260}
	out := ansi.Strip(renderAnalytics(st, &forge.PipelineAnalytics{Days: 7, Total: stats, Daily: make([]forge.DayStats, 7),
		Pipelines: []forge.PipelineStats{{Name: "ci\x1b[31m", RunStats: stats}},
		Jobs:      []forge.JobStats{{Pipeline: "ci", Name: strings.Repeat("long", 20), Attempts: 4, Failed: 1, Flaky: 1, Median: &took, RunnerSeconds: 60}}}))
	for _, want := range []string{"75%", "1m23s", "2h01m", "3 passed, 1 failed", "25%"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	for _, l := range strings.Split(out, "\n") {
		if ansi.StringWidth(l) > 80 {
			t.Errorf("wider than 80 columns: %q", l)
		}
	}
}
