package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// analyticsDays are the periods that "d" goes through.
var analyticsDays = []int{7, 30, 90}

// analyticsPage shows how the pipelines of a repository did lately.
func analyticsPage(ctx *Ctx, r *store.Repo) Page {
	t := NewTextPage(ctx, "analytics", "")
	days := forge.DefaultAnalyticsDays
	t.reload = func() string {
		a, err := ctx.F.PipelineAnalytics(ctx.Ctx, ctx.User, r, forge.AnalyticsQuery{Days: days})
		if err != nil {
			return ctx.St.Error.Render(SanitizeLine(err.Error()))
		}
		return renderAnalytics(ctx.St, a)
	}
	t.content = t.reload()
	t.keys = []Key{{"d", "7, 30 or 90 days"}}
	t.handle = func(k string) (tea.Cmd, bool) {
		if k != "d" {
			return nil, false
		}
		next := analyticsDays[0]
		for _, d := range analyticsDays {
			if d > days {
				next = d
				break
			}
		}
		days = next
		return refreshCmd, true
	}
	return t
}

func renderAnalytics(st *Styles, a *forge.PipelineAnalytics) string {
	var b strings.Builder
	line := func(s string) { b.WriteString(" " + s + "\n") }
	line(st.Title.Render(fmt.Sprintf("Pipelines of the last %d days", a.Days)))
	b.WriteString("\n")
	if a.Total.Runs == 0 {
		line(st.Subtle.Render("No pipeline finished in that time."))
		return b.String()
	}
	t := a.Total
	fact := func(name, value, more string) {
		line(st.Subtle.Render(pad(name, 16)) + st.Bold.Render(value) + st.Faint.Render(more))
	}
	fact("Success rate", t.SuccessRate(), "")
	fact("Finished runs", fmt.Sprint(t.Runs), fmt.Sprintf("  %d passed, %d failed, %d cancelled", t.Passed, t.Failed, t.Cancelled))
	fact("Median duration", forge.SecondsText(t.Median), "  95% within "+forge.SecondsText(t.P95))
	fact("Median wait", forge.SecondsText(t.Wait), "  until the first job starts")
	fact("Runner time", forge.SecondsText(&t.RunnerSeconds), "")
	if a.Truncated {
		line(st.StatusRun.Render(fmt.Sprintf("Only the newest %d runs count, back to %s.", t.Runs, a.Since.Format("Jan 2 15:04"))))
	}

	b.WriteString("\n")
	passed, failed, took := dayBars(a.Daily)
	line(st.Subtle.Render(pad("Passed", 9)) + st.StatusOK.Render(passed))
	line(st.Subtle.Render(pad("Failed", 9)) + st.StatusFail.Render(failed))
	line(st.Subtle.Render(pad("Duration", 9)) + st.Accent.Render(took))
	first, last := a.Daily[0].Date, a.Daily[len(a.Daily)-1].Date
	line(strings.Repeat(" ", 9) + st.Faint.Render(first+" to "+last))

	// name takes what is left of 80 columns
	table := func(head string, cols ...string) {
		b.WriteString("\n")
		row := pad(head, 30)
		for _, c := range cols {
			row += fmt.Sprintf("%9s", c)
		}
		line(st.ColHeader.Render(row))
	}
	row := func(name string, cols ...string) {
		s := pad(SanitizeLine(name), 30)
		for _, c := range cols {
			s += strings.Repeat(" ", max(9-ansi.StringWidth(c), 1)) + c
		}
		line(s)
	}
	table("PIPELINE", "RUNS", "SUCCESS", "MEDIAN", "95%", "RUNNERS")
	for _, p := range a.Pipelines {
		row(p.Name, fmt.Sprint(p.Runs), p.SuccessRate(), forge.SecondsText(p.Median), forge.SecondsText(p.P95), forge.SecondsText(&p.RunnerSeconds))
	}
	if len(a.Jobs) > 0 {
		table("JOB", "FAILED", "FLAKY", "MEDIAN", "95%", "RUNNERS")
	}
	for _, j := range a.Jobs {
		fails, flaky := "0", "0"
		if j.Failed > 0 {
			fails = st.StatusFail.Render(j.FailureRate())
		}
		if j.Flaky > 0 {
			flaky = st.StatusRun.Render(fmt.Sprint(j.Flaky))
		}
		row(j.Pipeline+" / "+j.Name, fails, flaky, forge.SecondsText(j.Median), forge.SecondsText(j.P95), forge.SecondsText(&j.RunnerSeconds))
	}
	b.WriteString("\n")
	line(st.Faint.Render("Durations are of passed runs, without those that waited for a person."))
	line(st.Faint.Render("FLAKY counts the runs in which a job both failed and passed."))
	return b.String()
}

// pad fills or cuts s to w cells.
func pad(s string, w int) string {
	return lipgloss.NewStyle().Width(w).Render(ansi.Truncate(s, w-1, "…"))
}

// dayBars draws the days as characters, several days to one if they would take
// more than maxDayBars. Passed and failed runs have the same scale.
func dayBars(days []forge.DayStats) (passed, failed, took string) {
	const maxDayBars = 60
	per := (len(days) + maxDayBars - 1) / maxDayBars
	var p, f, d []int64
	for i, x := range days {
		if i%per == 0 {
			p, f, d = append(p, 0), append(f, 0), append(d, 0)
		}
		n := len(p) - 1
		p[n] += int64(x.Passed)
		f[n] += int64(x.Failed)
		if x.Median != nil {
			d[n] = max(d[n], *x.Median, 1)
		}
	}
	most := int64(0)
	for i := range p {
		most = max(most, p[i], f[i])
	}
	longest := int64(0)
	for _, v := range d {
		longest = max(longest, v)
	}
	return bars(p, most), bars(f, most), bars(d, longest)
}

func bars(vs []int64, most int64) string {
	const levels = "▁▂▃▄▅▆▇█"
	var b strings.Builder
	for _, v := range vs {
		if v == 0 {
			b.WriteString("·")
			continue
		}
		b.WriteRune([]rune(levels)[(v*8+most-1)/most-1])
	}
	return b.String()
}
