package engine

import (
	"fmt"
	"testing"
	"time"

	"wakron/internal/store"
)

func (s *sim) finishedAfter(p Params) (ids []string, next int64) {
	s.t.Helper()
	v, err := s.Call("runs.finished", p, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	m := v.(map[string]any)
	for _, r := range m["runs"].([]*store.Run) {
		ids = append(ids, r.RunID)
	}
	return ids, m["next"].(int64)
}

// A reader that follows the position gets every result exactly once, whatever the
// page size, also when outcomes are stored late and the scheduler restarts.
func TestFinishedMissesNothing(t *testing.T) {
	for _, limit := range []int{1, 3, 1000} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			s := newSim(t, 2, nil)
			_, at := s.finishedAfter(Params{})
			s.write("a00", job("one", `every: 1m`)+job("two", `every: 7m`))
			s.write("a01", job("one", `every: 3m`))
			seen := map[string]int{}
			read := func() {
				for {
					ids, next := s.finishedAfter(Params{After: &at, Limit: limit})
					for _, id := range ids {
						seen[id]++
					}
					if at = next; len(ids) < limit {
						return
					}
				}
			}
			for i := range 6 {
				repair := func() {}
				if i == 2 { // these outcomes are stored later than they happened
					repair = s.fail(`INSERT ON runs WHEN NEW.schedule='one' AND NEW.agent='a00' AND NEW.status='success'`)
				}
				s.run(10*time.Minute, time.Second)
				read()
				repair()
				if i == 3 {
					s.restart()
				}
			}
			s.run(10*time.Second, time.Second)
			read()
			total := s.count(`status NOT IN ('queued','running')`)
			if len(seen) != total || total < 60 {
				t.Errorf("read %d of %d", len(seen), total)
			}
			for id, n := range seen {
				if n != 1 {
					t.Errorf("%s was read %d times", id, n)
				}
			}
		})
	}
}

func TestFinishedFiltersAndErrors(t *testing.T) {
	s := newSim(t, 2, nil)
	s.x.f = func(_ AgentCfg, r *store.Run, _ []string, _ string) Outcome {
		if r.Agent == "a01" {
			return Outcome{Kind: "exited", Exit: exitBlocked, Cut: true}
		}
		return Outcome{Kind: "exited"}
	}
	s.write("a00", job("job", `every: 1m`))
	s.write("a01", job("job", `every: 1m`))
	s.run(10*time.Minute, time.Second)
	zero := int64(0)
	_, end := s.finishedAfter(Params{})
	ids, next := s.finishedAfter(Params{After: &zero, Status: "blocked"})
	if len(ids) != 1 || next != end {
		t.Errorf("blocked: %v, next %d of %d", ids, next, end)
	}
	s.want(`agent='a01' AND truncated=1`, 1)
	if ids, _ := s.finishedAfter(Params{After: &zero, Agent: "a00"}); len(ids) != s.count(`agent='a00'`) {
		t.Errorf("a00: %d", len(ids))
	}
	ahead := end + 1
	for want, p := range map[string]Params{"CURSOR_INVALID": {After: &ahead}, "AGENT_NOT_FOUND": {Agent: "nobody"}} {
		if _, err := s.Call("runs.finished", p, nil); err == nil || err.(*Err).Code != want {
			t.Errorf("%s: %v", want, err)
		}
	}
	// What a power cut could still undo must not be handed out.
	repair := s.breakSync()
	if _, err := s.Call("runs.finished", Params{After: &zero}, nil); err == nil || err.(*Err).Code != "STORE_FAILED" {
		t.Errorf("not synced: %v", err)
	}
	repair()
}

// Runs are deleted after 30 days. A reader who was away for longer is told, also
// after a restart; one who read them in time is not.
func TestFinishedTellsWhatWasMissed(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `every: 12h`))
	missed := func(after int64) bool {
		t.Helper()
		v, err := s.Call("runs.finished", Params{After: &after, Limit: 1000}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)["missed"] == true
	}
	s.run(5*24*time.Hour, time.Minute)
	_, early := s.finishedAfter(Params{})
	if early == 0 || missed(0) {
		t.Fatalf("nothing is deleted yet: %d", early)
	}
	s.run(29*24*time.Hour, time.Minute)
	for range 2 {
		if !missed(0) {
			t.Error("the first runs are gone, but nobody is told")
		}
		if missed(early) {
			t.Error("told of runs that were read before they were deleted")
		}
		s.restart()
	}
}

// Waiting for the disk must not hold up the scheduler.
func TestFinishedSyncsWithoutTheLock(t *testing.T) {
	s := newSim(t, 1, nil)
	s.write("a00", job("job", `every: 1m`))
	s.run(5*time.Minute, time.Second)
	release := s.db.HoldSync()
	zero, done := int64(0), make(chan error, 1)
	go func() { _, err := s.Call("runs.finished", Params{After: &zero}, nil); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("answered before the disk did: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	free := make(chan struct{})
	go func() { s.Call("agents.list", Params{}, nil); close(free) }()
	select {
	case <-free:
	case <-time.After(5 * time.Second):
		t.Error("the scheduler waits for the disk")
	}
	release()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// An accepted event says so when nothing will wake up for it, and is kept.
func TestEventTellsWhatIsHeld(t *testing.T) {
	s := newSim(t, 1, nil)
	exit := exitBlocked
	s.x.f = func(AgentCfg, *store.Run, []string, string) Outcome { return Outcome{Kind: "exited", Exit: exit} }
	s.write("a00", job("mail", `on: ping`))
	emit := func(id string) any {
		t.Helper()
		v, err := s.Call("event.emit", Params{Agent: "a00", Event: "ping", EventID: id}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)["held"]
	}
	if h := emit("1"); h != nil {
		t.Errorf("active: %v", h)
	}
	s.run(time.Minute, time.Second)
	s.want(`status='blocked'`, 1)
	if h := fmt.Sprint(emit("2")); h != "map[mail:paused]" {
		t.Error(h)
	}
	s.run(time.Hour, time.Second)
	s.want(`1=1`, 1)
	exit = 0
	s.must("schedule.resume", Params{Schedule: "mail"})
	s.run(time.Minute, time.Second)
	s.want(`status='success' AND trigger='event'`, 1)
}
