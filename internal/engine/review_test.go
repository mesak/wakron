package engine

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"wakron/internal/spec"
	"wakron/internal/store"
)

func failing(AgentCfg, *store.Run, []string, string) Outcome { return Outcome{Kind: "exited", Exit: 1} }

func (s *sim) st(id string) string {
	s.t.Helper()
	a := s.agents["a00"]
	return s.Engine.state(a, a.active.Get(id))
}

func (s *sim) timezone(tz string) {
	s.t.Helper()
	c := *s.cfg
	c.Agents = append([]AgentCfg{}, s.cfg.Agents...)
	c.Agents[0].Timezone, c.Agents[0].Limits.Timezone = tz, tz
	if err := s.Reload(&c); err != nil {
		s.t.Fatal(err)
	}
	s.cfg = &c
}

// ---- a new default time zone -------------------------------------------------

func TestBreakerAfterNewTimezone(t *testing.T) {
	for _, restart := range []bool{false, true} {
		s := newSim(t, 1, nil)
		s.write("a00", job("job", `every: 1m`))
		s.timezone("Asia/Tokyo")
		if restart {
			s.restart()
		}
		s.x.f = failing
		s.run(time.Hour, time.Second)
		s.want(`status='failure'`, 3)
		if s.st("job") != "tripped" {
			t.Error(s.st("job"))
		}
		// Editing something else is no repair, and does not move the interval.
		anchor := s.agents["a00"].states["job"].Anchor
		s.write("a00", job("job", `every: 1m`)+job("other", `every: 1h`))
		if s.st("job") != "tripped" || s.agents["a00"].states["job"].Anchor != anchor {
			t.Error("editing another schedule changed this one")
		}
		s.write("a00", strings.Replace(job("job", `every: 1m`), "prompt: p", "prompt: q", 1))
		if s.st("job") != "active" {
			t.Error("an edit of the schedule itself must give it another chance")
		}
	}
}

// ---- cancelling --------------------------------------------------------------

func TestCancelAsTheGuardEnds(t *testing.T) {
	outs := map[string]Outcome{"says yes": {Kind: "exited"}, "fails": {Kind: "exited", Exit: 1}, "container gone": {Kind: "unavailable"}, "stopped": {Kind: "cancelled"}, "restarted": {Kind: "interrupted"}}
	for name, o := range outs {
		for _, trigger := range []string{`at: "2027-01-01T00:00:10Z", catchup: latest`, `on: ping`} {
			t.Run(name+" "+trigger[:2], func(t *testing.T) {
				s := newSim(t, 1, nil)
				s.x.f = func(_ AgentCfg, r *store.Run, cmd []string, _ string) Outcome {
					if cmd[0] != "g" {
						t.Error("the agent was started")
						return Outcome{Kind: "exited"}
					}
					s.must("run.cancel", Params{RunID: r.RunID})
					return o
				}
				s.write("a00", "  - {id: job, name: n, prompt: p, guard: {command: [g]}, schedule: {"+trigger+"}}\n")
				if trigger[:2] == "on" {
					s.emit()
				}
				s.run(20*time.Minute, time.Second)
				s.want(`status='cancelled' AND reason='by_request' AND woke=0`, 1)
				s.want(`1=1`, 1)
				if s.live != 0 {
					t.Errorf("live=%d", s.live)
				}
			})
		}
	}
}

// stubborn cancels while a start is being prepared.
type stubborn struct {
	*fake
	cancel func(*store.Run)
}

func (x *stubborn) Do(ctx context.Context, a AgentCfg, r *store.Run, cmd []string, in string, d time.Time, set func(string, string) error) Outcome {
	x.cancel(r)
	return x.fake.Do(ctx, a, r, cmd, in, d, set)
}

func TestCancelWhileTheStartIsPrepared(t *testing.T) {
	s := newSim(t, 1, nil)
	s.ex = &stubborn{s.x, func(r *store.Run) { s.must("run.cancel", Params{RunID: r.RunID}) }}
	s.write("a00", job("job", `at: "2027-01-01T00:00:10Z"`))
	s.run(5*time.Minute, time.Second)
	s.want(`status='cancelled' AND woke=0`, 1)
	if len(s.x.calls) != 0 {
		t.Error("started after it was cancelled")
	}
}

func TestCancelSurvivesARestart(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", "  - {id: job, name: n, prompt: p, guard: {command: [g]}, schedule: {at: \"2027-01-01T00:00:10Z\"}}\n")
	s.x.f = func(_ AgentCfg, r *store.Run, _ []string, _ string) Outcome {
		s.must("run.cancel", Params{RunID: r.RunID})
		return Outcome{Kind: "shutdown"} // the scheduler stops here
	}
	s.run(15*time.Second, time.Second)
	s.want(`status='running' AND phase='guard'`, 1)
	n := len(s.x.calls)
	s.x.f = nil
	s.restart()
	s.run(time.Minute, time.Second)
	s.want(`status='cancelled'`, 1)
	if len(s.x.calls) != n {
		t.Error("ran again after the restart")
	}
}

// ---- catching up when the container was down ----------------------------------

func TestCatchUpAfterContainerOutage(t *testing.T) {
	day := func(h, m int) time.Time { return time.Date(2027, 1, 1, h, m, 0, 0, time.UTC) }
	for _, c := range []struct {
		sched string
		down  time.Duration
		want  int
	}{
		{`at: "2027-01-01T08:00:00Z", catchup: latest`, 10 * time.Minute, 1},
		{`cron: "0 8 * * *", catchup: latest`, 10 * time.Minute, 1},
		{`cron: "0 8 * * *", catchup: latest, catchup_window: 6h`, 5 * time.Hour, 1},
		{`cron: "0 8 * * *", catchup: latest`, 2 * time.Hour, 0}, // the window is 1h
		{`cron: "0 8 * * *"`, 10 * time.Minute, 0},
		{`at: "2027-01-01T08:00:00Z"`, 10 * time.Minute, 0},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprint(c.sched, c.down, restart), func(t *testing.T) {
				s := newSim(t, 1, nil)
				s.write("a00", job("job", c.sched))
				s.x.f = gone
				s.now = day(7, 59)
				s.run(time.Minute+c.down, time.Second)
				if restart {
					s.restart()
				}
				s.x.f = nil
				s.run(6*time.Minute, time.Second)
				s.want(`status='success' AND trigger='catchup' AND scheduled_for=`+fmt.Sprint(day(8, 0).UnixMilli()), c.want)
				s.run(8*time.Hour, 10*time.Second)
				s.want(`status='success'`, c.want)
				s.want(`counts_failure=1`, 0)
				if n := s.count(`status='failure'`); n > 80 {
					t.Errorf("%d attempts", n)
				}
				if strings.HasPrefix(c.sched, "at") && s.st("job") != "completed" {
					t.Error(s.st("job"))
				}
			})
		}
	}
}

func TestCatchUpOnlyTheLatestSlot(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `cron: "0 * * * *", catchup: latest, catchup_window: 6h`))
	s.x.f = gone
	s.run(3*time.Hour+30*time.Minute, time.Second)
	s.x.f = nil
	s.run(20*time.Minute, time.Second)
	s.want(`status='success'`, 1)
	s.want(`status='success' AND scheduled_for=`+fmt.Sprint(time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC).UnixMilli()), 1)
	s.run(time.Hour, time.Second)
	s.want(`status='success'`, 2)
}

func TestNoCatchUpAfter(t *testing.T) {
	const y = `cron: "0 8 * * *", catchup: latest, catchup_window: 6h`
	for name, f := range map[string]func(*sim){
		"a pause": func(s *sim) { s.must("agent.pause", Params{}); s.must("agent.resume", Params{}) },
		"its pause": func(s *sim) {
			s.must("schedule.pause", Params{Schedule: "job"})
			s.must("schedule.resume", Params{Schedule: "job"})
		},
		"a new time":  func(s *sim) { s.write("a00", job("job", strings.Replace(y, "0 8", "0 9", 1))) },
		"catchup off": func(s *sim) { s.write("a00", job("job", `cron: "0 8 * * *"`)) },
		"a delete":    func(s *sim) { s.write("a00", job("other", `every: 24h`)); s.write("a00", job("job", y)) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, 1, nil)
			s.write("a00", job("job", y))
			s.x.f = gone
			s.now = time.Date(2027, 1, 1, 7, 59, 0, 0, time.UTC)
			s.run(5*time.Minute, time.Second)
			f(s)
			s.x.f = nil
			s.run(30*time.Minute, time.Second)
			s.want(`status='success'`, 0)
		})
	}
}

// The agent was reached: whatever happened then, the slot is used up.
func TestNoCatchUpOnceTheAgentRan(t *testing.T) {
	for _, o := range []Outcome{{Kind: "exited", Exit: 1}, {Kind: "interrupted"}, {Kind: "timeout"}} {
		s := newSim(t, 1, nil)
		s.write("a00", job("job", `at: "2027-01-01T00:01:00Z", catchup: latest`))
		s.x.f = func(AgentCfg, *store.Run, []string, string) Outcome { return o }
		s.run(time.Hour, time.Second)
		s.want(`1=1`, 1)
	}
}

func TestCatchUpKeepsTheDailyLimit(t *testing.T) {
	s := newSim(t, 1, func(l *spec.Limits) { l.MaxRunsPerDay = 1 })
	s.write("a00", job("first", `at: "2027-01-01T00:02:00Z"`)+job("job", `at: "2027-01-01T00:01:00Z", catchup: latest`))
	s.x.f = func(_ AgentCfg, r *store.Run, _ []string, _ string) Outcome {
		if r.Schedule == "job" {
			return Outcome{Kind: "unavailable"}
		}
		return Outcome{Kind: "exited"}
	}
	s.run(2*time.Minute, time.Second)
	s.x.f = nil
	s.run(30*time.Minute, time.Second)
	s.want(`woke=1`, 1)
	s.want(`schedule='job' AND reason='daily_limit'`, 1)
}

// ---- waiting events and removed schedules --------------------------------------

// Payloads are only read once the agent is about to be woken.
func TestWaitingEventsAreNotRead(t *testing.T) {
	for _, sched := range []string{`on: ping`, `on: ping, debounce: 1h`} {
		s := newSim(t, 1, func(l *spec.Limits) { l.MaxRunsPerDay = 1 })
		s.write("a00", job("job", sched)+job("first", `every: 1s`))
		s.run(3*time.Second, time.Second) // the daily limit is used up
		s.emit()
		// Reading this row as an event fails, counting it does not.
		if _, err := s.db.Exec(`UPDATE events SET payload=NULL`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Pending("a00", "job", "ping", eventBytes); err == nil {
			t.Fatal("the trap does not work")
		}
		var out bytes.Buffer // a failed read is only logged
		log.SetOutput(&out)
		s.run(time.Minute, time.Second)
		log.SetOutput(os.Stderr)
		if strings.Contains(out.String(), "store:") {
			t.Errorf("%s: read before it was needed", sched)
		}
		if n, _, _, err := s.db.Waiting("a00", "job", "ping"); n != 1 || err != nil {
			t.Errorf("%d waiting, %v", n, err)
		}
	}
}

func TestRemovedSchedulesAreForgotten(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("held", `every: 1h`)+job("evt", `on: ping`))
	s.must("schedule.pause", Params{Schedule: "held"})
	s.emit()
	for g := range 40 {
		y := ""
		for i := range 30 {
			y += job(fmt.Sprintf("job%d-%d", g, i), `every: 1h`)
		}
		s.write("a00", y)
	}
	check := func() {
		t.Helper()
		sts := s.agents["a00"].states
		if n := s.db.Count(`SELECT count(*) FROM schedules`); n != len(sts) || n != 30+keepRemoved+1 {
			t.Errorf("%d states stored, %d in memory", n, len(sts))
		}
		if sts["held"] == nil || sts["job38-0"] == nil || sts["job0-0"] != nil {
			t.Error("the wrong ones were forgotten")
		}
	}
	check()
	s.restart()
	check()
	s.write("a00", job("held", `every: 1h`))
	if s.st("held") != "paused" {
		t.Error("the pause is gone")
	}
}
