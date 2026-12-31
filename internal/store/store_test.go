package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A database from before woke_at existed is upgraded once and keeps its runs.
func TestUpgradeAddsWokeAt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "db")
	d, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TABLE runs(
  run_id TEXT PRIMARY KEY, agent TEXT, schedule TEXT, scheduled_for INTEGER, trigger TEXT, lane TEXT,
  status TEXT, reason TEXT, phase TEXT, exec_id TEXT, dir TEXT, created INTEGER, started INTEGER, ended INTEGER,
  deadline INTEGER, exit_code INTEGER, woke INTEGER, counts_failure INTEGER, input TEXT, snapshot TEXT, output TEXT, detail TEXT);
INSERT INTO runs VALUES('a/woken','a','s',1,'schedule','default','success','','','','',10,20,30,40,0,1,0,'','','out','');
INSERT INTO runs VALUES('a/quiet','a','s',1,'schedule','default','skipped','guard_false','','','',10,20,30,40,0,0,0,'','','','');`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	for range 2 {
		db, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		rs, err := db.Runs(`1=1 ORDER BY run_id DESC`)
		if err != nil || len(rs) != 2 || rs[0].WokeAt != 20 || rs[0].Output != "out" || rs[1].WokeAt != 0 {
			t.Fatalf("upgrade: %v %+v", err, rs)
		}
		if err := db.Save(&Run{RunID: "a/new", Status: "success", Truncated: true}); err != nil {
			t.Fatal(err)
		}
		if f, err := db.FinishedRuns(`1=1`); err != nil || len(f) != 1 || f[0].Seq != 1 || !f[0].Truncated {
			t.Fatalf("finished after upgrade: %v %+v", err, f)
		}
		db.Exec(`DELETE FROM runs WHERE run_id='a/new'`)
		db.Prune(time.UnixMilli(0))
		if n, err := db.Finished(); err != nil || n != 1 {
			t.Fatalf("a number must never be used twice: %d %v", n, err)
		}
		db.Exec(`DELETE FROM sqlite_sequence`)
		db.Close()
	}
}

// Callers that wait at the same time share one flush.
func TestSyncIsShared(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	d.one.Lock() // the disk is busy
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := d.Sync(); err != nil {
				t.Error(err)
			}
		}()
	}
	for waiting := 0; waiting < 200; time.Sleep(time.Millisecond) {
		d.mu.Lock()
		if d.next != nil {
			waiting = d.next.n
		}
		d.mu.Unlock()
	}
	d.one.Unlock()
	wg.Wait()
	if d.flushN != 1 {
		t.Errorf("%d flushes for 200 callers", d.flushN)
	}
	if _, _, err := d.AddEvent("a", []string{"s"}, Event{ID: "1", Name: "n"}, time.Now(), 9); err != nil || d.flushN != 2 {
		t.Errorf("an accepted event must be flushed: %v, %d flushes", err, d.flushN)
	}
	os.Remove(d.path + "-wal")
	if d.Sync() == nil {
		t.Error("a failed flush must be reported")
	}
}
