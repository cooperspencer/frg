package webui

import (
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
)

func TestDayCharts(t *testing.T) {
	took := int64(200)
	days := []forge.DayStats{{Date: "2026-11-25", Cancelled: 1}, {Date: "2026-11-26", Passed: 9, Failed: 3, Median: &took}}
	c := runChart(days)
	if c.Base != 90 || c.Height != 120 || c.First != "Nov 25" || c.Last != "Nov 26" || c.Most != "most in a day: 9 passed, 3 failed" {
		t.Errorf("runs: %+v", c)
	}
	if d := c.Days[0]; d.Up != "" || d.Down != "" || d.Title != "Nov 25: 0 passed, 0 failed, 1 cancelled" {
		t.Errorf("a day without results: %+v", d)
	}
	// 90 up and 30 down from the line, in the middle of the second half
	if d := c.Days[1]; d.X != 450 || d.Up != "M663.0 90.0v-86.0q0 -4.0 4.0 -4.0h16.0q4.0 0 4.0 4.0v86.0z" ||
		d.Down != "M663.0 90.0v26.0q0 4.0 4.0 4.0h16.0q4.0 0 4.0 -4.0v-26.0z" || d.Title != "Nov 26: 9 passed, 3 failed · median 3m20s" {
		t.Errorf("a day with results: %+v", d)
	}
	if c := runChart([]forge.DayStats{{Date: "2026-11-26", Passed: 1}}); c.Height != maxUnit {
		t.Errorf("a single run is %g high", c.Height)
	}
	if c := durationChart(days); c == nil || c.Days[0].Up != "" || c.Days[1].Up == "" || c.Most != "longest: 3m20s" {
		t.Errorf("durations: %+v", c)
	}
	if c := durationChart(days[:1]); c != nil {
		t.Errorf("a chart without durations: %+v", c)
	}
}
