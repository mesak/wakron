// Package store keeps everything the agent must not control: active versions,
// run history, pauses, breakers, trigger cursors and pending events.
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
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
  deadline INTEGER, exit_code INTEGER, woke INTEGER, counts_failure INTEGER, input TEXT, snapshot TEXT, output TEXT, detail TEXT, woke_at INTEGER DEFAULT 0);
CREATE INDEX IF NOT EXISTS runs_agent ON runs(agent, created);
CREATE INDEX IF NOT EXISTS runs_open ON runs(status) WHERE status IN ('queued','running');
CREATE TABLE IF NOT EXISTS events(agent TEXT, schedule TEXT, event_id TEXT, name TEXT, payload TEXT, received INTEGER, run_id TEXT DEFAULT '', PRIMARY KEY(agent, schedule, event_id));
CREATE INDEX IF NOT EXISTS events_pending ON events(agent, schedule) WHERE run_id='';
`

type DB struct{ *sql.DB }

func Open(path string) (*DB, error) {
	d, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	if _, err = d.Exec(schema); err == nil {
		err = migrate(d)
	}
	return &DB{d}, err
}

// migrate adds woke_at to databases created before it existed.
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
	Detail       string `json:"detail,omitempty"`
	Stalled      bool   `json:"stalled,omitempty"`
}

const cols = `run_id,agent,schedule,scheduled_for,trigger,lane,status,reason,phase,exec_id,dir,created,started,ended,deadline,exit_code,woke,counts_failure,input,snapshot,output,detail,woke_at`

func (r *Run) args() []any {
	return []any{r.RunID, r.Agent, r.Schedule, r.ScheduledFor, r.Trigger, r.Lane, r.Status, r.Reason, r.Phase, r.ExecID, r.Dir, r.Created, r.Started, r.Ended, r.Deadline, r.ExitCode, r.Woke, r.CountsFail, r.Input, r.Snapshot, r.Output, r.Detail, r.WokeAt}
}

// Insert reports false when this run already exists: the slot was handled before.
func (d *DB) Insert(r *Run) (bool, error) { return insert(d, r) }

type execer interface {
	Exec(string, ...any) (sql.Result, error)
}

const values = `(` + cols + `) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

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

// InsertWithEvents stores a run and hands it these events, or does neither.
func (d *DB) InsertWithEvents(r *Run, evs []Event) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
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
	return tx.Commit()
}

// SaveAndRelease stores a run that never reached the agent and makes its
// events pending again, or does neither.
func (d *DB) SaveAndRelease(r *Run) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := save(tx, r); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE events SET run_id='' WHERE run_id=?`, r.RunID); err != nil {
		return err
	}
	return tx.Commit()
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
		if err := rows.Scan(&r.RunID, &r.Agent, &r.Schedule, &r.ScheduledFor, &r.Trigger, &r.Lane, &r.Status, &r.Reason, &r.Phase, &r.ExecID, &r.Dir, &r.Created, &r.Started, &r.Ended, &r.Deadline, &r.ExitCode, &r.Woke, &r.CountsFail, &r.Input, &r.Snapshot, &r.Output, &r.Detail, &r.WokeAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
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

func (d *DB) AddVersion(agent, sha string, data []byte, at time.Time) error {
	_, err := d.Exec(`INSERT INTO versions(agent,sha,yaml,at) VALUES(?,?,?,?)`, agent, sha, data, at.UnixMilli())
	if err == nil {
		_, err = d.Exec(`DELETE FROM versions WHERE agent=? AND id NOT IN (SELECT id FROM versions WHERE agent=? ORDER BY id DESC LIMIT 50)`, agent, agent)
	}
	return err
}

func (d *DB) Versions(agent string, limit int) []Version {
	out := []Version{}
	rows, err := d.Query(`SELECT id,sha,at,yaml FROM versions WHERE agent=? ORDER BY id DESC LIMIT ?`, agent, limit)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var v Version
		rows.Scan(&v.ID, &v.SHA, &v.At, &v.YAML)
		out = append(out, v)
	}
	return out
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
	Policy  string `json:"-"`
}

func (d *DB) SchedStates(agent string) map[string]*SchedState {
	m := map[string]*SchedState{}
	rows, err := d.Query(`SELECT id,data FROM schedules WHERE agent=?`, agent)
	if err != nil {
		return m
	}
	defer rows.Close()
	for rows.Next() {
		var id, s string
		rows.Scan(&id, &s)
		st := &SchedState{}
		json.Unmarshal([]byte(s), st)
		m[id] = st
	}
	return m
}

func (d *DB) SaveSched(agent, id string, s *SchedState) error {
	b, _ := json.Marshal(s)
	_, err := d.Exec(`INSERT OR REPLACE INTO schedules(agent,id,data) VALUES(?,?,?)`, agent, id, string(b))
	return err
}

type Event struct{ ID, Name, Payload string }

func (d *DB) Pending(agent, sched string) (evs []Event, oldest, newest int64) {
	rows, err := d.Query(`SELECT event_id,name,payload,received FROM events WHERE agent=? AND schedule=? AND run_id='' ORDER BY received,event_id`, agent, sched)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var e Event
		var at int64
		rows.Scan(&e.ID, &e.Name, &e.Payload, &at)
		if oldest == 0 {
			oldest = at
		}
		newest = at
		evs = append(evs, e)
	}
	return
}
