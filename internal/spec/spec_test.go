package spec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// The same corpus is judged by the in-container checker in the e2e tests.
func TestCorpus(t *testing.T) {
	fs, _ := filepath.Glob("../../test/corpus/*.yaml")
	if len(fs) < 25 {
		t.Fatalf("corpus too small: %d", len(fs))
	}
	for _, f := range fs {
		b, _ := os.ReadFile(f)
		_, iss := Parse(b, DefaultLimits(), nil, now)
		want, _, _ := strings.Cut(strings.TrimSuffix(filepath.Base(f), ".yaml"), ".")
		got := "OK"
		if len(iss) > 0 {
			got = iss[0].Code
		}
		if got != want {
			t.Errorf("%s: got %s %v", filepath.Base(f), got, iss)
		}
	}
}

func one(t *testing.T, sched string) *Schedule {
	t.Helper()
	l := DefaultLimits()
	l.MinInterval = Dur(time.Second)
	f, iss := Parse([]byte("version: 2\nschedules:\n  - {id: abc, name: n, prompt: p, schedule: {"+sched+"}}\n"), l, nil, now)
	if len(iss) > 0 {
		t.Fatal(iss)
	}
	return f.Schedules[0]
}

func TestNext(t *testing.T) {
	ts := func(s string) time.Time { x, _ := time.Parse(time.RFC3339, s); return x }
	for _, c := range []struct{ sched, after, want string }{
		{`cron: "0 9 * * *", timezone: Asia/Taipei`, "2026-12-25T00:59:59Z", "2026-12-25T01:00:00Z"},
		{`cron: "0 9 * * *", timezone: Asia/Taipei`, "2026-12-25T01:00:00Z", "2026-12-26T01:00:00Z"},
		{`cron: "0 0 29 2 *", timezone: UTC`, "2026-12-25T00:00:00Z", "2028-02-29T00:00:00Z"},
		{`cron: "0 9 * * *", timezone: America/New_York`, "2027-03-13T15:00:00Z", "2027-03-14T13:00:00Z"}, // DST starts
		{`every: 7m, start_at: "2026-12-25T12:00:00Z"`, "2026-12-25T11:00:00Z", "2026-12-25T12:00:00Z"},
		{`every: 7m, start_at: "2026-12-25T12:00:00Z"`, "2026-12-25T12:00:00Z", "2026-12-25T12:07:00Z"},
		{`every: 1h, stop_at: "2026-12-25T14:00:00Z"`, "2026-12-25T13:00:00Z", ""},
		{`cron: "0 * * * *", timezone: UTC, start_at: "2026-12-26T00:00:00Z"`, "2026-12-25T13:00:00Z", "2026-12-26T00:00:00Z"},
	} {
		got := one(t, c.sched).Next(ts(c.after), now)
		if c.want == "" && got.IsZero() {
			continue
		}
		if !got.Equal(ts(c.want)) {
			t.Errorf("%s after %s: got %s want %s", c.sched, c.after, got.UTC(), c.want)
		}
	}
}

func TestLatestDueMatchesNext(t *testing.T) {
	for _, sc := range []string{`every: 7m`, `cron: "*/5 * * * *"`, `every: 11s, stop_at: "2026-12-25T13:00:00Z"`} {
		s := one(t, sc)
		for d := time.Minute; d < 5*time.Hour; d += 13 * time.Minute {
			var last time.Time
			n := 0
			for x := s.Next(now, now); !x.IsZero() && !x.After(now.Add(d)); x = s.Next(x, now) {
				last, n = x, n+1
			}
			if g, k := s.LatestDue(now, now.Add(d), now); !g.Equal(last) || k != n {
				t.Fatalf("%s +%s: got %v/%d want %v/%d", sc, d, g, k, last, n)
			}
		}
	}
}

func TestErrorsNeverEchoContent(t *testing.T) {
	_, iss := Parse([]byte("root:x:0:0:SECRET\n\tbad: [\n"), DefaultLimits(), nil, now)
	for _, i := range iss {
		if strings.Contains(i.Message, "SECRET") {
			t.Fatal(i)
		}
	}
}

func FuzzParse(f *testing.F) {
	fs, _ := filepath.Glob("../../test/corpus/*.yaml")
	for _, p := range fs {
		b, _ := os.ReadFile(p)
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) { Parse(b, DefaultLimits(), nil, now) })
}

func TestExtremeTimes(t *testing.T) {
	now := time.Date(2027, 9, 1, 0, 0, 0, 0, time.UTC)
	try := func(sched string, gap time.Duration) []Issue {
		l := DefaultLimits()
		l.MinInterval = Dur(gap)
		_, iss := Parse([]byte("version: 2\nschedules:\n  - {id: abc, name: n, prompt: p, schedule: {"+sched+"}}\n"), l, nil, now)
		return iss
	}
	for _, s := range []string{`every: 5m, start_at: "1734-07-12T00:10:00Z"`, `every: 2000000h`, `every: 5m, stop_at: "2300-01-01T00:00:00Z"`} {
		if len(try(s, time.Minute)) == 0 {
			t.Errorf("%s was accepted", s)
		}
	}
	// One gap is an hour shorter when the clocks change.
	if iss := try(`cron: "0 9 * * *", timezone: America/New_York`, 24*time.Hour); len(iss) > 0 {
		t.Error(iss)
	}
	if len(try(`cron: "0 9,10 * * *", timezone: America/New_York`, 24*time.Hour)) == 0 {
		t.Error("hourly gap was accepted")
	}
}
