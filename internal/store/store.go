// Package store keeps everything the agent must not control: active versions,
// run history, pauses, breakers, trigger cursors and pending events.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS versions(id INTEGER PRIMARY KEY, agent TEXT, sha TEXT, yaml BLOB, at INTEGER);
CREATE INDEX IF NOT EXISTS versions_agent ON versions(agent, id);
CREATE TABLE IF NOT EXISTS agents(agent TEXT PRIMARY KEY, paused INTEGER DEFAULT 0, reason TEXT DEFAULT '', failures_since INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS schedules(agent TEXT, id TEXT, data TEXT, PRIMARY KEY(agent,id));
CREATE TABLE IF NOT EXISTS runs(
  run_id TEXT PRIMARY KEY, agent TEXT, schedule TEXT, scheduled_for INTEGER, trigger TEXT, lane TEXT,
  status TEXT, reason TEXT, phase TEXT, exec_id TEXT, dir TEXT, created INTEGER, started INTEGER, ended INTEGER,
  deadline INTEGER, exit_code INTEGER, woke INTEGER, counts_failure INTEGER, input TEXT, snapshot TEXT, output TEXT, detail TEXT, woke_at INTEGER DEFAULT 0, cancel INTEGER DEFAULT 0, truncated INTEGER DEFAULT 0);
CREATE INDEX IF NOT EXISTS runs_agent ON runs(agent, created);
CREATE INDEX IF NOT EXISTS runs_open ON runs(status) WHERE status IN ('queued','running');
CREATE TABLE IF NOT EXISTS events(agent TEXT, schedule TEXT, event_id TEXT, name TEXT, payload TEXT, received INTEGER, run_id TEXT DEFAULT '', PRIMARY KEY(agent, schedule, event_id));
CREATE INDEX IF NOT EXISTS events_pending ON events(agent, schedule) WHERE run_id='';
CREATE INDEX IF NOT EXISTS events_waiting ON events(agent, schedule, name, received, event_id) WHERE run_id='';
-- Runs in the order in which their outcome was stored. AUTOINCREMENT: no number is used twice.
CREATE TABLE IF NOT EXISTS finished(seq INTEGER PRIMARY KEY AUTOINCREMENT, run_id TEXT UNIQUE);
-- The highest number whose run was deleted because of its age.
CREATE TABLE IF NOT EXISTS pruned(id INTEGER PRIMARY KEY CHECK(id=1), seq INTEGER);
CREATE TRIGGER IF NOT EXISTS runs_finished_insert AFTER INSERT ON runs WHEN NEW.status NOT IN ('queued','running')
BEGIN INSERT INTO finished(run_id) SELECT NEW.run_id WHERE NOT EXISTS (SELECT 1 FROM finished WHERE run_id=NEW.run_id); END;
CREATE TRIGGER IF NOT EXISTS runs_finished_update AFTER UPDATE OF status ON runs WHEN NEW.status NOT IN ('queued','running')
BEGIN INSERT INTO finished(run_id) SELECT NEW.run_id WHERE NOT EXISTS (SELECT 1 FROM finished WHERE run_id=NEW.run_id); END;
`

type DB struct {
	*sql.DB
	Unsafe bool // skip waiting for the disk; for simulations

	path   string
	mu     sync.Mutex
	next   *flush     // callers that wait for the next flush together
	one    sync.Mutex // one flush at a time
	dirOK  bool
	flushN int
}

type flush struct {
	n    int // callers
	done chan struct{}
	err  error
}

// ErrUnsynced means that a change was made and is visible, but that a power cut
// could still undo it. After any other error nothing was changed.
var ErrUnsynced = errors.New("stored, but a power cut could still undo it")

// Sync returns once everything committed so far would survive a power cut. SQLite
// itself does not wait for that here. It is needed where the outside world relies
// on the answer: a command is about to start, an event was accepted, a pause was
// confirmed, the files of a finished run are about to go. Losing any other write
// only means working it out again.
//
// Callers that arrive together share one flush, so many runs can start at once.
func (d *DB) Sync() error {
	if d.Unsafe {
		return nil
	}
	d.mu.Lock()
	f, first := d.next, d.next == nil
	if first {
		f = &flush{done: make(chan struct{})}
		d.next = f
	}
	f.n++
	d.mu.Unlock()
	if first {
		d.one.Lock()
		d.mu.Lock()
		d.next = nil // later callers may have written after this flush began
		d.mu.Unlock()
		f.err = d.flush()
		d.one.Unlock()
		close(f.done)
	}
	<-f.done
	if f.err != nil {
		return fmt.Errorf("%w: %v", ErrUnsynced, f.err)
	}
	return nil
}

// HoldSync makes Sync wait until release is called, like a slow disk. For tests.
func (d *DB) HoldSync() (release func()) {
	d.Unsafe = false
	d.one.Lock()
	return d.one.Unlock
}

// flush needs only the write-ahead log: SQLite flushes the database file itself
// before it reuses the log.
func (d *DB) flush() error {
	d.flushN++
	if err := fsync(d.path + "-wal"); err != nil {
		return err
	}
	if !d.dirOK { // the log is a new file; its name must be on the disk as well
		if err := fsync(filepath.Dir(d.path)); err != nil {
			return err
		}
		d.dirOK = true
	}
	return nil
}

func fsync(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func Open(path string) (*DB, error) {
	d, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	if _, err = d.Exec(schema); err == nil {
		err = migrate(d)
	}
	return &DB{DB: d, path: path}, err
}

// migrate adds columns to databases created before they existed.
func migrate(d *sql.DB) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('runs') WHERE name='woke_at'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := tx.Exec(`ALTER TABLE runs ADD COLUMN woke_at INTEGER DEFAULT 0`); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE runs SET woke_at=started WHERE woke=1`); err != nil {
			return err
		}
	}
	for _, c := range []string{"cancel", "truncated"} {
		if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('runs') WHERE name=?`, c).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := tx.Exec(`ALTER TABLE runs ADD COLUMN ` + c + ` INTEGER DEFAULT 0`); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS runs_woke ON runs(agent, woke_at) WHERE woke=1`); err != nil {
		return err
	}
	return tx.Commit()
}

type Run struct {
	RunID        string `json:"run_id"`
	Agent        string `json:"agent_id"`
	Schedule     string `json:"schedule_id"`
	ScheduledFor int64  `json:"scheduled_for_ms"`
	Trigger      string `json:"trigger"`
	Lane         string `json:"lane"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	Phase        string `json:"phase,omitempty"`
	ExecID       string `json:"-"`
	Dir          string `json:"-"`
	Created      int64  `json:"created_ms"`
	Started      int64  `json:"started_ms,omitempty"`
	Ended        int64  `json:"ended_ms,omitempty"`
	Deadline     int64  `json:"deadline_ms,omitempty"`
	ExitCode     int    `json:"exit_code"`
	Woke         bool   `json:"woke_agent"`
	WokeAt       int64  `json:"woke_ms,omitempty"`
	CountsFail   bool   `json:"-"`
	Input        string `json:"-"`
	Snapshot     string `json:"-"`
	Output       string `json:"output,omitempty"`
	Truncated    bool   `json:"output_truncated,omitempty"` // Output is only the end
	Detail       string `json:"detail,omitempty"`
	Stalled      bool   `json:"stalled,omitempty"`
	Cancel       bool   `json:"cancel_requested,omitempty"` // a person asked to stop it

	// Only in memory.
	Stored    bool  `json:"-"` // the outcome is in the database, so its files may go
	Tries     int   `json:"-"`
	NotBefore int64 `json:"-"`
}

const cols = `run_id,agent,schedule,scheduled_for,trigger,lane,status,reason,phase,exec_id,dir,created,started,ended,deadline,exit_code,woke,counts_failure,input,snapshot,output,detail,woke_at,cancel,truncated`

func (r *Run) args() []any {
	return []any{r.RunID, r.Agent, r.Schedule, r.ScheduledFor, r.Trigger, r.Lane, r.Status, r.Reason, r.Phase, r.ExecID, r.Dir, r.Created, r.Started, r.Ended, r.Deadline, r.ExitCode, r.Woke, r.CountsFail, r.Input, r.Snapshot, r.Output, r.Detail, r.WokeAt, r.Cancel, r.Truncated}
}

// fields are the places to read cols into.
func (r *Run) fields() []any {
	return []any{&r.RunID, &r.Agent, &r.Schedule, &r.ScheduledFor, &r.Trigger, &r.Lane, &r.Status, &r.Reason, &r.Phase, &r.ExecID, &r.Dir, &r.Created, &r.Started, &r.Ended, &r.Deadline, &r.ExitCode, &r.Woke, &r.CountsFail, &r.Input, &r.Snapshot, &r.Output, &r.Detail, &r.WokeAt, &r.Cancel, &r.Truncated}
}

// Insert reports false when this run already exists: the slot was handled before.
func (d *DB) Insert(r *Run) (bool, error) { return insert(d, r) }

type execer interface {
	Exec(string, ...any) (sql.Result, error)
}

const values = `(` + cols + `) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

func insert(d execer, r *Run) (bool, error) {
	x, err := d.Exec(`INSERT OR IGNORE INTO runs`+values, r.args()...)
	if err != nil {
		return false, err
	}
	n, _ := x.RowsAffected()
	return n == 1, nil
}

func (d *DB) Save(r *Run) error { return save(d, r) }

func save(d execer, r *Run) error {
	_, err := d.Exec(`INSERT OR REPLACE INTO runs`+values, r.args()...)
	return err
}

func (d *DB) durably(f func(*sql.Tx) error) error {
	if err := d.atomic(f); err != nil {
		return err
	}
	return d.Sync()
}

func (d *DB) atomic(f func(*sql.Tx) error) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// InsertWithEvents stores a run and hands it these events, or does neither.
func (d *DB) InsertWithEvents(r *Run, evs []Event) error {
	return d.atomic(func(tx *sql.Tx) error {
		if ok, err := insert(tx, r); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("run %s already exists", r.RunID)
		}
		for _, v := range evs {
			x, err := tx.Exec(`UPDATE events SET run_id=? WHERE agent=? AND schedule=? AND event_id=? AND run_id=''`, r.RunID, r.Agent, r.Schedule, v.ID)
			if err != nil {
				return err
			}
			if n, err := x.RowsAffected(); err != nil || n != 1 {
				return fmt.Errorf("event %s is no longer pending", v.ID)
			}
		}
		return nil
	})
}

// Finish stores the outcome of a run together with what it means for the
// schedule. With release, its events become pending again: the agent never saw them.
func (d *DB) Finish(r *Run, release bool, st *SchedState) error {
	return d.atomic(func(tx *sql.Tx) error {
		if err := save(tx, r); err != nil {
			return err
		}
		if release {
			if _, err := tx.Exec(`UPDATE events SET run_id='' WHERE run_id=?`, r.RunID); err != nil {
				return err
			}
		}
		if st != nil {
			return saveSched(tx, r.Agent, r.Schedule, st)
		}
		return nil
	})
}

// AddEvent queues one event for all these schedules, or for none. It returns how
// many of them had not seen it yet; full reports that one holds max events already.
func (d *DB) AddEvent(agent string, scheds []string, ev Event, at time.Time, max int) (added int, full bool, err error) {
	err = d.durably(func(tx *sql.Tx) error {
		for _, s := range scheds {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM events WHERE agent=? AND schedule=? AND name=? AND run_id=''`, agent, s, ev.Name).Scan(&n); err != nil {
				return err
			}
			x, err := tx.Exec(`INSERT OR IGNORE INTO events(agent,schedule,event_id,name,payload,received) VALUES(?,?,?,?,?,?)`, agent, s, ev.ID, ev.Name, ev.Payload, at.UnixMilli())
			if err != nil {
				return err
			}
			k, _ := x.RowsAffected()
			if k > 0 && n >= max {
				full = true
				return fmt.Errorf("schedule %s has too many pending events", s)
			}
			added += int(k)
		}
		return nil
	})
	return added, full, err
}

func setPause(d execer, agent string, paused bool, reason string, failSince int64) error {
	_, err := d.Exec(`UPDATE agents SET paused=?, reason=?, failures_since=? WHERE agent=?`, paused, reason, failSince, agent)
	return err
}

// SetPause stores the agent's pause, together with these schedule states if any.
func (d *DB) SetPause(agent string, paused bool, reason string, failSince int64, sts map[string]*SchedState) error {
	return d.durably(func(tx *sql.Tx) error {
		if err := setPause(tx, agent, paused, reason, failSince); err != nil {
			return err
		}
		return saveScheds(tx, agent, sts)
	})
}

func (d *DB) Runs(where string, args ...any) ([]*Run, error) {
	rows, err := d.Query(`SELECT `+cols+` FROM runs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Run{}
	for rows.Next() {
		r := &Run{}
		if err := rows.Scan(r.fields()...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Finished is the number of the latest outcome.
func (d *DB) Finished() (seq int64, err error) {
	err = d.QueryRow(`SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='finished'),0)`).Scan(&seq)
	return
}

// Pruned is the highest number whose run was deleted; a reader before it missed something.
func (d *DB) Pruned() (seq int64, err error) {
	err = d.QueryRow(`SELECT coalesce(max(seq),0) FROM pruned`).Scan(&seq)
	return
}

type FinishedRun struct {
	Seq int64
	*Run
}

// FinishedRuns selects from finished f and runs r.
func (d *DB) FinishedRuns(where string, args ...any) ([]FinishedRun, error) {
	rows, err := d.Query(`SELECT f.seq,r.`+strings.ReplaceAll(cols, ",", ",r.")+` FROM finished f JOIN runs r ON r.run_id=f.run_id WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FinishedRun{}
	for rows.Next() {
		x := FinishedRun{Run: &Run{}}
		if err := rows.Scan(append([]any{&x.Seq}, x.fields()...)...); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Prune forgets runs created before this time.
func (d *DB) Prune(before time.Time) error {
	return d.atomic(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM runs WHERE created<? AND status NOT IN ('queued','running')`, before.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO pruned SELECT 1, max(seq) FROM
			(SELECT seq FROM finished WHERE run_id NOT IN (SELECT run_id FROM runs) UNION ALL SELECT seq FROM pruned) HAVING max(seq) IS NOT NULL`); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM finished WHERE run_id NOT IN (SELECT run_id FROM runs)`)
		return err
	})
}

func (d *DB) Count(q string, args ...any) int {
	var n int
	d.QueryRow(q, args...).Scan(&n)
	return n
}

type Version struct {
	ID   int64  `json:"version"`
	SHA  string `json:"sha256"`
	At   int64  `json:"applied_ms"`
	YAML string `json:"yaml,omitempty"`
}

// Apply makes a version the active one, together with the schedule states that
// belong to it, or changes nothing. drop lists schedules to forget altogether.
func (d *DB) Apply(agent, sha string, data []byte, at time.Time, sts map[string]*SchedState, drop []string) error {
	return d.durably(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO versions(agent,sha,yaml,at) VALUES(?,?,?,?)`, agent, sha, data, at.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM versions WHERE agent=? AND id NOT IN (SELECT id FROM versions WHERE agent=? ORDER BY id DESC LIMIT 50)`, agent, agent); err != nil {
			return err
		}
		for _, id := range drop {
			if _, err := tx.Exec(`DELETE FROM schedules WHERE agent=? AND id=?`, agent, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM events WHERE agent=? AND schedule=? AND run_id=''`, agent, id); err != nil {
				return err
			}
		}
		return saveScheds(tx, agent, sts)
	})
}

func (d *DB) Versions(agent string, limit int) ([]Version, error) {
	rows, err := d.Query(`SELECT id,sha,at,yaml FROM versions WHERE agent=? ORDER BY id DESC LIMIT ?`, agent, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Version{}
	for rows.Next() {
		var v Version
		if err := rows.Scan(&v.ID, &v.SHA, &v.At, &v.YAML); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SchedState survives edits to the YAML; it is keyed by schedule ID.
type SchedState struct {
	Timing  string `json:"timing"`
	Content string `json:"content"`
	Anchor  int64  `json:"anchor"`
	Cursor  int64  `json:"cursor"` // last slot already handled
	Fails   int    `json:"fails"`
	Tripped bool   `json:"tripped"`
	Paused  string `json:"paused"` // reason, empty when running
	Enabled bool   `json:"enabled"`
	LastEvt int64  `json:"last_event_run"`
	Blocked bool   `json:"blocked"`           // slots are being missed on purpose; do not replay them
	Missed  int64  `json:"missed,omitempty"`  // slot that found no running container and is to be caught up
	Removed int64  `json:"removed,omitempty"` // when it was taken out of the file
}

func (d *DB) SchedStates(agent string) (map[string]*SchedState, error) {
	rows, err := d.Query(`SELECT id,data FROM schedules WHERE agent=?`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]*SchedState{}
	for rows.Next() {
		var id, s string
		if err := rows.Scan(&id, &s); err != nil {
			return nil, err
		}
		st := &SchedState{}
		if err := json.Unmarshal([]byte(s), st); err != nil {
			return nil, err
		}
		m[id] = st
	}
	return m, rows.Err()
}

// SaveSchedNow is SaveSched for a change a person asked for.
func (d *DB) SaveSchedNow(agent, id string, s *SchedState) error {
	if err := saveSched(d, agent, id, s); err != nil {
		return err
	}
	return d.Sync()
}

func (d *DB) SaveSched(agent, id string, s *SchedState) error { return saveSched(d, agent, id, s) }

func saveSched(d execer, agent, id string, s *SchedState) error {
	b, _ := json.Marshal(s)
	_, err := d.Exec(`INSERT OR REPLACE INTO schedules(agent,id,data) VALUES(?,?,?)`, agent, id, string(b))
	return err
}

func saveScheds(d execer, agent string, sts map[string]*SchedState) error {
	for id, st := range sts {
		if err := saveSched(d, agent, id, st); err != nil {
			return err
		}
	}
	return nil
}

type Event struct{ ID, Name, Payload string }

// Waiting tells how many events wait for a schedule under the event name it listens
// to now, and since when. It reads no payload, so it is cheap to ask again and again.
func (d *DB) Waiting(agent, sched, name string) (n int, oldest, newest int64, err error) {
	err = d.QueryRow(`SELECT count(*),coalesce(min(received),0),coalesce(max(received),0) FROM events WHERE agent=? AND schedule=? AND name=? AND run_id=''`, agent, sched, name).Scan(&n, &oldest, &newest)
	return
}

// Pending returns the oldest of these events: as many as fit in max bytes of
// payload, but at least one.
func (d *DB) Pending(agent, sched, name string, max int) (evs []Event, err error) {
	rows, err := d.Query(`SELECT event_id,name,payload FROM events WHERE agent=? AND schedule=? AND name=? AND run_id='' ORDER BY received,event_id`, agent, sched, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for size := 0; rows.Next(); {
		var e Event
		if err := rows.Scan(&e.ID, &e.Name, &e.Payload); err != nil {
			return nil, err
		}
		if size += len(e.Payload); len(evs) > 0 && size > max {
			break
		}
		evs = append(evs, e)
	}
	return evs, rows.Err()
}
