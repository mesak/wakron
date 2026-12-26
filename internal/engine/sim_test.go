package engine

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wakron/internal/spec"
	"wakron/internal/store"
)

type fake struct {
	f       func(a AgentCfg, r *store.Run, cmd []string, input string) Outcome
	calls   map[string]int
	cleaned []string
}

func (x *fake) Do(_ context.Context, a AgentCfg, r *store.Run, cmd []string, in string, _ time.Time, set func(string, string) error) Outcome {
	if set("x", "y") != nil {
		return Outcome{Kind: "never_started"}
	}
	x.calls[r.RunID+"/"+cmd[0]]++
	if x.f != nil {
		return x.f(a, r, cmd, in)
	}
	return Outcome{Kind: "exited"}
}
func (x *fake) Resume(context.Context, AgentCfg, *store.Run) Outcome { return Outcome{Kind: "exited"} }
func (x *fake) Cancel(AgentCfg, *store.Run) error                    { return nil }
func (x *fake) Clean(_, dir string, _ map[string]bool)               { x.cleaned = append(x.cleaned, dir) }
func (x *fake) Stalled(*store.Run) bool                              { return false }

type sim struct {
	*Engine
	t   *testing.T
	x   *fake
	now time.Time
	cfg *Config
	dir string
}

func newSim(t *testing.T, agents int, mod func(*spec.Limits)) *sim {
	t.Helper()
	s := &sim{t: t, x: &fake{calls: map[string]int{}}, now: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), dir: t.TempDir()}
	s.cfg = &Config{Version: 2, MaxConcurrent: 1000}
	for i := range agents {
		l := spec.DefaultLimits()
		l.MinInterval, l.MaxRunsPerDay, l.Timezone = spec.Dur(time.Second), 1e6, "UTC"
		if mod != nil {
			mod(&l)
		}
		s.cfg.Agents = append(s.cfg.Agents, AgentCfg{ID: fmt.Sprintf("a%02d", i), Container: "c", Command: []string{"main"}, Timezone: "UTC", Limits: l})
	}
	s.boot()
	return s
}

func (s *sim) boot() {
	db, err := store.Open(filepath.Join(s.dir, "db"))
	if err != nil {
		s.t.Fatal(err)
	}
	db.Exec(`PRAGMA synchronous=OFF`)
	db.Unsafe = true
	s.Engine, err = New(context.Background(), db, s.x, s.dir, s.cfg)
	if err != nil {
		s.t.Fatal(err)
	}
	s.Spawn = nil
	s.Now = func() time.Time { return s.now }
}

func (s *sim) write(agent, y string) {
	os.WriteFile(s.path(agent, "schedule", "schedules.yaml"), []byte("version: 2\nschedules:\n"+y), 0o644)
	s.Tick()
	s.now = s.now.Add(time.Second)
	s.Tick()
	if a := s.agents[agent]; len(a.issues) > 0 {
		s.t.Fatal(a.issues)
	}
}

func (s *sim) run(d, step time.Duration) {
	for end := s.now.Add(d); s.now.Before(end); {
		s.now = s.now.Add(step)
		s.Tick()
	}
}

func (s *sim) count(where string, a ...any) int {
	return s.db.Count(`SELECT count(*) FROM runs WHERE `+where, a...)
}

func job(id, sched string) string {
	return fmt.Sprintf("  - {id: %s, name: n, prompt: p, schedule: {%s}}\n", id, sched)
}

// 50 agents with 30 schedules each, for 30 virtual days: every expected slot
// must appear exactly once.
func TestThirtyDays(t *testing.T) {
	for g := range 10 {
		t.Run(fmt.Sprint("group", g), func(t *testing.T) { t.Parallel(); thirtyDays(t, g*5) })
	}
}

func thirtyDays(t *testing.T, base int) {
	s := newSim(t, 5, nil)
	want := map[string]int{}
	start := s.now
	for k := range 5 {
		i := base + k
		var y strings.Builder
		for j := range 30 {
			sc := fmt.Sprintf(`cron: "%d %d * * *", timezone: Asia/Taipei`, (i*7+j)%60, j%24)
			switch {
			case j == 0:
				sc = `every: 45m, start_at: "2027-01-01T01:00:00Z"`
			case j < 4:
				sc = fmt.Sprintf(`cron: "%d */6 * * *", timezone: America/New_York`, i)
			case j == 4:
				sc = fmt.Sprintf(`at: "2027-01-%02dT05:30:00Z"`, 2+i%28)
			}
			y.WriteString(job(fmt.Sprintf("job%02d", j), sc))
		}
		s.write(fmt.Sprintf("a%02d", k), y.String())
	}
	end := start.Add(30 * 24 * time.Hour)
	for _, a := range s.agents {
		for _, sc := range a.active.Schedules {
			for x := sc.Next(time.UnixMilli(a.states[sc.ID].Cursor), start); !x.IsZero() && !x.After(end); x = sc.Next(x, start) {
				want[a.cfg.ID+"/"+sc.ID+"/"+x.UTC().Format("20060102T150405Z")] = 1
			}
		}
	}
	for s.now.Before(end) {
		s.now = s.now.Truncate(time.Minute).Add(time.Minute)
		s.Tick()
	}
	missing := 0
	for id := range want {
		if s.x.calls[id+"/main"] != 1 {
			missing++
		}
	}
	extra := 0
	for id, n := range s.x.calls {
		if want[strings.TrimSuffix(id, "/main")] == 0 || n != 1 {
			extra++
		}
	}
	t.Logf("slots=%d missing=%d extra=%d", len(want), missing, extra)
	if missing+extra > 0 || len(want) < 4000 {
		t.Fail()
	}
}

func TestDowntime(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("off", `every: 10m`)+job("latest", `every: 10m, catchup: latest, catchup_window: 6h`)+job("stale", `cron: "5 0 * * *", timezone: UTC, catchup: latest, catchup_window: 1h`))
	s.run(35*time.Minute, time.Second)
	b := s.count(`status='success'`)
	s.db.Close()
	s.now = s.now.Add(5*time.Hour + 30*time.Second) // down for five hours
	s.boot()
	s.Tick()
	s.Tick()
	if n := s.count(`status='success'`) - b; n < 1 || n > 2 {
		t.Errorf("catch-up must run once, not per missed slot: %d", n)
	}
	if s.count(`schedule='latest' AND trigger='catchup' AND status='success'`) != 1 || s.count(`schedule='off' AND reason='missed_window'`) != 1 {
		t.Error("catchup or missed_window record is wrong")
	}
}

func TestClockGoesBack(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `every: 10m`))
	s.run(61*time.Minute, time.Second)
	n := s.count(`status='success'`)
	s.now = s.now.Add(-30 * time.Minute)
	s.run(29*time.Minute, time.Second)
	if g := s.count(`status='success'`); g != n || n != 6 {
		t.Errorf("slots repeated after the clock moved back: %d -> %d", n, g)
	}
}

func TestBreakers(t *testing.T) {
	s := newSim(t, 1, nil)
	s.x.f = func(_ AgentCfg, r *store.Run, _ []string, _ string) Outcome {
		if r.Schedule == "good" {
			return Outcome{Kind: "exited"}
		}
		return Outcome{Kind: "exited", Exit: 1}
	}
	good := job("good", `every: 1m`)
	for i := 0; ; i++ {
		// Dodge: edit the prompt, then rename, whenever the breaker trips.
		s.write("a00", good+fmt.Sprintf("  - {id: bad%d, name: n, prompt: p%d, schedule: {every: 1m}}\n", i/2, i))
		s.run(10*time.Minute, time.Second)
		if s.agents["a00"].paused {
			break
		}
		if i > 5 {
			t.Fatal("agent was never paused")
		}
	}
	if n := s.count(`status='failure'`); n != 10 {
		t.Errorf("failures=%d want 10", n)
	}
	s.run(36*time.Hour, time.Minute)
	if s.count(`status='failure'`) != 10 || s.agents["a00"].reason != "daily_failures" {
		t.Error("a new day must not lift the pause")
	}
	s.Call("agent.resume", Params{Agent: "a00"}, nil)
	n := s.count(`schedule='good' AND status='success'`)
	s.run(5*time.Minute, time.Second)
	if g := s.count(`schedule='good' AND status='success'`) - n; g < 4 || g > 5 {
		t.Errorf("after resume good ran %d times", g)
	}
}

func TestDailyLimitAndGuard(t *testing.T) {
	s := newSim(t, 1, func(l *spec.Limits) { l.MaxRunsPerDay = 5 })
	mail := false
	s.x.f = func(_ AgentCfg, r *store.Run, cmd []string, _ string) Outcome {
		if cmd[0] == "g" && !mail {
			return Outcome{Kind: "exited", Exit: 10}
		}
		return Outcome{Kind: "exited"}
	}
	s.write("a00", "  - {id: job, name: n, prompt: p, guard: {command: [g]}, schedule: {every: 5m}}\n")
	s.run(6*time.Hour, 10*time.Second)
	if s.count(`woke=1`) != 0 || s.count(`reason='guard_false'`) < 70 {
		t.Error("quiet guard must not wake the agent or use the limit")
	}
	mail = true
	s.run(6*time.Hour, 10*time.Second)
	if n := s.count(`woke=1`); n != 5 {
		t.Errorf("woke=%d want 5", n)
	}
	s.run(12*time.Hour+10*time.Minute, 10*time.Second)
	if n := s.count(`woke=1`); n < 6 || n > 8 {
		t.Errorf("the limit must reset at midnight: %d", n)
	}
}

func TestPolicyTightening(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("fast", `every: 1m`)+job("slow", `every: 1h`))
	s.run(10*time.Minute, time.Second)
	n := s.count(`schedule='fast'`)
	c := *s.cfg
	c.Agents = append([]AgentCfg{}, s.cfg.Agents...)
	c.Agents[0].Limits.MinInterval = spec.Dur(10 * time.Minute)
	if err := s.Reload(&c); err != nil {
		t.Fatal(err)
	}
	s.run(2*time.Hour, time.Second)
	if s.count(`schedule='fast'`) != n || s.count(`schedule='slow' AND status='success'`) != 2 {
		t.Error("only the violating schedule may stop")
	}
	s.Reload(s.cfg)
	s.run(5*time.Minute, time.Second)
	if g := s.count(`schedule='fast'`) - n; g < 4 || g > 5 {
		t.Errorf("after loosening fast ran %d times", g)
	}
}

// Random crashes at any point: no slot may run twice.
func TestRandomRestarts(t *testing.T) {
	s := newSim(t, 3, nil)
	for i := range 3 {
		s.write(fmt.Sprintf("a%02d", i), job("one", `every: 7s`)+job("two", `every: 1m`)+job("thr", `cron: "* * * * *"`))
	}
	rng := rand.New(rand.NewSource(1))
	for range 60 {
		s.run(time.Duration(rng.Intn(120))*time.Second, time.Second)
		s.db.Close()
		s.now = s.now.Add(time.Duration(rng.Intn(40)) * time.Second)
		s.boot()
		s.Recover()
	}
	for id, n := range s.x.calls {
		if n != 1 {
			t.Errorf("%s ran %d times", id, n)
		}
	}
	t.Logf("restarts=60 runs=%d", len(s.x.calls))
}

func TestOldHistoryIsRemoved(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `every: 6h`))
	d := filepath.Join(s.dir, "state", "outputs", "a00")
	os.MkdirAll(d, 0o755)
	for name, age := range map[string]int{"old": 31, "new": 1} {
		p := filepath.Join(d, name)
		os.WriteFile(p, nil, 0o644)
		os.Chtimes(p, s.now, s.now.AddDate(0, 0, 40-age))
	}
	s.run(40*24*time.Hour, time.Hour)
	if n := s.count(`1=1`); n < 115 || n > 125 {
		t.Errorf("kept %d runs, want about 30 days", n)
	}
	es, _ := os.ReadDir(d)
	if len(es) != 1 || es[0].Name() != "new" {
		t.Error("old output was not removed")
	}
}

// fail makes the database refuse matching writes until the returned func runs.
func (s *sim) fail(when string) func() {
	if _, err := s.db.Exec(`CREATE TRIGGER broken BEFORE ` + when + ` BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
		s.t.Fatal(err)
	}
	return func() { s.db.Exec(`DROP TRIGGER broken`) }
}

func (s *sim) emit() {
	if _, err := s.Call("event.emit", Params{Agent: "a00", Event: "ping", EventID: "1"}, nil); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sim) pendingEvents() int { return s.db.Count(`SELECT count(*) FROM events WHERE run_id=''`) }

func (s *sim) restart() { s.db.Close(); s.boot(); s.Recover() }

// Handing events to a run is all or nothing, whichever write fails.
func TestEventHandOverIsAtomic(t *testing.T) {
	for _, when := range []string{`INSERT ON runs`, `UPDATE ON events`} {
		for _, restart := range []bool{true, false} {
			t.Run(fmt.Sprint(when, restart), func(t *testing.T) {
				s := newSim(t, 1, nil)
				s.write("a00", job("job", `on: ping`))
				s.emit()
				repair := s.fail(when)
				s.run(time.Minute, time.Second)
				if s.count(`1=1`) != 0 || s.pendingEvents() != 1 {
					t.Fatalf("half done: runs=%d pending=%d", s.count(`1=1`), s.pendingEvents())
				}
				repair()
				if restart {
					s.restart()
				}
				s.run(10*time.Minute, time.Second)
				if s.count(`1=1`) != 1 || s.count(`status='success'`) != 1 || s.pendingEvents() != 0 {
					t.Errorf("want one successful run: runs=%d pending=%d", s.count(`1=1`), s.pendingEvents())
				}
			})
		}
	}
}

// A run skipped before it woke the agent gives its events back, or stays queued.
func TestEventReleaseIsAtomic(t *testing.T) {
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprint("restart=", restart), func(t *testing.T) {
			s := newSim(t, 1, nil)
			s.write("a00", job("job", `on: ping`))
			s.cfg.MaxConcurrent = 0
			s.emit()
			s.run(30*time.Second, time.Second)
			repair := s.fail(`UPDATE ON events`)
			s.Call("agent.pause", Params{Agent: "a00"}, nil)
			s.run(5*time.Second, time.Second)
			if s.count(`status='queued'`) != 1 || s.count(`1=1`) != 1 {
				t.Fatal("the run must stay queued while its events cannot be released")
			}
			repair()
			s.cfg.MaxConcurrent = 1000
			if restart {
				s.restart()
			}
			s.run(5*time.Second, time.Second)
			if s.pendingEvents() != 1 || s.count(`reason='paused'`) != 1 {
				t.Fatalf("events were not released: pending=%d", s.pendingEvents())
			}
			s.Call("agent.resume", Params{Agent: "a00"}, nil)
			s.run(10*time.Minute, time.Second)
			if s.count(`status='success'`) != 1 || s.pendingEvents() != 0 {
				t.Errorf("want one successful run: %d", s.count(`status='success'`))
			}
		})
	}
}

func TestFailedReloadChangesNothing(t *testing.T) {
	s := newSim(t, 2, nil)
	s.write("a00", job("job", `every: 1m`))
	s.write("a01", job("job", `every: 1m`))
	os.WriteFile(s.path("bad"), nil, 0o644) // its folders cannot be created
	c := *s.cfg
	first, bad := s.cfg.Agents[0], s.cfg.Agents[0]
	first.Limits.MinInterval = spec.Dur(time.Hour) // would block the job
	bad.ID = "bad"
	c.Agents = []AgentCfg{first, bad, s.cfg.Agents[1]}
	c.MaxConcurrent = 0
	if s.Reload(&c) == nil {
		t.Fatal("reload must fail")
	}
	n := len(s.x.calls)
	s.run(10*time.Minute, time.Second)
	if g := len(s.x.calls) - n; g != 20 {
		t.Errorf("after a failed reload %d runs, want 20", g)
	}
	os.Remove(s.path("bad"))
	c.MaxConcurrent = 1000
	if err := s.Reload(&c); err != nil || len(s.order) != 3 {
		t.Errorf("reload after the repair: %v", err)
	}
}

func TestDailyLimitCountsTheWakingDay(t *testing.T) {
	s := newSim(t, 1, func(l *spec.Limits) { l.MaxRunsPerDay = 1 })
	s.now = time.Date(2027, 1, 1, 23, 58, 57, 0, time.UTC)
	midnight := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	s.write("a00", job("job", `every: 1m`))
	s.cfg.MaxConcurrent = 0 // the 23:59:58 run waits past midnight
	s.run(midnight.Sub(s.now), time.Second)
	s.cfg.MaxConcurrent = 1000
	s.run(3*time.Minute, time.Second)
	if n := s.count(`woke=1 AND woke_at>=?`, midnight.UnixMilli()); n != 1 || s.count(`reason='daily_limit'`) != 3 {
		t.Errorf("woke %d times on the new day, want 1; daily_limit=%d", n, s.count(`reason='daily_limit'`))
	}
	s.restart() // the count must survive a restart
	s.run(time.Minute, time.Second)
	if s.count(`woke=1`) != 1 {
		t.Error("the limit was forgotten after a restart")
	}
}
