package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"wakron/internal/docker"
	"wakron/internal/spec"
	"wakron/internal/store"
)

func (s *sim) call(method string, p Params) error {
	p.Agent = "a00"
	_, err := s.Call(method, p, nil)
	return err
}

func (s *sim) must(method string, p Params) {
	s.t.Helper()
	if err := s.call(method, p); err != nil {
		s.t.Fatalf("%s: %v", method, err)
	}
}

func (s *sim) want(where string, n int) {
	s.t.Helper()
	if g := s.count(where); g != n {
		s.t.Errorf("%s: %d runs, want %d", where, g, n)
	}
}

func gone(AgentCfg, *store.Run, []string, string) Outcome { return Outcome{Kind: "unavailable"} }

// ---- a write fails ----------------------------------------------------------

func TestNothingStartsWithoutAStoredExecID(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `at: "2027-01-01T00:00:10Z"`))
	repair := s.fail(`INSERT ON runs WHEN NEW.exec_id<>''`)
	s.run(time.Minute, time.Second)
	if len(s.x.calls) != 0 {
		t.Fatalf("started without a stored exec ID: %v", s.x.calls)
	}
	repair()
	s.run(2*time.Minute, time.Second)
	s.restart()
	s.run(time.Minute, time.Second)
	if len(s.x.calls) != 1 {
		t.Fatalf("calls: %v", s.x.calls)
	}
	for id, n := range s.x.calls {
		if n != 1 {
			t.Errorf("%s ran %d times", id, n)
		}
	}
	s.want(`status='success'`, 1)
}

func TestFilesStayUntilTheOutcomeIsStored(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `every: 1m`))
	repair := s.fail(`INSERT ON runs WHEN NEW.status='success'`)
	s.run(90*time.Second, time.Second)
	if len(s.x.cleaned) != 0 {
		t.Fatal("the result was deleted before it was stored")
	}
	s.want(`status='running'`, 1)
	repair()
	s.run(2*time.Second, time.Second)
	s.want(`status='success'`, 1)
	if len(s.x.cleaned) != 1 {
		t.Errorf("cleaned %v", s.x.cleaned)
	}
	s.run(3*time.Minute, time.Second)
	s.want(`status='success'`, 4)
}

func TestPauseThatCannotBeStored(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `every: 1m`))
	repair := s.fail(`UPDATE ON agents`)
	if s.call("agent.pause", Params{}) == nil {
		t.Fatal("reported as done")
	}
	s.run(5*time.Minute, time.Second)
	s.want(`1=1`, 0) // held all the same
	repair()
	s.run(2*time.Second, time.Second)
	s.restart()
	if !s.agents["a00"].paused {
		t.Error("the pause was not stored later")
	}
	s.fail(`UPDATE ON agents`)
	if s.call("agent.resume", Params{}) == nil || !s.agents["a00"].paused {
		t.Error("a failed resume must change nothing")
	}
}

func TestVersionAndStatesAreStoredTogether(t *testing.T) {
	for _, when := range []string{`INSERT ON versions`, `INSERT ON schedules`} {
		for _, restart := range []bool{true, false} {
			t.Run(fmt.Sprint(when, restart), func(t *testing.T) {
				s := newSim(t, 1, nil)
				s.write("a00", job("old", `every: 1m`))
				repair := s.fail(when)
				s.must("file.put", Params{Expected: s.agents["a00"].activeSHA, Content: "version: 2\nschedules:\n" + job("new", `every: 1m`)})
				s.run(time.Minute, time.Second)
				a := s.agents["a00"]
				if a.active.Get("old") == nil || a.states["new"] != nil || len(a.issues) != 1 || a.issues[0].Code != "STORE_FAILED" {
					t.Fatalf("half applied: %v", a.issues)
				}
				if vs, _ := s.db.Versions("a00", 9); len(vs) != 1 {
					t.Fatalf("%d versions stored", len(vs))
				}
				repair()
				if restart {
					s.restart()
				}
				s.run(15*time.Second, time.Second)
				a = s.agents["a00"]
				if a.active.Get("new") == nil || len(a.issues) > 0 || a.states["new"].Anchor == 0 {
					t.Fatalf("not applied after the repair: %v", a.issues)
				}
				anchor := a.states["new"].Anchor
				s.restart()
				if g := s.agents["a00"].states["new"].Anchor; g != anchor {
					t.Errorf("anchor %d became %d", anchor, g)
				}
			})
		}
	}
}

func TestEventReachesAllSubscribersOrNone(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("one", `on: ping`)+job("two", `on: ping`))
	repair := s.fail(`INSERT ON events WHEN NEW.schedule='two'`)
	if s.call("event.emit", Params{Event: "ping", EventID: "1"}) == nil || s.pendingEvents() != 0 {
		t.Fatalf("pending=%d after an error", s.pendingEvents())
	}
	repair()
	s.emit()
	s.run(2*time.Second, time.Second)
	s.want(`status='success'`, 2)
}

func TestFullEventQueue(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("one", `on: ping`)+job("two", `on: ping, debounce: 1h`))
	s.must("agent.pause", Params{})
	for i := range maxPending {
		s.must("event.emit", Params{Event: "ping", EventID: fmt.Sprint(i)})
	}
	s.must("event.emit", Params{Event: "ping", EventID: "7"}) // a repeat needs no room
	err := s.call("event.emit", Params{Event: "ping", EventID: "one more"})
	if e, ok := err.(*Err); !ok || e.Code != "EVENT_QUEUE_FULL" || s.pendingEvents() != 2*maxPending {
		t.Errorf("%v, pending=%d", err, s.pendingEvents())
	}
}

// The same for one schedule: held at once, stored as soon as possible.
func TestSchedulePauseThatCannotBeStored(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `every: 10s`))
	repair := s.fail(`INSERT ON schedules WHEN NEW.data LIKE '%"paused":"by_human"%'`)
	if s.call("schedule.pause", Params{Schedule: "job"}) == nil {
		t.Fatal("reported as done")
	}
	s.run(time.Minute, time.Second)
	repair()
	s.run(2*time.Second, time.Second)
	s.restart()
	s.run(time.Minute, time.Second)
	s.want(`1=1`, 0)
	s.must("schedule.resume", Params{Schedule: "job"})
	s.run(20*time.Second, time.Second)
	s.want(`status='success'`, 2)
}

func TestCancelThatCannotBeStored(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `every: 1h`))
	v, err := s.Call("run.now", Params{Agent: "a00", Schedule: "job"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := v.(map[string]any)["run_id"].(string)
	repair := s.fail(`INSERT ON runs WHEN NEW.status='cancelled'`)
	for range 2 {
		if err := s.call("run.cancel", Params{RunID: id}); err == nil || err.(*Err).Code != "STORE_FAILED" {
			t.Fatalf("%v", err)
		}
	}
	repair()
	s.run(2*time.Second, time.Second)
	s.restart()
	s.run(time.Minute, time.Second)
	s.want(`status='cancelled'`, 1)
	if len(s.x.calls) != 0 {
		t.Error("ran after it was cancelled")
	}
}

// Without its wake-up on record a run would not count towards the daily limit.
func TestNoStartWithoutAStoredWakeUp(t *testing.T) {
	s := newSim(t, 1, func(l *spec.Limits) {
		l.MaxRunsPerDay = 1
		l.Lanes["default"] = spec.Lane{Slots: 2, MaxTimeout: l.Lanes["default"].MaxTimeout}
	})
	s.write("a00", job("one", `at: "2027-01-01T00:00:04Z"`)+job("two", `at: "2027-01-01T00:00:04Z"`))
	repair := s.fail(`INSERT ON runs WHEN NEW.woke=1 AND NEW.exec_id=''`)
	s.run(10*time.Second, time.Second)
	if len(s.x.calls) != 0 {
		t.Fatalf("started: %v", s.x.calls)
	}
	repair()
	s.run(time.Minute, time.Second)
	s.want(`status='success' AND woke=1`, 1)
	s.want(`reason='daily_limit'`, 1)
}

// breakSync lets SQLite commit while waiting for the disk fails.
func (s *sim) breakSync() func() {
	wal := filepath.Join(s.dir, "db-wal")
	s.db.Unsafe = false
	if err := os.Rename(wal, wal+".held"); err != nil {
		s.t.Fatal(err)
	}
	return func() { os.Rename(wal+".held", wal); s.db.Unsafe = true }
}

// A change that was made must not be reported, or treated, as if it was not.
func TestCommittedButNotSynced(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("mail", `on: ping`))
	a := s.agents["a00"]
	failed := func(method string, p Params) {
		t.Helper()
		if err := s.call(method, p); err == nil || err.(*Err).Code != "STORE_FAILED" || strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("%s: %v", method, err)
		}
	}
	s.must("agent.pause", Params{})
	repair := s.breakSync()
	failed("agent.resume", Params{})
	if s.db.Count(`SELECT paused FROM agents WHERE agent='a00'`) != 0 || a.paused {
		t.Error("memory and database disagree about the agent")
	}
	failed("schedule.pause", Params{Schedule: "mail"})
	failed("schedule.resume", Params{Schedule: "mail"})
	if sts, _ := s.db.SchedStates("a00"); sts["mail"].Paused != "" || a.states["mail"].Paused != "" {
		t.Error("memory and database disagree about the schedule")
	}
	failed("event.emit", Params{Event: "ping", EventID: "1"})
	s.write("a00", job("mail", `on: ping`)+job("new", `every: 1h`))
	if a.active.Get("new") == nil {
		t.Error("the stored version is not the active one")
	}
	s.run(5*time.Second, time.Second)
	if len(s.x.calls) != 0 {
		t.Fatal("started although its exec ID may be lost")
	}
	repair()
	s.must("event.emit", Params{Event: "ping", EventID: "1"}) // makes sure, and is not a second event
	s.run(time.Minute, time.Second)
	s.want(`schedule='mail' AND status='success'`, 1)
	s.restart()
	if s.agents["a00"].active.Get("new") == nil {
		t.Error("the version is gone")
	}
}

// A power cut may undo an outcome that is not on the disk; its files must still be there.
func TestFilesStayUntilTheOutcomeIsSynced(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `at: "2027-01-01T00:00:05Z"`))
	var repair func()
	s.x.f = func(AgentCfg, *store.Run, []string, string) Outcome {
		repair = s.breakSync()
		return Outcome{Kind: "exited"}
	}
	s.run(10*time.Second, time.Second)
	s.want(`status='success'`, 1)
	s.Recover() // must not remove them either
	if len(s.x.cleaned) != 0 {
		t.Fatalf("cleaned %v", s.x.cleaned)
	}
	repair()
	s.run(2*time.Second, time.Second)
	if len(s.x.cleaned) != 1 {
		t.Errorf("cleaned %v after the repair", s.x.cleaned)
	}
}

// ---- the container is away --------------------------------------------------

func TestOutageKeepsEventsAndLimit(t *testing.T) {
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprint("restart=", restart), func(t *testing.T) {
			s := newSim(t, 1, func(l *spec.Limits) { l.MaxRunsPerDay = 3 })
			s.write("a00", job("mail", `on: ping`)+job("tick", `every: 10m`))
			s.x.f = gone
			s.emit()
			s.run(time.Hour, time.Second)
			s.want(`woke=1`, 0)
			tries := s.count(`schedule='mail'`)
			if tries < 5 || tries > 20 || s.pendingEvents() != 1 {
				t.Fatalf("tries=%d pending=%d", tries, s.pendingEvents())
			}
			var got []string
			s.x.f = func(_ AgentCfg, r *store.Run, _ []string, in string) Outcome {
				if r.Schedule == "mail" {
					got = append(got, in)
				}
				return Outcome{Kind: "exited"}
			}
			s.must("event.emit", Params{Event: "ping", EventID: "2"})
			if restart {
				s.restart()
			}
			s.run(eventRetryMax+time.Second, time.Second)
			if len(got) != 1 || !strings.Contains(got[0], `"ID":"1"`) || !strings.Contains(got[0], `"ID":"2"`) || s.pendingEvents() != 0 {
				t.Errorf("delivered %q, pending=%d", got, s.pendingEvents())
			}
			s.run(time.Hour, time.Second)
			s.want(`woke=1`, 3)
		})
	}
}

// A guard that broke did not deliver anything either.
func TestBrokenGuardKeepsEvents(t *testing.T) {
	s := newSim(t, 1, nil)
	s.x.f = func(_ AgentCfg, _ *store.Run, cmd []string, _ string) Outcome {
		return Outcome{Kind: "exited", Exit: map[string]int{"bad": 1}[cmd[0]]}
	}
	g := `  - {id: job, name: n, prompt: p, schedule: {on: ping}, guard: {command: [%s]}}` + "\n"
	s.write("a00", fmt.Sprintf(g, "bad"))
	s.emit()
	s.run(time.Hour, time.Second)
	if s.views(s.agents["a00"])[0].State != "tripped" || s.pendingEvents() != 1 {
		t.Fatalf("state=%s pending=%d", s.views(s.agents["a00"])[0].State, s.pendingEvents())
	}
	s.write("a00", fmt.Sprintf(g, "good"))
	s.run(eventRetryMax, time.Second)
	s.want(`status='success'`, 1)
}

// A command that could not be started has not seen the event. It still trips the
// breaker, because waiting alone does not repair it.
func TestStartFailureKeepsEvents(t *testing.T) {
	s := newSim(t, 1, func(l *spec.Limits) { l.MaxRunsPerDay = 1 })
	s.write("a00", job("mail", `on: ping`))
	s.x.f = func(AgentCfg, *store.Run, []string, string) Outcome {
		return Outcome{Kind: "start_failed", Exit: 127, Detail: "no such file"}
	}
	s.emit()
	s.run(time.Hour, time.Second)
	s.want(`woke=1`, 0)
	s.want(`reason='start_failed'`, 3)
	if st := s.views(s.agents["a00"])[0].State; st != "tripped" || s.pendingEvents() != 1 {
		t.Fatalf("state=%s pending=%d", st, s.pendingEvents())
	}
	s.x.f = nil
	s.must("schedule.resume", Params{Schedule: "mail"})
	s.run(eventRetryMax, time.Second)
	s.want(`status='success'`, 1)
	if s.pendingEvents() != 0 {
		t.Error("not delivered")
	}
}

// The gap is kept between wake-ups. A try that woke nobody does not start one.
func TestOutageDoesNotStartAnEventGap(t *testing.T) {
	s := newSim(t, 1, func(l *spec.Limits) { l.MinEventGap = spec.Dur(time.Hour) })
	s.write("a00", job("mail", `on: ping`))
	s.x.f = gone
	s.emit()
	s.run(time.Second, time.Second)
	s.x.f = nil
	s.run(eventRetryMin+time.Second, time.Second)
	s.want(`status='success'`, 1)
	s.must("event.emit", Params{Event: "ping", EventID: "2"})
	s.run(50*time.Minute, time.Second)
	s.want(`status='success'`, 1)
	s.run(11*time.Minute, time.Second)
	s.want(`status='success'`, 2)
}

func TestOldEventsOfAnOpenRunStay(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("mail", `on: ping`))
	s.must("agent.pause", Params{})
	s.emit()
	s.now = s.now.AddDate(0, 0, 31)
	s.Tick()
	s.must("agent.resume", Params{})
	s.cfg.MaxConcurrent = 0 // the run with the event has to wait
	s.run(2*time.Hour, time.Second)
	s.want(`status='queued'`, 1)
	s.must("agent.pause", Params{})
	s.run(time.Second, time.Second)
	if s.pendingEvents() != 1 {
		t.Fatal("the event is gone")
	}
	s.cfg.MaxConcurrent = 1000
	s.must("agent.resume", Params{})
	s.run(time.Minute, time.Second)
	s.want(`status='success'`, 1)
	s.run(2*time.Hour, time.Second)
	if n := s.db.Count(`SELECT count(*) FROM events`); n != 0 {
		t.Errorf("%d delivered events were not removed", n)
	}
}

// ---- things change while a run waits ----------------------------------------

func TestQueuedRunFollowsTheNewRules(t *testing.T) {
	put := func(y string) func(*sim) { return func(s *sim) { s.write("a00", y) } }
	limit := func(f func(*spec.Limits)) func(*sim) {
		return func(s *sim) {
			c := *s.cfg
			c.Agents = append([]AgentCfg{}, c.Agents...)
			f(&c.Agents[0].Limits)
			if err := s.Reload(&c); err != nil {
				s.t.Fatal(err)
			}
			s.cfg = &c
		}
	}
	for want, change := range map[string]func(*sim){
		"paused":         func(s *sim) { s.must("schedule.pause", Params{Schedule: "job"}) },
		"removed":        put(job("other", `every: 1h`)),
		"disabled":       put("  - {id: job, name: n, prompt: p, enabled: false, schedule: {every: 1m}}\n"),
		"policy_blocked": limit(func(l *spec.Limits) { l.MinInterval = spec.Dur(time.Hour) }),
	} {
		t.Run(want, func(t *testing.T) {
			s := newSim(t, 1, nil)
			s.write("a00", job("job", `every: 1m`))
			s.cfg.MaxConcurrent = 0
			s.run(time.Minute, time.Second)
			s.want(`status='queued'`, 1)
			change(s)
			s.cfg.MaxConcurrent = 1000
			s.run(5*time.Minute, time.Second)
			s.want(`woke=1`, 0)
			s.want(`reason='`+want+`'`, 1)
		})
	}
}

func TestPauseWhileTheGuardRuns(t *testing.T) {
	for _, m := range []string{"agent", "schedule"} {
		s := newSim(t, 1, nil)
		s.x.f = func(_ AgentCfg, _ *store.Run, cmd []string, _ string) Outcome {
			if cmd[0] == "g" {
				s.must(m+".pause", Params{Schedule: "job"})
			}
			return Outcome{Kind: "exited"}
		}
		s.write("a00", `  - {id: job, name: n, prompt: p, schedule: {every: 1m}, guard: {command: [g]}}`+"\n")
		s.run(5*time.Minute, time.Second)
		s.want(`woke=1`, 0)
		s.want(`reason='paused'`, 1)
	}
}

// racing runs its hook where the real executor waits for Docker.
type racing struct {
	fake
	before func(cmd string)
	limit  time.Duration
}

func (x *racing) Do(ctx context.Context, a AgentCfg, r *store.Run, cmd []string, in string, d time.Time, set func(string, string) error) Outcome {
	x.before(cmd[0])
	x.limit = d.Sub(time.UnixMilli(r.WokeAt))
	return x.fake.Do(ctx, a, r, cmd, in, d, set)
}

// A pause that was confirmed before the command starts still holds it back.
func TestPauseWhileTheStartIsPrepared(t *testing.T) {
	for _, m := range []string{"agent", "schedule"} {
		for _, phase := range []string{"g", "main"} {
			t.Run(m+" "+phase, func(t *testing.T) {
				s := newSim(t, 1, nil)
				s.write("a00", `  - {id: job, name: n, prompt: p, schedule: {on: ping}, guard: {command: [g]}}`+"\n")
				x := &racing{fake: fake{calls: map[string]int{}}}
				x.before = func(cmd string) {
					if cmd == phase {
						s.must(m+".pause", Params{Schedule: "job"})
					}
				}
				s.ex = x
				s.emit()
				s.run(time.Minute, time.Second)
				for id := range x.calls {
					if strings.HasSuffix(id, "/"+phase) {
						t.Errorf("%s started after the pause", id)
					}
				}
				if s.pendingEvents() != 1 || s.count(`woke=1`) != 0 {
					t.Errorf("pending=%d", s.pendingEvents())
				}
				x.before = func(string) {}
				s.must(m+".resume", Params{Schedule: "job"})
				s.run(time.Minute, time.Second)
				s.want(`status='success'`, 1)
			})
		}
	}
}

func TestNewTimeLimitAppliesAfterTheGuard(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", `  - {id: job, name: n, prompt: p, schedule: {at: "2027-01-01T00:00:05Z"}, guard: {command: [g]}}`+"\n")
	x := &racing{fake: fake{calls: map[string]int{}}}
	x.before = func(cmd string) {
		if cmd == "g" {
			c := *s.cfg
			c.Agents = append([]AgentCfg{}, c.Agents...)
			c.Agents[0].Limits.Lanes = map[string]spec.Lane{"default": {Slots: 1, MaxTimeout: spec.Dur(2 * time.Minute)}}
			if err := s.Reload(&c); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.ex = x
	s.run(5*time.Second, time.Second)
	s.want(`status='success'`, 1)
	if x.limit != 2*time.Minute {
		t.Errorf("limit %v", x.limit)
	}
}

// Whatever is due after the moment of the resume still runs.
func TestSlotRightAfterResume(t *testing.T) {
	for _, m := range []string{"agent", "schedule", "reload"} {
		t.Run(m, func(t *testing.T) {
			s := newSim(t, 1, nil)
			s.write("a00", job("job", `at: "2027-01-01T00:00:05Z"`))
			loose := *s.cfg
			if m == "reload" {
				c := *s.cfg
				c.Agents = append([]AgentCfg{}, c.Agents...)
				c.Agents[0].Limits.Lanes = map[string]spec.Lane{"other": {Slots: 1, MaxTimeout: spec.Dur(time.Minute)}}
				if err := s.Reload(&c); err != nil {
					t.Fatal(err)
				}
			} else {
				s.must(m+".pause", Params{Schedule: "job"})
			}
			s.run(3*time.Second, 200*time.Millisecond)
			if st := s.views(s.agents["a00"])[0].State; st == "active" {
				t.Fatal("not held")
			}
			s.now = time.Date(2027, 1, 1, 0, 0, 4, 9e8, time.UTC)
			if m == "reload" {
				if err := s.Reload(&loose); err != nil {
					t.Fatal(err)
				}
			} else {
				s.must(m+".resume", Params{Schedule: "job"})
			}
			s.now = s.now.Add(200 * time.Millisecond)
			s.Tick()
			s.want(`status='success'`, 1)
		})
	}
}

// What was missed during a pause stays missed, even across a restart.
func TestPausedSlotsAreNotReplayed(t *testing.T) {
	for _, m := range []string{"agent", "schedule"} {
		for _, restart := range []bool{true, false} {
			t.Run(fmt.Sprint(m, restart), func(t *testing.T) {
				for _, sc := range []string{`at: "2027-01-01T00:00:20Z"`, `every: 10s, catchup: latest`} {
					s := newSim(t, 1, nil)
					s.write("a00", job("job", sc))
					s.must(m+".pause", Params{Schedule: "job"})
					s.run(35*time.Second, time.Second)
					if restart {
						s.db.Close()
						s.now = s.now.Add(5 * time.Minute)
						s.boot() // resumed before the first tick
					}
					s.must(m+".resume", Params{Schedule: "job"})
					s.run(time.Second, time.Second)
					s.want(`status='success'`, 0)
					s.want(`trigger='catchup'`, 0)
				}
			})
		}
	}
}

func TestNewTimeAfterPauseStillRuns(t *testing.T) {
	s := newSim(t, 1, nil)
	s.x.f = func(AgentCfg, *store.Run, []string, string) Outcome { return Outcome{Kind: "exited", Exit: 1} }
	s.write("a00", job("job", `every: 1m`))
	s.run(10*time.Minute, time.Second)
	if s.views(s.agents["a00"])[0].State != "tripped" {
		t.Fatal("not tripped")
	}
	s.x.f = nil
	s.write("a00", job("job", fmt.Sprintf("at: %q", s.now.Add(-5*time.Second).Format(time.RFC3339))))
	s.run(time.Second, time.Second)
	s.want(`status='success'`, 1)
}

func TestEventsFollowTheEventName(t *testing.T) {
	s := newSim(t, 1, nil)
	var got []string
	s.x.f = func(_ AgentCfg, _ *store.Run, _ []string, in string) Outcome {
		got = append(got, in)
		return Outcome{Kind: "exited"}
	}
	s.write("a00", job("job", `on: ping`))
	s.cfg.MaxConcurrent = 0 // one run with the event is already waiting
	s.emit()
	s.run(2*time.Second, time.Second)
	s.write("a00", job("job", `on: other`))
	s.cfg.MaxConcurrent = 1000
	s.run(time.Minute, time.Second)
	if len(got) != 0 || s.count(`reason='event_changed'`) != 1 {
		t.Fatalf("delivered %q to another subscription", got)
	}
	s.write("a00", job("job", `on: ping`))
	s.run(time.Minute, time.Second)
	if len(got) != 1 || s.pendingEvents() != 0 {
		t.Errorf("after changing back: %q", got)
	}
}

func TestEventGapStartsAtTheWakeUp(t *testing.T) {
	s := newSim(t, 1, nil)
	s.cfg.MaxConcurrent = 0
	s.write("a00", job("job", `on: ping`))
	s.emit()
	s.run(20*time.Second, time.Second)
	s.must("event.emit", Params{Event: "ping", EventID: "2"})
	s.cfg.MaxConcurrent = 1000
	s.run(time.Minute, time.Second)
	rs, _ := s.db.Runs(`woke=1 ORDER BY woke_at`)
	if len(rs) != 2 || rs[1].WokeAt-rs[0].WokeAt < 10000 {
		t.Errorf("%d wake-ups, too close", len(rs))
	}
}

func TestAtCountsInSeconds(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `at: "2027-01-01T00:00:03.100Z"`))
	s.run(3*time.Second, 200*time.Millisecond)
	s.write("a00", job("job", `at: "2027-01-01T00:00:03.900Z"`)) // the same second is the same time
	s.run(3*time.Second, 200*time.Millisecond)
	s.want(`1=1`, 1)
	s.write("a00", job("job", fmt.Sprintf("at: %q", s.now.Format(time.RFC3339))))
	s.run(time.Second, time.Second)
	s.want(`status='success'`, 2)
}

// ---- agents.yaml ------------------------------------------------------------

func TestConfigLimits(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agents.yaml")
	load := func(top, limits string) (*Config, error) {
		os.WriteFile(p, []byte("version: 2\n"+top+"agents:\n  - {id: a00, container: c, command: [m], limits: {"+limits+"}}\n"), 0o600)
		return LoadConfig(p)
	}
	for _, bad := range [][2]string{{"max_concurrent: -1\n", ""}, {"", "lanes: {default: {slots: 0}}"}, {"", "lanes: {extra: {slots: 2}}"},
		{"", "lanes: {long: {slots: -1}}"}, {"", "min_interval: 500ms"}} {
		if _, err := load(bad[0], bad[1]); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	c, err := load("", "lanes: {default: {slots: 2}, long: {max_timeout: 3h}, extra: {slots: 1, max_timeout: 5m}}")
	if err != nil {
		t.Fatal(err)
	}
	l := c.Agents[0].Limits.Lanes
	if l["default"] != (spec.Lane{Slots: 2, MaxTimeout: spec.Dur(30 * time.Minute)}) || l["long"] != (spec.Lane{Slots: 1, MaxTimeout: spec.Dur(3 * time.Hour)}) || len(l) != 3 {
		t.Errorf("%+v", l)
	}
}

// ---- Docker -----------------------------------------------------------------

// mock answers the few Docker calls; every path without an answer is a 503.
func mock(t *testing.T, h func(path string) (int, string)) (*Docker, AgentCfg) {
	t.Helper()
	dir, _ := os.MkdirTemp("/tmp", "wr") // a socket path is limited to 108 bytes
	t.Cleanup(func() { os.RemoveAll(dir) })
	os.MkdirAll(filepath.Join(dir, "agents", "a00", "runs", "old"), 0o755)
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, body := h(strings.TrimPrefix(r.URL.Path, "/v1.44"))
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return &Docker{C: docker.New(filepath.Join(dir, "d.sock")), Dir: dir}, AgentCfg{ID: "a00", Container: "c", Limits: spec.DefaultLimits()}
}

func (d *Docker) dirs() int {
	es, _ := os.ReadDir(filepath.Join(d.Dir, "agents", "a00", "runs"))
	return len(es) - 1
}

func do(d *Docker, a AgentCfg, limit time.Duration, set error) Outcome {
	ctx, stop := context.WithTimeout(context.Background(), limit)
	defer stop()
	return d.Do(ctx, a, &store.Run{RunID: "a00/job/x", Agent: "a00"}, []string{"m"}, "", time.Now().Add(time.Hour), func(string, string) error { return set })
}

func TestUnclearStartIsFollowed(t *testing.T) {
	t.Parallel()
	d, a := mock(t, func(p string) (int, string) {
		switch p {
		case "/containers/c/json":
			return 200, `{"State":{"Running":true}}`
		case "/containers/c/exec":
			return 201, `{"Id":"x"}`
		}
		return 503, "lost"
	})
	if o := do(d, a, 4*time.Second, nil); o.Kind != "shutdown" || d.dirs() != 1 {
		t.Errorf("%s, %d folders", o.Kind, d.dirs())
	}
}

func TestStartThatFailedForSure(t *testing.T) {
	for exit, want := range map[string]string{"null": "unavailable", "126": "unavailable", "127": "unavailable"} {
		t.Run(exit, func(t *testing.T) {
			t.Parallel()
			d, a := mock(t, func(p string) (int, string) {
				switch p {
				case "/containers/c/json":
					return 200, `{"State":{"Running":true}}`
				case "/containers/c/exec":
					return 201, `{"Id":"x"}`
				case "/exec/x/json":
					return 200, `{"Running":false,"Pid":0,"ExitCode":` + exit + `}`
				}
				return 400, "no such file"
			})
			if o := do(d, a, 6*time.Second, nil); o.Kind != want || !strings.Contains(o.Detail, "no such file") || d.dirs() != 0 {
				t.Errorf("%+v, %d folders", o, d.dirs())
			}
		})
	}
}

func TestNoStartWithoutCheckpoint(t *testing.T) {
	var started atomic.Bool
	d, a := mock(t, func(p string) (int, string) {
		switch p {
		case "/containers/c/json":
			return 200, `{"State":{"Running":true}}`
		case "/containers/c/exec":
			return 201, `{"Id":"x"}`
		}
		started.Store(true)
		return 200, "{}"
	})
	if o := do(d, a, time.Second, os.ErrInvalid); o.Kind != "never_started" || started.Load() || d.dirs() != 0 {
		t.Errorf("%+v started=%v", o, started.Load())
	}
}

func TestStoppingIsNotAnOutage(t *testing.T) {
	d, a := mock(t, func(string) (int, string) { return 503, "" })
	if o := do(d, a, 0, nil); o.Kind != "shutdown" {
		t.Errorf("%+v", o)
	}
}

// `docker pause` past the deadline is not a process that cannot be killed.
func TestPausedContainerPastDeadline(t *testing.T) {
	t.Parallel()
	var reaps atomic.Int32
	d, a := mock(t, func(p string) (int, string) {
		switch p {
		case "/containers/c/json":
			return 200, `{"State":{"Running":true,"Paused":true}}`
		case "/exec/x/json":
			return 200, `{"Running":true,"Pid":9}`
		}
		reaps.Add(1)
		return 409, "paused"
	})
	ctx, stop := context.WithTimeout(context.Background(), 14*time.Second)
	defer stop()
	o := d.Resume(ctx, a, &store.Run{RunID: "r", ExecID: "x", Dir: "old", Deadline: time.Now().Add(-time.Minute).UnixMilli()})
	if o.Kind != "shutdown" || reaps.Load() != 0 {
		t.Errorf("%s after %d attempts", o.Kind, reaps.Load())
	}
}

// A result written by the agent itself does not free the slot.
func TestForgedResultWaitsForTheRealEnd(t *testing.T) {
	t.Parallel()
	var over atomic.Bool
	d, a := mock(t, func(p string) (int, string) {
		if p == "/exec/x/json" && over.Load() {
			return 200, `{"Running":false,"Pid":9,"ExitCode":0}`
		}
		return 200, `{"Running":true,"Pid":9,"State":{"Running":true}}`
	})
	res := filepath.Join(d.Dir, "agents", "a00", "runs", "old", "result.json")
	put := func(code int) {
		b, _ := json.Marshal(spec.RunResult{Outcome: "exited", ExitCode: code})
		os.WriteFile(res+".t", b, 0o644)
		os.Rename(res+".t", res)
	}
	put(0)
	got := make(chan Outcome, 1)
	go func() {
		got <- d.Resume(context.Background(), a, &store.Run{RunID: "r", ExecID: "x", Dir: "old", Deadline: time.Now().Add(time.Hour).UnixMilli()})
	}()
	select {
	case o := <-got:
		t.Fatalf("over while it still runs: %+v", o)
	case <-time.After(3 * time.Second):
	}
	put(7)
	over.Store(true)
	if o := <-got; o.Exit != 7 {
		t.Errorf("%+v", o)
	}
}

// The task blocked the real result, so wakron-exec ended with an error.
func TestForgedResultIsNotSuccess(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		exit, kind string
		over       time.Duration
	}{"failed": {"125", "supervisor_killed", -time.Hour}, "late": {"125", "timeout", time.Hour}, "no end time": {"0", "timeout", time.Hour}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, a := mock(t, func(p string) (int, string) {
				if p == "/exec/x/json" {
					return 200, `{"Running":false,"Pid":9,"ExitCode":` + c.exit + `}`
				}
				if strings.HasPrefix(p, "/exec/") {
					return 200, `{"Running":false,"Pid":9,"ExitCode":0}`
				}
				return 201, `{"Id":"y","State":{"Running":true}}`
			})
			os.WriteFile(filepath.Join(d.Dir, "agents", "a00", "runs", "old", "result.json"), []byte(`{"exit_code":0,"outcome":"exited"}`), 0o644)
			o := d.Resume(context.Background(), a, &store.Run{RunID: "r", ExecID: "x", Dir: "old", Deadline: time.Now().Add(-c.over).UnixMilli()})
			if o.Kind != c.kind {
				t.Errorf("%+v", o)
			}
		})
	}
}

func TestCancelNeverBlocks(t *testing.T) {
	d, a := mock(t, func(string) (int, string) { return 503, "" })
	for name, prepare := range map[string]func(string) error{
		"plain": func(string) error { return nil }, "again": func(string) error { return nil },
		"fifo":    func(p string) error { os.Remove(p); return syscall.Mkfifo(p, 0o666) },
		"symlink": func(p string) error { os.Remove(p); return os.Symlink("/nowhere", p) },
	} {
		if err := prepare(filepath.Join(d.Dir, "agents", "a00", "runs", "old", "cancel")); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- d.Cancel(a, &store.Run{Dir: "old"}) }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: blocked", name)
		}
	}
}

// The slot is given back only once nothing of the run can be left.
func TestCleanupHasToSucceed(t *testing.T) {
	for name, c := range map[string]struct {
		failures int32
		exit     string
		state    string
		want     string
	}{
		"at last":     {2, "0", `{"Running":true}`, "supervisor_killed"},
		"never":       {99, "0", `{"Running":true}`, "unkillable"},
		"still there": {0, "1", `{"Running":true}`, "unkillable"},
		"stopped":     {99, "0", `{"Running":false}`, "interrupted"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var tries atomic.Int32
			d, a := mock(t, func(p string) (int, string) {
				switch p {
				case "/containers/c/json":
					return 200, `{"State":` + c.state + `}`
				case "/exec/x/json":
					return 200, `{"Running":false,"Pid":9,"ExitCode":137}`
				case "/exec/reap/json":
					return 200, `{"Running":false,"Pid":9,"ExitCode":` + c.exit + `}`
				case "/exec/reap/start":
					return 200, ""
				case "/containers/c/exec":
					if tries.Add(1) > c.failures {
						return 201, `{"Id":"reap"}`
					}
				}
				return 503, "unavailable"
			})
			ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			if o := d.Resume(ctx, a, &store.Run{RunID: "r", ExecID: "x", Dir: "old", Deadline: time.Now().Add(time.Hour).UnixMilli()}); o.Kind != c.want {
				t.Errorf("%+v after %d tries", o, tries.Load())
			}
		})
	}
}
