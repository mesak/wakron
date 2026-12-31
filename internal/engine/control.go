package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"wakron/internal/spec"
	"wakron/internal/store"
)

type Err struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

func (e *Err) Error() string { return e.Code + ": " + e.Message }

func bad(code, f string, a ...any) *Err { return &Err{Code: code, Message: fmt.Sprintf(f, a...)} }

type SchedView struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	State   string       `json:"state"`
	Reason  string       `json:"reason,omitempty"`
	NextRun *string      `json:"next_run"`
	LastRun *RunView     `json:"last_run"`
	Current *RunView     `json:"current_run,omitempty"`
	Fails   int          `json:"consecutive_failures"`
	Errors  []spec.Issue `json:"errors,omitempty"`
}

type RunView struct {
	RunID   string `json:"run_id"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Trigger string `json:"trigger"`
	Started string `json:"started_at,omitempty"`
	Ended   string `json:"ended_at,omitempty"`
	Output  string `json:"output,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Stalled bool   `json:"stalled,omitempty"`
}

func (a *agent) ts(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).In(a.loc).Format(time.RFC3339)
}

func clip(s string, n int) string {
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}

func (a *agent) view(r *store.Run, out int) *RunView {
	return &RunView{r.RunID, r.Status, r.Reason, r.Trigger, a.ts(r.Started), a.ts(r.Ended), clip(r.Output, out), clip(r.Detail, 1000), r.Stalled}
}

func (e *Engine) views(a *agent) []SchedView {
	out := []SchedView{}
	if a.active == nil {
		return out
	}
	for _, s := range a.active.Schedules {
		st := a.states[s.ID]
		v := SchedView{ID: s.ID, Name: s.Name, State: e.state(a, s), Fails: st.Fails, Errors: a.policy[s.ID]}
		if v.State == "paused" {
			v.Reason = firstOf(a.reason, st.Paused)
		}
		if v.State == "active" && s.On == "" {
			if n := s.Next(time.UnixMilli(st.Cursor), time.UnixMilli(st.Anchor)); !n.IsZero() {
				x := n.In(a.loc).Format(time.RFC3339)
				v.NextRun = &x
			}
		}
		if r := a.last[s.ID]; r != nil {
			v.LastRun = a.view(r, 200)
		}
		if r := a.running[s.ID]; r != nil {
			v.Current = a.view(r, 0)
		}
		out = append(out, v)
	}
	return out
}

func (e *Engine) publish(a *agent, now time.Time) {
	a.dirty = false
	iss := append([]spec.Issue{}, a.issues...)
	for _, p := range a.policy {
		iss = append(iss, p...)
	}
	d := e.path(a.cfg.ID, "status")
	write := func(name string, v any) {
		b, ok := v.([]byte)
		if !ok {
			b, _ = json.MarshalIndent(v, "", "  ")
		}
		if err := atomicWrite(filepath.Join(d, name), b); err != nil {
			a.dirty = true
		}
	}
	write("status.json", map[string]any{
		"file_sha256": a.fileSHA, "active_sha256": a.activeSHA, "applied": a.fileSHA != "" && a.fileSHA == a.activeSHA,
		"checked_at": a.checked.In(a.loc).Format(time.RFC3339), "updated_at": now.In(a.loc).Format(time.RFC3339),
		"agent_paused": a.paused, "pause_reason": a.reason, "runs_today": e.wokenToday(a, now), "errors": iss, "schedules": e.views(a),
	})
	write("limits.json", a.cfg.Limits)
	if a.activeRaw != nil {
		write("active.yaml", a.activeRaw)
	}
	rs, _ := e.db.Runs(`agent=? ORDER BY created DESC, rowid DESC LIMIT 50`, a.cfg.ID)
	vs := []*RunView{}
	for _, r := range rs {
		vs = append(vs, a.view(r, 4096))
	}
	write("runs.json", vs)
}

func atomicWrite(path string, b []byte) error {
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+rnd())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// MarkStalled flags long runs that stopped producing output. It never kills them.
func (e *Engine) MarkStalled() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, a := range e.agents {
		for _, r := range a.running {
			if r.Status == "running" && r.Phase == "main" {
				if s := e.ex.Stalled(r); s != r.Stalled {
					r.Stalled, a.dirty = s, true
				}
			}
		}
	}
}

type Params struct {
	Agent    string          `json:"agent_id"`
	Schedule string          `json:"schedule_id"`
	RunID    string          `json:"run_id"`
	Event    string          `json:"event"`
	EventID  string          `json:"event_id"`
	Payload  json.RawMessage `json:"payload"`
	Expected string          `json:"expected_sha256"`
	Content  string          `json:"content"`
	Status   string          `json:"status"`
	Limit    int             `json:"limit"`
	After    *int64          `json:"after"`
}

// finished lists the runs whose outcome was stored after a position, so that another
// program can follow all results without missing one. The time a run was created or
// ended would not do: a long run is stored after younger ones, and a failed write
// is repeated later.
func (e *Engine) finished(p Params) (any, error) {
	out, moved, err := e.finishedPage(p)
	if err != nil || !moved {
		return out, err
	}
	// The caller will not ask for these again. Programs ask often, so the disk must
	// not hold up the scheduler: the lock is free by now.
	if err := e.db.Sync(); err != nil {
		return nil, bad("STORE_FAILED", "ask again: %v", err)
	}
	return out, nil
}

func (e *Engine) finishedPage(p Params) (out map[string]any, moved bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p.Agent != "" && e.agents[p.Agent] == nil {
		return nil, false, bad("AGENT_NOT_FOUND", "no such agent")
	}
	if p.Limit <= 0 || p.Limit > 1000 {
		p.Limit = 50
	}
	next, err := e.db.Finished()
	if err != nil {
		return nil, false, err
	}
	rs := []*store.Run{}
	if p.After != nil {
		if *p.After < 0 || *p.After > next {
			return nil, false, bad("CURSOR_INVALID", "this database is at %d; call runs.finished without after to start again", next)
		}
		q, args := `f.seq>? AND f.seq<=?`, []any{*p.After, next}
		for _, c := range [][2]string{{"agent", p.Agent}, {"schedule", p.Schedule}, {"status", p.Status}} {
			if c[1] != "" {
				q, args = q+` AND r.`+c[0]+`=?`, append(args, c[1])
			}
		}
		seqs, err := e.db.FinishedRuns(q+` ORDER BY f.seq LIMIT ?`, append(args, p.Limit)...)
		if err != nil {
			return nil, false, err
		}
		for _, x := range seqs {
			rs = append(rs, x.Run)
		}
		if len(seqs) == p.Limit {
			next = seqs[len(seqs)-1].Seq
		}
	}
	out = map[string]any{"runs": rs, "next": next}
	if p.After != nil {
		gone, err := e.db.Pruned()
		if err != nil {
			return nil, false, err
		}
		if *p.After < gone { // the caller was away for longer than runs are kept
			out["missed"] = true
		}
	}
	return out, p.After == nil || *p.After != next, nil
}

// changed reports that a write took effect, even if a power cut could undo it.
func changed(err error) bool { return err == nil || errors.Is(err, store.ErrUnsynced) }

// Call handles one control request. Load reads agents.yaml for config.reload.
func (e *Engine) Call(method string, p Params, load func() (*Config, error)) (any, error) {
	if method == "config.reload" {
		c, err := load()
		if err != nil {
			return nil, bad("CONFIG_INVALID", "%v", err)
		}
		if err := e.Reload(c); err != nil {
			return nil, bad("CONFIG_INVALID", "%v", err)
		}
		return map[string]any{"agents": len(c.Agents)}, nil
	}
	if method == "runs.finished" {
		return e.finished(p)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.Now()
	if method == "agents.list" {
		out := []map[string]any{}
		for _, id := range e.order {
			a := e.agents[id]
			n := 0
			if a.active != nil {
				n = len(a.active.Schedules)
			}
			out = append(out, map[string]any{"id": id, "container": a.cfg.Container, "paused": a.paused, "reason": a.reason, "schedules": n, "active_runs": len(a.running), "runs_today": e.wokenToday(a, now), "file_applied": a.fileSHA == a.activeSHA, "errors": a.issues})
		}
		return out, nil
	}
	a := e.agents[p.Agent]
	if a == nil {
		return nil, bad("AGENT_NOT_FOUND", "no such agent")
	}
	find := func() (*spec.Schedule, *store.SchedState, error) {
		s := a.active.Get(p.Schedule)
		if s == nil {
			return nil, nil, bad("SCHEDULE_NOT_FOUND", "no such active schedule")
		}
		return s, a.states[s.ID], nil
	}
	switch method {
	case "schedules.list":
		return map[string]any{"paused": a.paused, "reason": a.reason, "file_sha256": a.fileSHA, "active_sha256": a.activeSHA, "errors": a.issues, "schedules": e.views(a)}, nil
	case "runs.list":
		if p.Limit <= 0 || p.Limit > 1000 {
			p.Limit = 50
		}
		q, args := `agent=?`, []any{p.Agent}
		if p.Schedule != "" {
			q, args = q+` AND schedule=?`, append(args, p.Schedule)
		}
		if p.Status != "" {
			q, args = q+` AND status=?`, append(args, p.Status)
		}
		return e.db.Runs(q+` ORDER BY created DESC, rowid DESC LIMIT ?`, append(args, p.Limit)...)
	case "runs.get":
		rs, err := e.db.Runs(`agent=? AND run_id=?`, p.Agent, p.RunID)
		if err != nil || len(rs) == 0 {
			return nil, bad("RUN_NOT_FOUND", "no such run")
		}
		return rs[0], nil
	case "run.now":
		s, _, err := find()
		if err != nil {
			return nil, err
		}
		if a.paused {
			return nil, bad("AGENT_PAUSED", "resume the agent first")
		}
		if a.running[s.ID] != nil {
			return nil, bad("ALREADY_ACTIVE", "this schedule already has an active run")
		}
		r := e.newRun(a, s, now, "manual", "", now)
		r.RunID += "-m" + rnd()
		if _, err := e.db.Insert(r); err != nil {
			return nil, err
		}
		e.enqueue(a, r)
		return map[string]any{"run_id": r.RunID}, nil
	case "run.cancel":
		for _, r := range a.running {
			if r.RunID != p.RunID {
				continue
			}
			switch r.Status {
			case "running":
			case "queued":
				for i, q := range e.queue {
					if q == r {
						e.queue = append(e.queue[:i:i], e.queue[i+1:]...)
						break
					}
				}
				err := e.finish(a, r, "cancelled", byRequest, false)
				if err == nil {
					err = e.db.Sync()
				}
				if err != nil {
					return nil, bad("STORE_FAILED", "cancelled for now, but a restart could bring it back; the scheduler keeps trying: %v", err)
				}
				return map[string]any{"cancelled": true}, nil
			default:
				return nil, bad("STORE_FAILED", "the run is over (%s), but that is not stored yet; the scheduler keeps trying", r.Status)
			}
			// Remembered with the run: what is running now may be the guard, or may be
			// over already, and the agent must not be started after that.
			r.Cancel = true
			err := e.db.Save(r)
			if err == nil {
				err = e.db.Sync()
			}
			if r.Dir != "" {
				if cerr := e.ex.Cancel(a.cfg, r); cerr != nil && r.Phase == "main" {
					return nil, bad("CANCEL_FAILED", "%v", cerr)
				}
			}
			if err != nil {
				return nil, bad("STORE_FAILED", "cancelled for now, but a restart could bring it back: %v", err)
			}
			return map[string]any{"requested": true}, nil
		}
		return nil, bad("RUN_NOT_FOUND", "no such active run")
	case "event.emit":
		if p.Event == "" || p.EventID == "" {
			return nil, bad("PARAMS_INVALID", "event and event_id are required")
		}
		if len(p.Payload) > eventBytes {
			return nil, bad("PAYLOAD_TOO_LARGE", "payload is limited to %d bytes", eventBytes)
		}
		subs := []string{}
		if a.active != nil {
			for _, s := range a.active.Schedules {
				if s.On == p.Event && s.Enabled {
					subs = append(subs, s.ID)
				}
			}
		}
		if len(subs) == 0 {
			return nil, bad("NO_SUBSCRIBER", "no enabled schedule listens to this event")
		}
		added, full, err := e.db.AddEvent(p.Agent, subs, store.Event{ID: p.EventID, Name: p.Event, Payload: string(p.Payload)}, now, maxPending)
		if full {
			return nil, bad("EVENT_QUEUE_FULL", "%v; nothing was queued", err)
		} else if !changed(err) {
			return nil, bad("STORE_FAILED", "the event was not accepted: %v", err)
		}
		for _, id := range subs {
			a.pending[id] = true
		}
		if err != nil {
			return nil, bad("STORE_FAILED", "the event is queued; send it again with the same event_id to make sure: %v", err)
		}
		out := map[string]any{"accepted": added > 0, "duplicate": added == 0, "schedules": subs}
		held := map[string]string{}
		for _, id := range subs {
			if st := e.state(a, a.active.Get(id)); st != "active" {
				held[id] = st
			}
		}
		if len(held) > 0 { // the event is kept, but nothing wakes up for now
			out["held"] = held
		}
		return out, nil
	case "agent.pause":
		if err := e.pause(a, "by_human"); err != nil {
			return nil, bad("STORE_FAILED", "paused for now, but a restart could lift it; the scheduler keeps trying: %v", err)
		}
		return map[string]any{"paused": true}, nil
	case "agent.resume":
		// Everything was held back, so nothing missed until now may be replayed.
		sts := map[string]*store.SchedState{}
		for id, st := range a.states {
			c := *st
			c.Blocked = c.Blocked || a.paused
			if s := a.active.Get(id); s != nil && c.Blocked {
				unblock(s, &c, now) // from this moment, not from the next tick
			}
			sts[id] = &c
		}
		err := e.db.SetPause(p.Agent, false, "", now.UnixMilli(), sts)
		if !changed(err) {
			return nil, bad("STORE_FAILED", "nothing was changed: %v", err)
		}
		a.paused, a.reason, a.failSince, a.unsaved, a.dirty = false, "", now.UnixMilli(), false, true
		for id, st := range sts {
			*a.states[id] = *st
		}
		clear(a.next)
		if err != nil {
			return nil, bad("STORE_FAILED", "resumed: %v", err)
		}
		return map[string]any{"paused": false}, nil
	case "schedule.pause", "schedule.resume":
		s, st, err := find()
		if err != nil {
			return nil, err
		}
		c := *st
		c.Paused = "by_human"
		if method == "schedule.resume" {
			if c.Blocked || e.state(a, s) != "active" {
				unblock(s, &c, now)
			}
			c.Paused, c.Tripped, c.Fails = "", false, 0
		}
		err = e.db.SaveSchedNow(p.Agent, s.ID, &c)
		if method == "schedule.pause" { // it holds at once, stored or not
			*st, a.dirty = c, true
			if err != nil {
				a.resave[s.ID] = true
				return nil, bad("STORE_FAILED", "paused for now, but a restart could lift it; the scheduler keeps trying: %v", err)
			}
			return map[string]any{"paused": true}, nil
		}
		if !changed(err) {
			return nil, bad("STORE_FAILED", "nothing was changed: %v", err)
		}
		*st, a.dirty = c, true
		delete(a.next, s.ID)
		delete(a.resave, s.ID)
		if err != nil {
			return nil, bad("STORE_FAILED", "resumed: %v", err)
		}
		return map[string]any{"paused": st.Paused != ""}, nil
	case "file.get":
		b, err := ReadUntrusted(e.path(p.Agent, "schedule", "schedules.yaml"), spec.MaxFileBytes)
		if err != nil {
			return nil, bad("FILE_UNREADABLE", "%v", err)
		}
		return map[string]any{"content": string(b), "sha256": spec.SHA(b), "active_sha256": a.activeSHA}, nil
	case "file.put":
		path := e.path(p.Agent, "schedule", "schedules.yaml")
		cur := ""
		if b, err := ReadUntrusted(path, spec.MaxFileBytes); err == nil {
			cur = spec.SHA(b)
		}
		if cur != p.Expected {
			return nil, &Err{"CONFLICT", "the file changed; read it again", map[string]string{"sha256": cur}}
		}
		if _, iss := spec.Parse([]byte(p.Content), a.cfg.Limits, a.active, now); len(iss) > 0 {
			return nil, &Err{"VALIDATION_FAILED", "nothing was written", iss}
		}
		if err := atomicWrite(path, []byte(p.Content)); err != nil {
			return nil, err
		}
		e.apply(a, []byte(p.Content), now)
		return map[string]any{"sha256": a.activeSHA, "applied": a.activeSHA == spec.SHA([]byte(p.Content))}, nil
	case "file.history":
		return e.db.Versions(p.Agent, 50)
	}
	return nil, bad("METHOD_NOT_FOUND", "unknown method")
}

// StallAfter must not take the lock: MarkStalled already holds it.
func (e *Engine) StallAfter(agent string) time.Duration {
	if a := e.agents[agent]; a != nil {
		return a.cfg.Limits.StallAfter.D()
	}
	return time.Hour
}
