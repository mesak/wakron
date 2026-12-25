// Package engine decides when an agent is woken and records what happened.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"wakebell/internal/spec"
	"wakebell/internal/store"
)

const (
	misfireAfter  = time.Minute // later than this means the scheduler was down or asleep
	eventBytes    = 64 << 10
	maxPending    = 1000
	fileStable    = 500 * time.Millisecond
	fileRecheck   = 10 * time.Second
	guardFalse    = 10
	exitNoOp      = 10
	exitBlocked   = 20
	guardInputMax = 16 << 10
)

type Outcome struct {
	Kind   string // exited timeout cancelled start_failed unavailable interrupted supervisor_killed unkillable never_started shutdown
	Exit   int
	Stdout string
	Stderr string
	Detail string
}

// Executor runs one phase in the agent container. set stores the exec ID before
// the command starts, so a restarted scheduler can find it again.
type Executor interface {
	Do(ctx context.Context, a AgentCfg, r *store.Run, cmd []string, input string, deadline time.Time, set func(execID, dir string)) Outcome
	Resume(ctx context.Context, a AgentCfg, r *store.Run) Outcome
	Cancel(a AgentCfg, r *store.Run) error
	// Clean removes run directories other than keep. It is only called once the
	// outcome is stored: a crash in between must still find the result.
	Clean(agent string, only string, keep map[string]bool)
	Stalled(r *store.Run) bool
}

type agent struct {
	cfg       AgentCfg
	loc       *time.Location
	active    *spec.File
	activeSHA string
	activeRaw []byte
	fileSHA   string
	issues    []spec.Issue
	checked   time.Time
	states    map[string]*store.SchedState
	policy    map[string][]spec.Issue
	blocked   map[string]bool
	next      map[string]time.Time
	running   map[string]*store.Run // queued or running, by schedule
	pending   map[string]bool
	last      map[string]*store.Run // last finished run, kept here so status updates never scan history
	paused    bool
	reason    string
	failSince int64
	dirty     bool
	seenStat  string
	statAt    time.Time
	readAt    time.Time
}

type Engine struct {
	mu     sync.Mutex
	db     *store.DB
	ex     Executor
	dir    string
	cfg    *Config
	agents map[string]*agent
	order  []string
	queue  []*store.Run
	live   int
	ctx    context.Context
	wg     sync.WaitGroup
	Now    func() time.Time
	Spawn  func(func())
	lastPr time.Time
}

func New(ctx context.Context, db *store.DB, ex Executor, dir string, cfg *Config) (*Engine, error) {
	e := &Engine{db: db, ex: ex, dir: dir, agents: map[string]*agent{}, ctx: ctx, Now: time.Now}
	e.Spawn = func(f func()) { e.wg.Add(1); go func() { defer e.wg.Done(); f() }() }
	return e, e.setConfig(cfg)
}

func (e *Engine) Wait() { e.wg.Wait() }

// setConfig prepares everything first and only then switches over, so a failure
// leaves the running configuration untouched.
func (e *Engine) setConfig(cfg *Config) error {
	type prepared struct {
		a      *agent
		loc    *time.Location
		active *spec.File
	}
	ps := make([]prepared, 0, len(cfg.Agents))
	for _, c := range cfg.Agents {
		a := e.agents[c.ID]
		if a == nil {
			var err error
			if a, err = e.loadAgent(c.ID); err != nil {
				return fmt.Errorf("agent %s: %w", c.ID, err)
			}
		}
		p := prepared{a: a, active: a.active}
		var err error
		if p.loc, err = time.LoadLocation(c.Timezone); err != nil {
			return fmt.Errorf("agent %s: %w", c.ID, err)
		}
		if a.activeRaw != nil {
			f, iss := spec.ParseStored(a.activeRaw, c.Limits)
			if len(iss) > 0 {
				return fmt.Errorf("agent %s: stored version no longer parses: %v", c.ID, iss[0].Message)
			}
			p.active = f
		}
		ps = append(ps, p)
	}

	// Nothing below can fail.
	e.agents, e.order, e.cfg = map[string]*agent{}, nil, cfg
	for i, c := range cfg.Agents {
		a := ps[i].a
		a.cfg, a.loc, a.active = c, ps[i].loc, ps[i].active
		a.seenStat, a.fileSHA = "", "" // judge the file again under the new limits
		e.agents[c.ID] = a
		e.order = append(e.order, c.ID)
		e.repolicy(a)
	}
	return nil
}

// loadAgent reads what is stored about an agent and creates its folders.
func (e *Engine) loadAgent(id string) (*agent, error) {
	a := &agent{states: e.db.SchedStates(id), blocked: map[string]bool{}, running: map[string]*store.Run{}, pending: map[string]bool{}, last: map[string]*store.Run{}}
	rs, err := e.db.Runs(`rowid IN (SELECT max(rowid) FROM runs WHERE agent=? AND ended>0 AND status<>'skipped' GROUP BY schedule)`, id)
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		a.last[r.Schedule] = r
	}
	if _, err := e.db.Exec(`INSERT OR IGNORE INTO agents(agent) VALUES(?)`, id); err != nil {
		return nil, err
	}
	if err := e.db.QueryRow(`SELECT paused,reason,failures_since FROM agents WHERE agent=?`, id).Scan(&a.paused, &a.reason, &a.failSince); err != nil {
		return nil, err
	}
	if v := e.db.Versions(id, 1); len(v) == 1 {
		a.activeRaw, a.activeSHA = []byte(v[0].YAML), v[0].SHA
	}
	rows, err := e.db.Query(`SELECT DISTINCT schedule FROM events WHERE agent=? AND run_id=''`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		a.pending[s] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, d := range []string{"schedule", "status", "runs"} {
		if err := os.MkdirAll(e.path(id, d), 0o755); err != nil {
			return nil, err
		}
	}
	return a, nil
}

func (e *Engine) path(agent string, p ...string) string {
	return filepath.Join(append([]string{e.dir, "agents", agent}, p...)...)
}

// Reload applies agents.yaml again. Limits are re-checked against the active
// schedules at once instead of waiting for the agent's next edit.
func (e *Engine) Reload(cfg *Config) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, a := range e.agents {
		if len(a.running) > 0 && !slices.ContainsFunc(cfg.Agents, func(c AgentCfg) bool { return c.ID == id }) {
			return fmt.Errorf("agent %s still has active runs", id)
		}
	}
	return e.setConfig(cfg)
}

func (e *Engine) repolicy(a *agent) {
	a.policy, a.next, a.dirty = map[string][]spec.Issue{}, map[string]time.Time{}, true
	if a.active == nil {
		return
	}
	for i, s := range a.active.Schedules {
		if iss := spec.CheckPolicy(s, i, a.cfg.Limits, e.Now()); len(iss) > 0 {
			a.policy[s.ID] = iss
		}
		if a.states[s.ID] == nil {
			a.states[s.ID] = &store.SchedState{}
		}
	}
}

// ---- reading schedules.yaml -------------------------------------------------

// ReadUntrusted opens a file the agent controls: no symlink, no FIFO, bounded.
func ReadUntrusted(path string, limit int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return nil, errors.New("file is missing")
	} else if err != nil {
		return nil, errors.New("file cannot be opened as a regular file")
	}
	f := os.NewFile(uintptr(fd), "file")
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if st.Size() > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1)) // it may grow after Stat
	if err != nil {
		return nil, errors.New("file cannot be read")
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return b, nil
}

func (e *Engine) checkFile(a *agent, now time.Time) {
	p := e.path(a.cfg.ID, "schedule", "schedules.yaml")
	stat := "missing"
	if fi, err := os.Lstat(p); err == nil {
		s := fi.Sys().(*syscall.Stat_t)
		stat = fmt.Sprint(s.Ino, s.Size, s.Mtim, s.Ctim, s.Mode)
	}
	if stat != a.seenStat {
		a.seenStat, a.statAt, a.readAt = stat, now, time.Time{}
		return
	}
	if now.Sub(a.statAt) < fileStable || (!a.readAt.IsZero() && now.Sub(a.readAt) < fileRecheck) {
		return
	}
	a.readAt = now
	b, err := ReadUntrusted(p, spec.MaxFileBytes)
	if err != nil {
		if a.fileSHA != "unreadable" {
			a.fileSHA, a.checked, a.dirty = "unreadable", now, true
			a.issues = []spec.Issue{{Code: "FILE_UNREADABLE", Message: err.Error()}}
		}
		return
	}
	e.apply(a, b, now)
}

func (e *Engine) apply(a *agent, b []byte, now time.Time) []spec.Issue {
	sha := spec.SHA(b)
	if sha == a.fileSHA {
		return a.issues
	}
	a.fileSHA, a.checked, a.dirty, a.issues = sha, now, true, nil
	if sha == a.activeSHA {
		return nil
	}
	f, iss := spec.Parse(b, a.cfg.Limits, a.active, now)
	if len(iss) > 0 {
		a.issues = iss
		log.Printf("agent=%s file rejected: %s", a.cfg.ID, iss[0].Code)
		return iss
	}
	if err := e.db.AddVersion(a.cfg.ID, sha, b, now); err != nil {
		a.issues = []spec.Issue{{Code: "STORE_FAILED", Message: "could not store the new version"}}
		return a.issues
	}
	old := a.active
	a.active, a.activeRaw, a.activeSHA = f, b, sha
	for _, s := range f.Schedules {
		st := a.states[s.ID]
		if st == nil {
			st = &store.SchedState{}
			a.states[s.ID] = st
		}
		floor := now
		if !s.At.IsZero() {
			floor = now.Add(-spec.AtGrace)
		}
		if st.Timing != s.TimingKey() {
			st.Timing, st.Anchor, st.Cursor = s.TimingKey(), now.Truncate(time.Second).UnixMilli(), floor.UnixMilli()
		} else if s.Enabled && !st.Enabled {
			st.Cursor = max(st.Cursor, floor.UnixMilli())
		}
		if h := s.ContentHash(); h != st.Content {
			st.Content, st.Fails, st.Tripped = h, 0, false
		}
		st.Enabled = s.Enabled
		e.db.SaveSched(a.cfg.ID, s.ID, st)
	}
	if old != nil {
		for _, s := range old.Schedules {
			if f.Get(s.ID) == nil { // keep the state: a human pause must survive delete and re-create
				a.states[s.ID].Enabled = false
				e.db.SaveSched(a.cfg.ID, s.ID, a.states[s.ID])
			}
		}
	}
	e.repolicy(a)
	log.Printf("agent=%s applied %s (%d schedules)", a.cfg.ID, sha[:12], len(f.Schedules))
	return nil
}

// ---- triggers ---------------------------------------------------------------

func (e *Engine) state(a *agent, s *spec.Schedule) string {
	st := a.states[s.ID]
	switch {
	case !s.Enabled:
		return "disabled"
	case a.paused || st.Paused != "":
		return "paused"
	case st.Tripped:
		return "tripped"
	case len(a.policy[s.ID]) > 0:
		return "policy_blocked"
	case !s.At.IsZero() && st.Cursor >= s.At.UnixMilli():
		return "completed"
	}
	return "active"
}

func (e *Engine) Tick() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.Now()
	for _, id := range e.order {
		a := e.agents[id]
		e.checkFile(a, now)
		if a.active != nil {
			for _, s := range a.active.Schedules {
				e.fire(a, s, now)
			}
		}
	}
	e.dispatch(now)
	for _, id := range e.order {
		if a := e.agents[id]; a.dirty {
			e.publish(a, now)
		}
	}
	if now.Sub(e.lastPr) > time.Hour {
		e.lastPr = now
		old := now.AddDate(0, 0, -30)
		e.db.Exec(`DELETE FROM runs WHERE created<? AND status NOT IN ('queued','running')`, old.UnixMilli())
		fs, _ := filepath.Glob(filepath.Join(e.dir, "state", "outputs", "*", "*"))
		for _, f := range fs {
			if st, err := os.Lstat(f); err == nil && st.ModTime().Before(old) {
				os.Remove(f)
			}
		}
		e.db.Exec(`DELETE FROM events WHERE received<? AND run_id<>''`, now.AddDate(0, 0, -30).UnixMilli())
	}
}

func (e *Engine) fire(a *agent, s *spec.Schedule, now time.Time) {
	st := a.states[s.ID]
	if x := e.state(a, s); x != "active" {
		a.blocked[s.ID] = x != "completed"
		return
	}
	if a.blocked[s.ID] { // just released: do not replay what was missed on purpose
		delete(a.blocked, s.ID)
		delete(a.next, s.ID)
		if s.At.IsZero() || s.At.Before(now.Add(-spec.AtGrace)) {
			st.Cursor = max(st.Cursor, now.UnixMilli())
			e.db.SaveSched(a.cfg.ID, s.ID, st)
		}
	}
	if s.On != "" {
		if a.pending[s.ID] {
			e.fireEvent(a, s, st, now)
		}
		return
	}
	anchor := time.UnixMilli(st.Anchor)
	nx, ok := a.next[s.ID]
	if !ok {
		nx = s.Next(time.UnixMilli(st.Cursor), anchor)
		a.next[s.ID] = nx
	}
	if nx.IsZero() || nx.After(now) {
		return
	}
	slot, n := s.LatestDue(time.UnixMilli(st.Cursor), now, anchor)
	r := e.newRun(a, s, slot, "schedule", "", now)
	late := now.Sub(slot)
	switch {
	case late > misfireAfter && (s.Catchup != "latest" || late > s.CatchupWindow.D()):
		r.Status, r.Reason, r.Detail = "skipped", "missed_window", fmt.Sprintf("%d slots missed", n)
	case a.running[s.ID] != nil:
		r.Status, r.Reason = "skipped", "overlap"
	case e.wokenToday(a, now) >= a.cfg.Limits.MaxRunsPerDay:
		r.Status, r.Reason = "skipped", "daily_limit"
	case late > misfireAfter:
		r.Trigger, r.Detail = "catchup", fmt.Sprintf("%d slots missed", n)
	}
	// Record the run first: if we crash before moving the cursor, the same slot
	// yields the same run_id and the insert is ignored.
	fresh, err := e.db.Insert(r)
	if err != nil {
		log.Printf("agent=%s schedule=%s store: %v", a.cfg.ID, s.ID, err)
		return
	}
	st.Cursor = slot.UnixMilli()
	e.db.SaveSched(a.cfg.ID, s.ID, st)
	delete(a.next, s.ID)
	a.dirty = true
	if fresh && r.Status == "queued" {
		e.enqueue(a, r)
	}
}

func (e *Engine) fireEvent(a *agent, s *spec.Schedule, st *store.SchedState, now time.Time) {
	if a.running[s.ID] != nil || now.UnixMilli()-st.LastEvt < a.cfg.Limits.MinEventGap.D().Milliseconds() {
		return // stays pending and is merged into the next run
	}
	evs, oldest, newest := e.db.Pending(a.cfg.ID, s.ID)
	if len(evs) == 0 {
		delete(a.pending, s.ID)
		return
	}
	quiet, waited := now.Sub(time.UnixMilli(newest)), now.Sub(time.UnixMilli(oldest))
	if quiet < s.Debounce.D() && waited < 10*s.Debounce.D() {
		return
	}
	if e.wokenToday(a, now) >= a.cfg.Limits.MaxRunsPerDay {
		return // keep events until the next day
	}
	size, take := 0, 0
	for _, v := range evs {
		if size += len(v.Payload); take > 0 && size > eventBytes {
			break
		}
		take++
	}
	b, _ := json.Marshal(evs[:take])
	r := e.newRun(a, s, now, "event", "\n\n--- events ("+fmt.Sprint(take)+") ---\n"+string(b), now)
	r.RunID += "-e" + rnd()
	if err := e.db.InsertWithEvents(r, evs[:take]); err != nil {
		log.Printf("agent=%s schedule=%s store: %v", a.cfg.ID, s.ID, err)
		return // the events are still pending
	}
	st.LastEvt = now.UnixMilli()
	e.db.SaveSched(a.cfg.ID, s.ID, st)
	a.pending[s.ID] = take < len(evs)
	e.enqueue(a, r)
}

func rnd() string { b := make([]byte, 4); rand.Read(b); return hex.EncodeToString(b) }

func (e *Engine) newRun(a *agent, s *spec.Schedule, slot time.Time, trigger, input string, now time.Time) *store.Run {
	snap, _ := json.Marshal(s)
	return &store.Run{RunID: a.cfg.ID + "/" + s.ID + "/" + slot.UTC().Format("20060102T150405Z"), Agent: a.cfg.ID, Schedule: s.ID,
		ScheduledFor: slot.UnixMilli(), Trigger: trigger, Lane: s.Lane, Status: "queued", Created: now.UnixMilli(), Input: input, Snapshot: string(snap)}
}

func (e *Engine) enqueue(a *agent, r *store.Run) {
	a.running[r.Schedule] = r
	a.dirty = true
	e.queue = append(e.queue, r)
}

func (e *Engine) dayStart(a *agent, now time.Time) int64 {
	n := now.In(a.loc)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, a.loc).UnixMilli()
}

// wokenToday counts by the moment the agent was woken, not by when the run was
// queued: a run queued before midnight and started after it belongs to the new day.
func (e *Engine) wokenToday(a *agent, now time.Time) int {
	return e.db.Count(`SELECT count(*) FROM runs WHERE agent=? AND woke_at>=? AND woke=1 AND trigger<>'manual'`, a.cfg.ID, e.dayStart(a, now))
}

// ---- running ----------------------------------------------------------------

func (e *Engine) dispatch(now time.Time) {
	if len(e.queue) == 0 {
		return
	}
	var keep, start []*store.Run
	queue := e.queue
	e.queue = nil // finish may put a run back
	used := map[string]int{}
	for id, a := range e.agents {
		for _, r := range a.running {
			if r.Status == "running" {
				used[id+"/"+r.Lane]++
			}
		}
	}
	for _, r := range queue {
		a := e.agents[r.Agent]
		key := r.Agent + "/" + r.Lane
		switch {
		case a == nil:
		case a.paused:
			e.finish(a, r, "skipped", "paused", false)
		case r.Trigger != "event" && now.UnixMilli()-r.Created > a.cfg.Limits.QueueTimeout.D().Milliseconds():
			e.finish(a, r, "skipped", "queue_timeout", false)
		case e.live >= e.cfg.MaxConcurrent || used[key] >= a.cfg.Limits.Lanes[r.Lane].Slots:
			keep = append(keep, r)
		default:
			used[key]++
			e.live++
			r.Status, r.Started, r.Phase = "running", now.UnixMilli(), "starting"
			e.db.Save(r)
			a.dirty = true
			start = append(start, r)
		}
	}
	e.queue = append(keep, e.queue...)
	for _, r := range start {
		a := e.agents[r.Agent]
		cfg := a.cfg
		if e.Spawn == nil {
			e.mu.Unlock()
			e.execute(a, cfg, r)
			e.mu.Lock()
		} else {
			e.Spawn(func() { e.execute(a, cfg, r) })
		}
	}
}

func (e *Engine) setter(r *store.Run) func(string, string) {
	return func(id, dir string) {
		e.mu.Lock()
		defer e.mu.Unlock()
		r.ExecID, r.Dir = id, dir
		e.db.Save(r)
	}
}

func (e *Engine) execute(a *agent, cfg AgentCfg, r *store.Run) {
	defer e.clean(r)
	var s spec.Schedule
	json.Unmarshal([]byte(r.Snapshot), &s)
	input := s.Prompt + r.Input
	if s.Guard != nil && r.Trigger != "manual" {
		e.mu.Lock()
		r.Phase = "guard"
		e.mu.Unlock()
		o := e.ex.Do(e.ctx, cfg, r, s.Guard.Command, "", e.Now().Add(s.Guard.Timeout.D()), e.setter(r))
		switch {
		case o.Kind == "exited" && o.Exit == 0:
			g := o.Stdout
			if len(g) > guardInputMax {
				g = strings.ToValidUTF8(g[:guardInputMax], "")
			}
			if g != "" {
				input += "\n\n--- guard output ---\n" + g
			}
		case o.Kind == "exited" && o.Exit == guardFalse:
			e.done(a, r, "skipped", "guard_false", false)
			return
		case o.Kind == "exited" || o.Kind == "start_failed" || o.Kind == "supervisor_killed":
			e.mu.Lock()
			r.ExitCode, r.Detail = o.Exit, firstOf(o.Detail, o.Stderr)
			e.mu.Unlock()
			e.done(a, r, "failure", "guard_error", true)
			return
		default:
			e.settle(a, r, o, "guard_")
			return
		}
	}
	e.mu.Lock()
	if r.Trigger != "manual" && e.wokenToday(a, e.Now()) >= cfg.Limits.MaxRunsPerDay {
		e.end(a, r, "skipped", "daily_limit", false)
		e.mu.Unlock()
		return
	}
	guardDir := r.Dir
	woke := e.Now()
	r.Phase, r.Woke, r.WokeAt, r.ExecID, r.Dir = "main", true, woke.UnixMilli(), "", ""
	d := woke.Add(s.EffectiveTimeout(cfg.Limits))
	r.Deadline = d.UnixMilli()
	e.db.Save(r)
	a.dirty = true
	e.mu.Unlock()
	if guardDir != "" {
		e.ex.Clean(r.Agent, guardDir, nil)
	}
	e.settle(a, r, e.ex.Do(e.ctx, cfg, r, cfg.Command, input, d, e.setter(r)), "")
}

func (e *Engine) clean(r *store.Run) {
	e.mu.Lock()
	dir, over := r.Dir, r.Ended > 0
	e.mu.Unlock()
	if over && dir != "" {
		e.ex.Clean(r.Agent, dir, nil)
	}
}

func firstOf(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// settle turns what happened in the container into a run status.
func (e *Engine) settle(a *agent, r *store.Run, o Outcome, prefix string) {
	e.mu.Lock()
	r.ExitCode, r.Output = o.Exit, o.Stdout
	r.Detail = firstOf(o.Detail, r.Detail)
	if o.Kind != "exited" || o.Exit != 0 && o.Exit != exitNoOp {
		r.Detail = firstOf(o.Detail, o.Stderr, r.Detail)
	}
	e.mu.Unlock()
	switch o.Kind {
	case "shutdown": // the run goes on; the next scheduler picks it up
	case "exited":
		switch o.Exit {
		case 0:
			e.done(a, r, "success", "", false)
		case exitNoOp:
			e.done(a, r, "no_op", "", false)
		case exitBlocked:
			e.done(a, r, "blocked", "needs_human", false)
		default:
			e.done(a, r, "failure", "exit_code", true)
		}
	case "timeout":
		e.done(a, r, "timeout", prefix+"deadline", true)
	case "cancelled":
		e.done(a, r, "cancelled", "by_request", false)
	case "unavailable": // not the agent's fault: keep it out of the breakers
		e.done(a, r, "failure", "container_unavailable", false)
	case "interrupted":
		e.done(a, r, "interrupted", "container_restarted", false)
	case "never_started":
		e.mu.Lock()
		e.live--
		r.Status, r.Phase, r.ExecID, r.Dir, r.Woke, r.WokeAt = "queued", "", "", "", false, 0
		e.db.Save(r)
		e.queue = append(e.queue, r)
		e.mu.Unlock()
	case "unkillable":
		e.mu.Lock()
		e.pause(a, "unkillable_process")
		e.mu.Unlock()
		e.done(a, r, "timeout", "unkillable", true)
	default:
		e.done(a, r, "failure", o.Kind, true)
	}
}

func (e *Engine) done(a *agent, r *store.Run, status, reason string, counts bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.end(a, r, status, reason, counts)
}

func (e *Engine) end(a *agent, r *store.Run, status, reason string, counts bool) {
	e.live--
	e.finish(a, r, status, reason, counts)
}

func (e *Engine) finish(a *agent, r *store.Run, status, reason string, counts bool) {
	now := e.Now()
	r.Status, r.Reason, r.Ended, r.CountsFail, r.Phase, r.Stalled = status, reason, now.UnixMilli(), counts, "", false
	input := r.Input
	// The prompt snapshot stays; payloads live in events.
	r.Input = ""
	if r.Trigger == "event" && status == "skipped" && reason != "guard_false" {
		// Not delivered yet.
		if err := e.db.SaveAndRelease(r); err != nil {
			// Keep the run, so that its events are not stranded; the next tick tries again.
			log.Printf("run=%s store: %v", r.RunID, err)
			r.Status, r.Reason, r.Ended, r.ExecID, r.Input = "queued", "", 0, "", input
			e.queue = append(e.queue, r)
			return
		}
		a.pending[r.Schedule] = true
	} else if err := e.db.Save(r); err != nil {
		log.Printf("run=%s store: %v", r.RunID, err)
	}
	if a.running[r.Schedule] == r {
		delete(a.running, r.Schedule)
	}
	if status != "skipped" {
		a.last[r.Schedule] = r
	}
	a.dirty = true
	st := a.states[r.Schedule]
	if st == nil {
		return
	}
	switch {
	case status == "success" || status == "no_op":
		st.Fails = 0
	case status == "blocked":
		st.Paused = "blocked"
	case counts:
		// A run started from an older version must not trip the edited one.
		var s spec.Schedule
		json.Unmarshal([]byte(r.Snapshot), &s)
		if s.ContentHash() == st.Content {
			if st.Fails++; st.Fails >= a.cfg.Limits.MaxConsecutiveFailures {
				st.Tripped = true
			}
		}
		from := max(e.dayStart(a, now), a.failSince)
		if !a.paused && e.db.Count(`SELECT count(*) FROM runs WHERE agent=? AND created>=? AND ended>=? AND counts_failure=1`, a.cfg.ID, from-86400000, from) >= a.cfg.Limits.MaxFailuresPerDay {
			e.pause(a, "daily_failures")
		}
	}
	e.db.SaveSched(a.cfg.ID, r.Schedule, st)
	log.Printf("run=%s status=%s reason=%s", r.RunID, status, reason)
}

func (e *Engine) pause(a *agent, reason string) {
	a.paused, a.reason, a.dirty = true, reason, true
	e.db.Exec(`UPDATE agents SET paused=1, reason=? WHERE agent=?`, reason, a.cfg.ID)
	log.Printf("agent=%s paused: %s", a.cfg.ID, reason)
}

// Recover continues what a previous scheduler process left behind.
func (e *Engine) Recover() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, err := e.db.Runs(`status IN ('queued','running') ORDER BY created`)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, r := range rs {
		if r.Status == "running" && r.Phase == "main" {
			keep[r.Dir] = true
		}
	}
	for _, id := range e.order {
		e.ex.Clean(id, "", keep)
	}
	for _, r := range rs {
		a := e.agents[r.Agent]
		if a == nil {
			e.db.Exec(`UPDATE runs SET status='interrupted', reason='agent_removed' WHERE run_id=?`, r.RunID)
			continue
		}
		a.running[r.Schedule] = r
		if r.Status == "running" && r.Phase == "main" && r.ExecID != "" {
			e.live++
			cfg := a.cfg
			log.Printf("run=%s resuming", r.RunID)
			e.Spawn(func() { defer e.clean(r); e.settle(a, r, e.ex.Resume(e.ctx, cfg, r), "") })
			continue
		}
		// Queued, or stopped before the agent itself was started: safe to run.
		r.Status, r.Phase, r.ExecID, r.Dir, r.Woke, r.WokeAt = "queued", "", "", "", false, 0
		e.db.Save(r)
		e.queue = append(e.queue, r)
	}
	return nil
}
