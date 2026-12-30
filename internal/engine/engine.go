// Package engine decides when an agent is woken and records what happened.
package engine

import (
	"cmp"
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

	"wakron/internal/spec"
	"wakron/internal/store"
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
	eventRetryMin = 10 * time.Second // after the container was not there to take an event
	eventRetryMax = 5 * time.Minute
	startRetryMax = time.Minute
	keepRemoved   = 100 // schedules taken out of the file whose state is remembered
)

type Outcome struct {
	Kind   string // exited timeout cancelled start_failed unavailable interrupted supervisor_killed unkillable never_started shutdown
	Exit   int
	Stdout string
	Stderr string
	Detail string
}

// Executor runs one phase in the agent container. set stores the exec ID before
// the command starts, so a restarted scheduler can find it again. When set fails
// the command must not start: the outcome is never_started.
type Executor interface {
	Do(ctx context.Context, a AgentCfg, r *store.Run, cmd []string, input string, deadline time.Time, set func(execID, dir string) error) Outcome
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
	next      map[string]time.Time
	running   map[string]*store.Run // queued or running, by schedule
	pending   map[string]bool
	retry     map[string]retry      // schedules waiting for the container to come back
	last      map[string]*store.Run // last finished run, kept here so status updates never scan history
	paused    bool
	reason    string
	failSince int64
	unsaved   bool            // the pause is not stored yet
	resave    map[string]bool // schedules whose pause is not stored yet
	refused   bool            // the file is fine but could not be stored; read it again
	dirty     bool
	seenStat  string
	statAt    time.Time
	readAt    time.Time
}

type retry struct {
	n     int
	after time.Time
}

type Engine struct {
	mu      sync.Mutex
	db      *store.DB
	ex      Executor
	dir     string
	cfg     *Config
	agents  map[string]*agent
	order   []string
	queue   []*store.Run
	ended   []*store.Run // over, but the outcome could not be stored yet
	unclean []*store.Run // stored, but not safe from a power cut yet, so the files stay
	again   time.Time    // when to try storing them again
	live    int
	ctx     context.Context
	wg      sync.WaitGroup
	Now     func() time.Time
	Spawn   func(func())
	lastPr  time.Time
}

func New(ctx context.Context, db *store.DB, ex Executor, dir string, cfg *Config) (*Engine, error) {
	e := &Engine{db: db, ex: ex, dir: dir, agents: map[string]*agent{}, ctx: ctx, Now: time.Now}
	e.Spawn = func(f func()) { e.wg.Add(1); go func() { defer e.wg.Done(); f() }() }
	return e, e.setConfig(cfg)
}

// start runs these in the background, or at once in tests.
func (e *Engine) start(fs ...func()) {
	for _, f := range fs {
		if e.Spawn == nil {
			f()
		} else {
			e.Spawn(f)
		}
	}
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
	sts, err := e.db.SchedStates(id)
	if err != nil {
		return nil, err
	}
	a := &agent{states: sts, running: map[string]*store.Run{}, pending: map[string]bool{}, retry: map[string]retry{}, resave: map[string]bool{}, last: map[string]*store.Run{}}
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
	if v, err := e.db.Versions(id, 1); err != nil {
		return nil, err
	} else if len(v) == 1 {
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
	for _, s := range a.active.Schedules {
		if st := a.states[s.ID]; st.Blocked && e.state(a, s) == "active" {
			unblock(s, st, e.Now())
			e.db.SaveSched(a.cfg.ID, s.ID, st)
		}
	}
}

// unblock lets a schedule go on. What it missed on purpose is not replayed;
// everything due after now is still to come.
func unblock(s *spec.Schedule, st *store.SchedState, now time.Time) {
	st.Blocked, st.Missed = false, 0
	if !s.At.After(now) { // also true when there is no `at`
		st.Cursor = max(st.Cursor, now.UnixMilli())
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
	if sha == a.fileSHA && !a.refused {
		return a.issues
	}
	a.fileSHA, a.checked, a.dirty, a.issues, a.refused = sha, now, true, nil, false
	if sha == a.activeSHA {
		return nil
	}
	f, iss := spec.Parse(b, a.cfg.Limits, a.active, now)
	if len(iss) > 0 {
		a.issues = iss
		log.Printf("agent=%s file rejected: %s", a.cfg.ID, iss[0].Code)
		return iss
	}
	// Work on copies: nothing changes unless version and states are both stored.
	sts := map[string]*store.SchedState{}
	for _, s := range f.Schedules {
		st := &store.SchedState{}
		if old := a.states[s.ID]; old != nil {
			*st = *old
		}
		sts[s.ID] = st
		st.Removed = 0
		// Compare with the schedule in force, not with what was stored: a new default
		// time zone changes the stored form of a schedule nobody edited.
		if cur := a.active.Get(s.ID); cur != nil {
			st.Timing, st.Content = cur.TimingKey(), cur.ContentHash()
		}
		if st.Timing != s.TimingKey() {
			floor := now
			if !s.At.IsZero() {
				floor = now.Add(-spec.AtGrace)
			}
			st.Timing, st.Anchor, st.Cursor, st.Blocked = s.TimingKey(), now.Truncate(time.Second).UnixMilli(), floor.UnixMilli(), false
			st.Missed = 0
		} else if s.Enabled && !st.Enabled {
			st.Cursor, st.Missed = max(st.Cursor, now.UnixMilli()), 0
		}
		if h := s.ContentHash(); h != st.Content {
			st.Content, st.Fails, st.Tripped = h, 0, false
		}
		st.Enabled = s.Enabled
	}
	if a.active != nil {
		for _, s := range a.active.Schedules {
			if f.Get(s.ID) == nil { // keep the state: a human pause must survive delete and re-create
				st := *a.states[s.ID]
				st.Enabled, st.Missed, st.Removed = false, 0, now.UnixMilli()
				sts[s.ID] = &st
			}
		}
	}
	drop := a.forget(f, sts)
	if err := e.db.Apply(a.cfg.ID, sha, b, now, sts, drop); !changed(err) { // if a power cut undoes it, the file is still there
		log.Printf("agent=%s store: %v", a.cfg.ID, err)
		a.issues, a.refused = []spec.Issue{{Code: "STORE_FAILED", Message: "could not store the new version; trying again"}}, true
		return a.issues
	}
	for id, st := range sts {
		if a.states[id] == nil {
			a.states[id] = st
		} else {
			*a.states[id] = *st
		}
	}
	for _, id := range drop {
		delete(a.states, id)
		delete(a.pending, id)
		delete(a.retry, id)
		delete(a.last, id)
	}
	a.active, a.activeRaw, a.activeSHA = f, b, sha
	for _, s := range f.Schedules {
		if s.On != "" {
			a.pending[s.ID] = true // look again: the event name may have changed
		}
	}
	e.repolicy(a)
	log.Printf("agent=%s applied %s (%d schedules)", a.cfg.ID, sha[:12], len(f.Schedules))
	return nil
}

// forget picks the schedules whose state goes, so that an agent that keeps inventing
// new IDs cannot fill the database. The ones removed last are remembered, in case
// they come back, and so is everything that is paused or still has a run.
func (a *agent) forget(f *spec.File, sts map[string]*store.SchedState) []string {
	at := map[string]int64{}
	var ids []string
	for _, m := range []map[string]*store.SchedState{a.states, sts} {
		for id, st := range m {
			if _, ok := at[id]; !ok && f.Get(id) == nil && st.Paused == "" && a.running[id] == nil && !a.resave[id] {
				ids = append(ids, id)
			}
			at[id] = st.Removed
		}
	}
	if len(ids) <= keepRemoved {
		return nil
	}
	slices.SortFunc(ids, func(x, y string) int { return cmp.Or(cmp.Compare(at[y], at[x]), cmp.Compare(x, y)) })
	drop := ids[keepRemoved:]
	for _, id := range drop {
		delete(sts, id)
	}
	return drop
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
	case !s.At.IsZero() && st.Cursor >= s.At.UnixMilli() && st.Missed == 0:
		return "completed"
	}
	return "active"
}

func (e *Engine) Tick() { e.start(e.tick()...) }

func (e *Engine) tick() (clean []func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.Now()
	clean = e.storeAgain(now)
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
		// Events of a run that is not over may still have to be delivered again.
		e.db.Exec(`DELETE FROM events WHERE received<? AND run_id<>'' AND run_id NOT IN (SELECT run_id FROM runs WHERE status IN ('queued','running'))`, old.UnixMilli())
	}
	return clean
}

func (e *Engine) fire(a *agent, s *spec.Schedule, now time.Time) {
	st := a.states[s.ID]
	if x := e.state(a, s); x != "active" {
		if b := x != "completed"; b != st.Blocked {
			st.Blocked = b
			e.db.SaveSched(a.cfg.ID, s.ID, st)
		}
		return
	}
	if st.Blocked {
		unblock(s, st, now)
		delete(a.next, s.ID)
		e.db.SaveSched(a.cfg.ID, s.ID, st)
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
		if st.Missed != 0 {
			e.catchUp(a, s, st, now)
		}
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
	st.Cursor, st.Missed = slot.UnixMilli(), 0 // only the latest slot is caught up
	e.db.SaveSched(a.cfg.ID, s.ID, st)
	delete(a.next, s.ID)
	a.dirty = true
	if fresh && r.Status == "queued" {
		e.enqueue(a, r)
	}
}

// catchUp repeats a slot that found no running container, at a slowing pace, until
// the agent was reached or the slot is too old.
func (e *Engine) catchUp(a *agent, s *spec.Schedule, st *store.SchedState, now time.Time) {
	slot := time.UnixMilli(st.Missed)
	ok := s.Catchup == "latest" && now.Sub(slot) <= s.CatchupWindow.D()
	if ok && (a.running[s.ID] != nil || now.Before(a.retry[s.ID].after)) {
		return
	}
	if ok {
		r := e.newRun(a, s, slot, "catchup", "", now)
		r.RunID += "-r" + rnd()
		r.Detail = "the container was not running at the time"
		if e.wokenToday(a, now) >= a.cfg.Limits.MaxRunsPerDay {
			r.Status, r.Reason = "skipped", "daily_limit"
		}
		if _, err := e.db.Insert(r); err != nil {
			log.Printf("agent=%s schedule=%s store: %v", a.cfg.ID, s.ID, err)
			return
		}
		if r.Status == "queued" {
			e.enqueue(a, r)
		}
	}
	st.Missed, a.dirty = 0, true
	e.db.SaveSched(a.cfg.ID, s.ID, st)
}

func (e *Engine) fireEvent(a *agent, s *spec.Schedule, st *store.SchedState, now time.Time) {
	if a.running[s.ID] != nil || now.UnixMilli()-st.LastEvt < a.cfg.Limits.MinEventGap.D().Milliseconds() || now.Before(a.retry[s.ID].after) {
		return // stays pending and is merged into the next run
	}
	n, oldest, newest, err := e.db.Waiting(a.cfg.ID, s.ID, s.On)
	if err != nil {
		log.Printf("agent=%s schedule=%s store: %v", a.cfg.ID, s.ID, err)
		return
	}
	if n == 0 {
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
	evs, err := e.db.Pending(a.cfg.ID, s.ID, s.On, eventBytes)
	if err != nil {
		log.Printf("agent=%s schedule=%s store: %v", a.cfg.ID, s.ID, err)
		return
	}
	b, _ := json.Marshal(evs)
	r := e.newRun(a, s, now, "event", "\n\n--- events ("+fmt.Sprint(len(evs))+") ---\n"+string(b), now)
	r.RunID += "-e" + rnd()
	if err := e.db.InsertWithEvents(r, evs); err != nil {
		log.Printf("agent=%s schedule=%s store: %v", a.cfg.ID, s.ID, err)
		return // the events are still pending
	}
	st.LastEvt = now.UnixMilli()
	e.db.SaveSched(a.cfg.ID, s.ID, st)
	a.pending[s.ID] = len(evs) < n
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

// held tells why a run that has not reached the agent yet must not go on, or "".
// Things may have changed since it was queued or while its guard was running.
func (e *Engine) held(a *agent, r *store.Run) string {
	if r.Cancel {
		return byRequest
	}
	if a.paused {
		return "paused"
	}
	if r.Trigger == "manual" {
		return ""
	}
	s, st := a.active.Get(r.Schedule), a.states[r.Schedule]
	switch {
	case s == nil || st == nil:
		return "removed"
	case !s.Enabled:
		return "disabled"
	case st.Paused != "":
		return "paused"
	case st.Tripped:
		return "tripped"
	case len(a.policy[s.ID]) > 0 || a.cfg.Limits.Lanes[r.Lane].Slots < 1:
		return "policy_blocked"
	}
	if r.Trigger == "event" {
		var was spec.Schedule
		json.Unmarshal([]byte(r.Snapshot), &was)
		if was.On != s.On {
			return "event_changed"
		}
	}
	return ""
}

const byRequest = "by_request"

// holdStatus is the status of a run that ends for a reason given by held.
func holdStatus(why string) string {
	if why == byRequest {
		return "cancelled"
	}
	return "skipped"
}

func (e *Engine) dispatch(now time.Time) {
	if len(e.queue) == 0 {
		return
	}
	var keep, start []*store.Run
	queue := e.queue
	e.queue = nil // a run that did not start is put back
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
		if a == nil {
			continue
		}
		key, why := r.Agent+"/"+r.Lane, e.held(a, r)
		switch {
		case why != "":
			e.finish(a, r, holdStatus(why), why, false)
		case r.Trigger != "event" && now.UnixMilli()-r.Created > a.cfg.Limits.QueueTimeout.D().Milliseconds():
			e.finish(a, r, "skipped", "queue_timeout", false)
		case now.UnixMilli() < r.NotBefore:
			keep = append(keep, r)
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
		} else { // keep the lock: the new runs would only queue up for it
			e.Spawn(func() { e.execute(a, cfg, r) })
		}
	}
}

// setter stores the exec ID and then gives the final word on the start. A pause
// that comes before this point holds the run back; after it, the run counts as
// started and goes on.
func (e *Engine) setter(a *agent, r *store.Run) func(string, string) error {
	return func(id, dir string) error {
		e.mu.Lock()
		r.ExecID, r.Dir = id, dir
		err := e.db.Save(r)
		guard := r.Phase == "guard"
		e.mu.Unlock()
		if err == nil && !guard { // a guard is simply repeated after a crash
			err = e.db.Sync() // without the lock: the disk may be slow
		}
		if err != nil {
			return err
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if why := e.held(a, r); why != "" {
			return errors.New(why)
		}
		return nil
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
		o := e.ex.Do(e.ctx, cfg, r, s.Guard.Command, "", e.Now().Add(s.Guard.Timeout.D()), e.setter(a, r))
		e.mu.Lock()
		cancel := r.Cancel
		e.mu.Unlock()
		switch {
		case cancel && o.Kind != "shutdown" && o.Kind != "unkillable": // however the guard ended
			e.done(a, r, "cancelled", byRequest, false)
			return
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
	woke := e.Now()
	why := e.held(a, r)
	if why == "" && r.Trigger != "manual" && e.wokenToday(a, woke) >= a.cfg.Limits.MaxRunsPerDay {
		why = "daily_limit"
	}
	if why != "" {
		e.end(a, r, holdStatus(why), why, false)
		e.mu.Unlock()
		return
	}
	guardDir := r.Dir
	if st := a.states[r.Schedule]; r.Trigger == "event" && st != nil {
		st.LastEvt = woke.UnixMilli() // the gap runs from here, not from when it was queued
		e.db.SaveSched(r.Agent, r.Schedule, st)
	}
	cfg = a.cfg // it may have changed while the guard was running
	// Counted from now on, so that runs starting together cannot pass the limit;
	// settle takes it back if the agent was not reached.
	r.Phase, r.Woke, r.WokeAt, r.ExecID, r.Dir = "main", true, woke.UnixMilli(), "", ""
	d := woke.Add(s.EffectiveTimeout(cfg.Limits))
	r.Deadline = d.UnixMilli()
	err := e.db.Save(r)
	a.dirty = true
	e.mu.Unlock()
	if guardDir != "" {
		e.ex.Clean(r.Agent, guardDir, nil)
	}
	if err != nil { // it would not be counted
		e.settle(a, r, Outcome{Kind: "never_started", Detail: err.Error()}, "")
		return
	}
	e.settle(a, r, e.ex.Do(e.ctx, cfg, r, cfg.Command, input, d, e.setter(a, r)), "")
}

// clean removes the files of a run once nothing can undo its stored outcome.
func (e *Engine) clean(r *store.Run) {
	e.mu.Lock()
	dir, stored := r.Dir, r.Stored
	e.mu.Unlock()
	if !stored || dir == "" {
		return
	}
	if err := e.db.Sync(); err != nil {
		e.mu.Lock()
		e.unclean = append(e.unclean, r)
		e.mu.Unlock()
		return
	}
	e.ex.Clean(r.Agent, dir, nil)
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
	if r.Cancel && (o.Kind == "never_started" || o.Kind == "unavailable" || o.Kind == "start_failed") {
		o.Kind, r.Woke, r.WokeAt = "cancelled", false, 0 // do not try again what a person stopped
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
		e.done(a, r, "cancelled", byRequest, false)
	case "unavailable": // not the agent's fault: keep it out of the breakers and the daily limit
		e.mu.Lock()
		r.Woke, r.WokeAt = false, 0
		e.mu.Unlock()
		e.done(a, r, "failure", "container_unavailable", false)
	case "start_failed": // it never saw the prompt, but somebody has to repair the command
		e.mu.Lock()
		r.Woke, r.WokeAt = false, 0
		e.mu.Unlock()
		e.done(a, r, "failure", o.Kind, true)
	case "interrupted":
		e.done(a, r, "interrupted", "container_restarted", false)
	case "never_started":
		e.mu.Lock()
		e.live--
		r.Status, r.Phase, r.ExecID, r.Dir, r.Woke, r.WokeAt = "queued", "", "", "", false, 0
		r.NotBefore = e.Now().Add(min(time.Second<<min(r.Tries, 10), startRetryMax)).UnixMilli()
		r.Tries++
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

// finish ends a run. Until the outcome is stored the run keeps its files and its
// place in a.running, so a crash can still find the result and nothing overtakes it.
func (e *Engine) finish(a *agent, r *store.Run, status, reason string, counts bool) error {
	r.Status, r.Reason, r.Ended, r.CountsFail, r.Phase, r.Stalled = status, reason, e.Now().UnixMilli(), counts, "", false
	r.Input = "" // the prompt snapshot stays; payloads live in events
	a.dirty = true
	err := e.commit(a, r)
	if err != nil {
		log.Printf("run=%s store: %v; trying again", r.RunID, err)
		e.ended = append(e.ended, r)
	}
	return err
}

func (e *Engine) commit(a *agent, r *store.Run) error {
	// An event that never reached the agent stays pending. A guard that said no,
	// or a person who cancelled, has dealt with it.
	release := r.Trigger == "event" && !r.Woke && r.Reason != "guard_false" && r.Status != "cancelled"
	timed := r.Trigger == "schedule" || r.Trigger == "catchup"
	var was spec.Schedule // as it was when the run was created
	json.Unmarshal([]byte(r.Snapshot), &was)
	cur := a.active.Get(r.Schedule)
	var next *store.SchedState
	st := a.states[r.Schedule]
	if st != nil {
		c := *st
		next = &c
		if release {
			next.LastEvt = 0 // no wake-up, so no gap to keep; the retry has its own pace
		}
		switch {
		case r.Status == "success" || r.Status == "no_op":
			next.Fails = 0
		case r.Status == "blocked":
			next.Paused = "blocked"
		case r.CountsFail:
			// A run started from an older version must not trip the edited one.
			if cur != nil && was.ContentHash() == cur.ContentHash() {
				if next.Fails++; next.Fails >= a.cfg.Limits.MaxConsecutiveFailures {
					next.Tripped = true
				}
			}
		}
		if timed {
			next.Missed = 0
			if !r.Woke && (r.Reason == "container_unavailable" || r.Status == "interrupted") && cur != nil && cur.Catchup == "latest" && cur.TimingKey() == was.TimingKey() {
				next.Missed = r.ScheduledFor
			}
		}
	}
	if err := e.db.Finish(r, release, next); err != nil {
		return err
	}
	r.Stored = true
	if next != nil {
		*st = *next
	}
	if a.running[r.Schedule] == r {
		delete(a.running, r.Schedule)
	}
	if r.Status != "skipped" {
		a.last[r.Schedule] = r
	}
	if release {
		a.pending[r.Schedule] = true
	}
	if release && r.Status != "skipped" || timed && next != nil && next.Missed != 0 {
		t := a.retry[r.Schedule]
		t.after = e.Now().Add(min(eventRetryMin<<min(t.n, 10), eventRetryMax))
		t.n++
		a.retry[r.Schedule] = t
	} else if r.Woke || timed {
		delete(a.retry, r.Schedule)
	}
	a.dirty = true
	if r.CountsFail && !a.paused {
		from := max(e.dayStart(a, e.Now()), a.failSince)
		if e.db.Count(`SELECT count(*) FROM runs WHERE agent=? AND created>=? AND ended>=? AND counts_failure=1`, a.cfg.ID, from-86400000, from) >= a.cfg.Limits.MaxFailuresPerDay {
			e.pause(a, "daily_failures")
		}
	}
	log.Printf("run=%s status=%s reason=%s", r.RunID, r.Status, r.Reason)
	return nil
}

// storeAgain repeats writes that failed, for as long as it takes. It returns the
// cleaning that is due now, to be done without the lock.
func (e *Engine) storeAgain(now time.Time) (clean []func()) {
	if now.Before(e.again) {
		return nil
	}
	e.again = now.Add(time.Second)
	for _, a := range e.agents {
		if a.unsaved {
			a.unsaved = e.db.SetPause(a.cfg.ID, true, a.reason, a.failSince, nil) != nil
		}
		for id := range a.resave {
			if e.db.SaveSchedNow(a.cfg.ID, id, a.states[id]) == nil {
				delete(a.resave, id)
			}
		}
	}
	for _, r := range e.unclean {
		clean = append(clean, func() { e.clean(r) })
	}
	e.unclean = nil
	var keep []*store.Run
	for _, r := range e.ended {
		if e.commit(e.agents[r.Agent], r) != nil {
			keep = append(keep, r)
		} else {
			clean = append(clean, func() { e.clean(r) })
		}
	}
	e.ended = keep
	return clean
}

// pause holds the agent at once, even if that cannot be stored yet.
func (e *Engine) pause(a *agent, reason string) error {
	a.paused, a.reason, a.dirty = true, reason, true
	err := e.db.SetPause(a.cfg.ID, true, reason, a.failSince, nil)
	a.unsaved = err != nil
	log.Printf("agent=%s paused: %s", a.cfg.ID, reason)
	return err
}

// Recover continues what a previous scheduler process left behind.
func (e *Engine) Recover() error {
	resume, err := e.recover()
	e.start(resume...)
	return err
}

func (e *Engine) recover() (resume []func(), err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, err := e.db.Runs(`status IN ('queued','running') ORDER BY created`)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	for _, r := range rs {
		if r.Status == "running" && r.Phase == "main" {
			keep[r.Dir] = true
		}
	}
	if err := e.db.Sync(); err != nil { // the outcomes may not be on the disk yet
		log.Printf("old run files stay for now: %v", err)
	} else {
		for _, id := range e.order {
			e.ex.Clean(id, "", keep)
		}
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
			resume = append(resume, func() { defer e.clean(r); e.settle(a, r, e.ex.Resume(e.ctx, cfg, r), "") })
			continue
		}
		// Queued, or stopped before the agent itself was started: safe to run.
		r.Status, r.Phase, r.ExecID, r.Dir, r.Woke, r.WokeAt = "queued", "", "", "", false, 0
		e.db.Save(r)
		e.queue = append(e.queue, r)
	}
	return resume, nil
}
