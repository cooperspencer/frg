package webui

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
)

// analyticsDays are the periods offered.
var analyticsDays = []int{7, 30, 90}

func (u *UI) analytics(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "runs", "Pipeline analytics")
	if err != nil {
		return err
	}
	q := r.URL.Query()
	days, err := strconv.Atoi(q.Get("days"))
	if err != nil || days < 1 || days > forge.MaxAnalyticsDays {
		days = forge.DefaultAnalyticsDays
	}
	a, err := u.F.PipelineAnalytics(r.Context(), viewer(r), p.Repo.Repo, forge.AnalyticsQuery{
		Days: days, Ref: strings.TrimSpace(q.Get("ref")), Pipeline: strings.TrimSpace(q.Get("pipeline"))})
	if err != nil {
		return err
	}
	at := func(days int, pipeline string) string {
		v := url.Values{"days": {strconv.Itoa(days)}}
		if a.Ref != "" {
			v.Set("ref", a.Ref)
		}
		if pipeline != "" {
			v.Set("pipeline", pipeline)
		}
		return "?" + v.Encode()
	}
	type period struct {
		Days    int
		Link    string
		Current bool
	}
	type pipeline struct {
		forge.PipelineStats
		Link string
	}
	data := struct {
		page
		A         *forge.PipelineAnalytics
		Periods   []period
		Pipelines []pipeline
		Runs      *dayChart
		Durations *dayChart
	}{page: p, A: a, Runs: runChart(a.Daily), Durations: durationChart(a.Daily)}
	for _, d := range analyticsDays {
		data.Periods = append(data.Periods, period{d, at(d, a.Pipeline), d == a.Days})
	}
	for _, x := range a.Pipelines {
		data.Pipelines = append(data.Pipelines, pipeline{x, at(a.Days, x.Name)})
	}
	return u.render(w, 200, "analytics", data)
}

// dayChart is a column per day, in units of its SVG, which is scaled to the
// width of the page.
type dayChart struct {
	Width, Height float64
	Base          float64 // the line that columns start from
	Days          []dayColumn
	First, Last   string
	Most          string // the scale, in words
}

// ViewBox leaves room for half the width of the line.
func (c *dayChart) ViewBox() string { return fmt.Sprintf("0 -1 %g %g", c.Width, c.Height+2) }

type dayColumn struct {
	X, Slot  float64 // the whole width of the day, to point at
	Up, Down string  // paths, "" = nothing
	Title    string
}

const (
	chartWidth  = 900
	chartHeight = 120
	maxUnit     = 30 // height of one run, at most: few runs make no towers
	maxColumn   = 24
)

// runChart shows passed runs above the line and failed ones below it, so that
// they differ in more than their colour.
func runChart(days []forge.DayStats) *dayChart {
	var passed, failed int
	for _, d := range days {
		passed, failed = max(passed, d.Passed), max(failed, d.Failed)
	}
	c := newDayChart(days)
	unit := min(chartHeight/float64(max(passed+failed, 1)), maxUnit)
	c.Base, c.Height = float64(passed)*unit, float64(passed+failed)*unit
	c.Most = fmt.Sprintf("most in a day: %d passed, %d failed", passed, failed)
	for i, d := range days {
		c.Days[i].Up = c.column(i, float64(d.Passed)*unit, -1)
		c.Days[i].Down = c.column(i, float64(d.Failed)*unit, 1)
	}
	return c
}

// durationChart shows the median duration of each day's passed runs.
func durationChart(days []forge.DayStats) *dayChart {
	var most *int64
	for _, d := range days {
		if d.Median != nil && (most == nil || *d.Median > *most) {
			most = d.Median
		}
	}
	if most == nil {
		return nil
	}
	c := newDayChart(days)
	c.Base, c.Height = chartHeight, chartHeight
	c.Most = "longest: " + forge.SecondsText(most)
	for i, d := range days {
		if d.Median != nil {
			c.Days[i].Up = c.column(i, max(chartHeight*float64(*d.Median)/float64(max(*most, 1)), 1), -1)
		}
	}
	return c
}

func newDayChart(days []forge.DayStats) *dayChart {
	c := &dayChart{Width: chartWidth, Days: make([]dayColumn, len(days))}
	slot := chartWidth / float64(len(days))
	for i, d := range days {
		date := shortDay(d.Date)
		title := fmt.Sprintf("%s: %d passed, %d failed", date, d.Passed, d.Failed)
		if d.Cancelled > 0 {
			title += fmt.Sprintf(", %d cancelled", d.Cancelled)
		}
		if d.Median != nil {
			title += " · median " + forge.SecondsText(d.Median)
		}
		c.Days[i] = dayColumn{X: float64(i) * slot, Slot: slot, Title: title}
	}
	c.First, c.Last = shortDay(days[0].Date), shortDay(days[len(days)-1].Date)
	return c
}

// column is a bar of height h from the line, up (-1) or down (1), with its
// far end rounded.
func (c *dayChart) column(i int, h, dir float64) string {
	if h <= 0 {
		return ""
	}
	slot := c.Days[i].Slot
	w := min(slot*0.8, maxColumn)
	r := min(4, w/2, h)
	x := c.Days[i].X + (slot-w)/2
	return fmt.Sprintf("M%.1f %.1fv%.1fq0 %.1f %.1f %.1fh%.1fq%.1f 0 %.1f %.1fv%.1fz",
		x, c.Base, dir*(h-r), dir*r, r, dir*r, w-2*r, r, r, -dir*r, -dir*(h-r))
}

func shortDay(date string) string {
	t, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return date
	}
	return t.Format("Jan 2")
}
