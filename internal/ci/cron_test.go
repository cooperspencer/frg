package ci

import (
	"testing"
	"time"
)

func TestCron(t *testing.T) {
	t.Parallel()

	at := func(s string) time.Time {
		tm, err := time.Parse("2006-01-02 15:04 Mon", s)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	cases := []struct {
		expr string
		when string
		want bool
	}{
		{"0 18 * * *", "2026-11-25 18:00 Wed", true},
		{"0 18 * * *", "2026-11-25 18:01 Wed", false},
		{"0 18 * * *", "2026-11-25 17:00 Wed", false},
		{"*/15 * * * *", "2026-11-25 10:45 Wed", true},
		{"*/15 * * * *", "2026-11-25 10:46 Wed", false},
		{"5/20 * * * *", "2026-11-25 10:25 Wed", true},
		{"0 9-17/4 * * *", "2026-11-25 13:00 Wed", true},
		{"0 9-17/4 * * *", "2026-11-25 15:00 Wed", false},
		{"30 2 * * mon-fri", "2026-11-28 02:30 Sat", false},
		{"30 2 * * mon-fri", "2026-11-27 02:30 Fri", true},
		{"0 0 * * 7", "2026-11-29 00:00 Sun", true},
		{"0 0 1 jan,jul *", "2026-07-01 00:00 Wed", true},
		// dom and dow both restricted: either matches
		{"0 0 13 * fri", "2026-12-13 00:00 Sun", true},
		{"0 0 13 * fri", "2026-11-20 00:00 Fri", true},
		{"0 0 13 * fri", "2026-11-14 00:00 Sat", false},
		{"@daily", "2026-11-25 00:00 Wed", true},
		{"@hourly", "2026-11-25 07:00 Wed", true},
		{"@weekly", "2026-11-29 00:00 Sun", true},
	}
	for _, c := range cases {
		cr, err := ParseCron(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		if got := cr.Matches(at(c.when)); got != c.want {
			t.Errorf("%q at %s = %v, want %v", c.expr, c.when, got, c.want)
		}
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "*/0 * * * *", "a * * * *", "5-1 * * * *", "@sometimes"} {
		if _, err := ParseCron(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestSchedulePipeline(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
on:
  push: {branches: [main]}
  schedule:
    - cron: "0 18 * * *"
      timezone: Europe/Vienna
    - "30 6 * * 1"
jobs:
  a: {image: alpine, steps: [true]}
`))
	if err != nil {
		t.Fatal(err)
	}
	vienna, _ := time.LoadLocation("Europe/Vienna")
	if !p.DueAt(time.Date(2026, 11, 25, 18, 0, 30, 0, vienna)) {
		t.Error("not due at 18:00 Vienna")
	}
	if p.DueAt(time.Date(2026, 11, 25, 18, 0, 0, 0, time.UTC)) {
		t.Error("due at 18:00 UTC (timezone ignored)")
	}
	if !p.DueAt(time.Date(2026, 11, 30, 6, 30, 0, 0, time.UTC)) {
		t.Error("scalar entry (UTC) not due")
	}
	if !p.Matches(Event{Kind: "schedule"}) {
		t.Error("schedule event does not match")
	}
	// Pipelines without on: run for push/PR/manual, never on a schedule.
	q, _ := Parse([]byte("jobs:\n  a: {image: alpine, steps: [true]}\n"))
	if q.Matches(Event{Kind: "schedule"}) || q.DueAt(time.Now()) {
		t.Error("pipeline without schedule matched")
	}
	for _, bad := range []string{
		"on: {schedule: [\"61 * * * *\"]}\njobs: {a: {image: alpine, steps: [true]}}",
		"on: {schedule: [{cron: \"@daily\", timezone: Mars/Olympus}]}\njobs: {a: {image: alpine, steps: [true]}}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// TestCronNext compares Next against minute-by-minute matching across daylight
// saving changes, fractional-hour offsets, leap-year gaps, and impossible dates.
func TestCronNext(t *testing.T) {
	t.Parallel()

	exprs := []string{"* * * * *", "*/15 * * * *", "0 18 * * *", "30 2 * * *", "0 0 29 2 *", "0 9 * * mon-fri",
		"5 4 13 * fri", "0 0 1 * *", "59 23 31 12 *", "0 */6 * * 0", "@hourly"}
	zones := []string{"UTC", "Europe/Vienna", "America/New_York", "Asia/Kolkata", "Asia/Kathmandu"}
	starts := []time.Time{
		time.Date(2026, 3, 28, 22, 17, 30, 0, time.UTC), // before spring DST in Europe
		time.Date(2026, 10, 24, 23, 59, 59, 0, time.UTC),
		time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC), // autumn DST in New York
		time.Date(2027, 2, 27, 12, 0, 0, 0, time.UTC),
	}
	for _, expr := range exprs {
		c, err := ParseCron(expr)
		if err != nil {
			t.Fatal(err)
		}
		for _, zone := range zones {
			loc, err := time.LoadLocation(zone)
			if err != nil {
				t.Skip(err)
			}
			for _, start := range starts {
				start := start.In(loc)
				want := time.Time{}
				m := start.Truncate(time.Minute).Add(time.Minute)
				for limit := m.Add(2 * 366 * 24 * time.Hour); m.Before(limit); m = m.Add(time.Minute) {
					if c.Matches(m.In(loc)) {
						want = m
						break
					}
				}
				if want.IsZero() {
					continue
				}
				if got := c.Next(start); !got.Equal(want) {
					t.Errorf("%q in %s after %s: Next %s, want %s", expr, zone, start, got, want)
				}
			}
		}
	}

	for _, tc := range []struct{ cron, zone, at, want string }{
		{"@daily", "Asia/Kathmandu", "2026-01-01T10:00:00Z", "2026-01-01T18:15:00Z"},
		{"30 2 * * *", "Europe/Vienna", "2026-03-28T04:30:00Z", "2026-03-30T00:30:00Z"}, // missing hour
		{"30 2 * * *", "Europe/Vienna", "2026-10-25T00:30:00Z", "2026-10-25T01:30:00Z"}, // repeated hour
		{"0 0 29 feb *", "", "2096-02-29T00:00:00Z", "2104-02-29T00:00:00Z"},            // 8-year leap gap
		{"0 0 30 feb *", "", "2026-12-01T00:00:00Z", "0001-01-01T00:00:00Z"},
		{"0 0 31 feb *", "", "2026-12-01T00:00:00Z", "0001-01-01T00:00:00Z"},
	} {
		s, err := NewSchedule(tc.cron, tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse(time.RFC3339, tc.at)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Next(at).UTC().Format(time.RFC3339); got != tc.want {
			t.Errorf("%+v: Next %s, want %s", tc, got, tc.want)
		}
	}
}
