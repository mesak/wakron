package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"wakron/internal/docker"
	"wakron/internal/spec"
	"wakron/internal/store"
)

const (
	helper    = "/schedule-bin/wakron-exec"
	runMount  = "/schedule-run"
	killGrace = 5 * time.Second
	backstop  = 5 * time.Second // on top of killGrace, before reaping from outside
)

// Docker runs wakron-exec in the container and follows it through files in the
// mounted run directory. No stream is held open, so nothing is lost when the
// scheduler restarts.
type Docker struct {
	C     *docker.Client
	Dir   string
	Stall func(agent string) time.Duration
	seen  sync.Map // run_id -> last output time
}

func (d *Docker) root(agent string) (*os.Root, error) {
	return os.OpenRoot(filepath.Join(d.Dir, "agents", agent, "runs"))
}

func readIn(r *os.Root, name string, limit int64) ([]byte, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return io.ReadAll(io.LimitReader(f, limit))
}

// createIn makes a new file. It never follows, reuses or waits on something the
// agent put there first, such as a FIFO.
func createIn(r *os.Root, name string, b []byte) error {
	f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}

func (d *Docker) Do(ctx context.Context, a AgentCfg, r *store.Run, cmd []string, input string, deadline time.Time, set func(string, string) error) Outcome {
	c, err := d.C.Container(ctx, a.Container)
	if ctx.Err() != nil {
		return Outcome{Kind: "shutdown"}
	} else if err != nil {
		return Outcome{Kind: "unavailable", Detail: "container not found or Docker not reachable"}
	}
	if !c.State.Running || c.State.Paused {
		return Outcome{Kind: "unavailable", Detail: "container is not running"}
	}
	root, err := d.root(a.ID)
	if err != nil {
		return Outcome{Kind: "unavailable", Detail: err.Error()}
	}
	defer root.Close()
	dir := time.Now().UTC().Format("20060102T150405") + "-" + rnd() + rnd()
	env := []string{spec.RunEnv + "=" + r.RunID}
	sp, _ := json.Marshal(spec.RunSpec{RunID: r.RunID, Command: cmd, Workdir: a.Workdir, Deadline: deadline.UnixMilli(),
		GraceMS: killGrace.Milliseconds(), MaxOutput: a.Limits.MaxOutputBytes,
		Env: []string{"SCHEDULE_ID=" + r.Schedule, "RUN_ID=" + r.RunID, "RUN_TRIGGER=" + r.Trigger, "SCHEDULED_FOR=" + time.UnixMilli(r.ScheduledFor).UTC().Format(time.RFC3339)}})
	err = root.Mkdir(dir, 0o755)
	if err == nil {
		err = createIn(root, dir+"/spec.json", sp)
	}
	if err == nil {
		err = createIn(root, dir+"/input", []byte(input))
	}
	if err != nil {
		return Outcome{Kind: "unavailable", Detail: "run directory: " + err.Error()}
	}
	id, err := d.C.CreateExec(ctx, a.Container, a.User, env, []string{helper, "run", runMount + "/" + dir})
	if err != nil {
		root.RemoveAll(dir)
		if ctx.Err() != nil {
			return Outcome{Kind: "shutdown"}
		}
		return Outcome{Kind: "unavailable", Detail: err.Error()}
	}
	if err := set(id, dir); err != nil {
		root.RemoveAll(dir)
		return Outcome{Kind: "never_started", Detail: err.Error()}
	}
	if err := d.C.StartExec(ctx, id); err != nil && ctx.Err() == nil && d.idle(ctx, id) {
		root.RemoveAll(dir) // should it start after all, wakron-exec finds no spec and stops
		return Outcome{Kind: "unavailable", Detail: err.Error()}
	}
	// Any other error leaves it open whether the command started: wait finds out.
	return d.wait(ctx, root, a, r, id, dir, deadline, c)
}

// idle reports that an exec certainly did not start. Not being able to ask is not
// an answer. The start request may still be in flight, so look twice.
func (d *Docker) idle(ctx context.Context, id string) bool {
	for i := range 2 {
		x, err := d.C.InspectExec(ctx, id)
		if err != nil || x.Running || x.Pid != 0 {
			return false
		}
		if x.ExitCode != nil { // Docker's own codes for "could not start it"
			return *x.ExitCode == 126 || *x.ExitCode == 127
		}
		if i == 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(2 * time.Second):
			}
		}
	}
	return true
}

func (d *Docker) Resume(ctx context.Context, a AgentCfg, r *store.Run) Outcome {
	root, err := d.root(a.ID)
	if err != nil {
		return Outcome{Kind: "interrupted", Detail: err.Error()}
	}
	defer root.Close()
	if d.idle(ctx, r.ExecID) {
		root.RemoveAll(r.Dir)
		return Outcome{Kind: "never_started"}
	}
	var c docker.Container
	c.State.StartedAt = time.UnixMilli(r.Started) // any later start means a restart
	return d.wait(ctx, root, a, r, r.ExecID, r.Dir, time.UnixMilli(r.Deadline), c)
}

const shownOutput = 64 << 10 // how much of the end of the output is kept with the run

func parseResult(b []byte, deadline time.Time) (Outcome, bool) {
	var res spec.RunResult
	if json.Unmarshal(b, &res) != nil {
		return Outcome{}, false
	}
	o := Outcome{Kind: res.Outcome, Exit: res.ExitCode, Detail: res.Error, Cut: res.StdoutBytes > shownOutput}
	switch late := deadline.Add(killGrace + backstop); o.Kind { // written inside the container: accept known values only
	case "timeout", "cancelled", "start_failed":
	case "exited":
		if time.Now().After(late) && (res.EndedAt.IsZero() || res.EndedAt.After(late)) {
			o.Kind = "timeout"
		}
	default:
		o = Outcome{Kind: "supervisor_killed", Exit: -1, Detail: "invalid result"}
	}
	return o, true
}

func (d *Docker) wait(ctx context.Context, root *os.Root, a AgentCfg, r *store.Run, execID, dir string, deadline time.Time, c0 docker.Container) Outcome {
	runID := r.RunID
	defer d.seen.Delete(runID)
	delay, inspectAt, reaped, gone := 50*time.Millisecond, time.Now().Add(time.Second), 0, 0
	d.seen.Store(runID, time.Now())
	var frozen time.Time // last seen paused by `docker pause`, after the deadline
	var done *Outcome
	for {
		select {
		case <-ctx.Done():
			return Outcome{Kind: "shutdown"}
		case <-time.After(delay):
		}
		delay = min(delay*5/4, time.Second)
		// The agent can write this file too. It counts once wakron-exec, which writes
		// it last, is gone; until then the slot stays taken.
		if b, err := readIn(root, dir+"/result.json", 64<<10); err == nil {
			if o, ok := parseResult(b, deadline); ok {
				if done == nil { // look at once, then at the usual pace
					inspectAt, delay = time.Time{}, 50*time.Millisecond
				}
				done = &o
			}
		}
		if b, err := readIn(root, dir+"/progress.json", 4<<10); err == nil {
			var p spec.Progress
			if json.Unmarshal(b, &p) == nil {
				d.seen.Store(runID, p.LastOutput)
			}
		}
		now := time.Now()
		if now.Before(inspectAt) {
			continue
		}
		inspectAt = now.Add(2 * time.Second)
		if done != nil {
			inspectAt = now // delay sets the pace
		}
		x, err := d.C.InspectExec(ctx, execID)
		if err != nil && !errors.Is(err, docker.ErrNotFound) {
			continue // Docker is unreachable: the run may well be fine
		}
		if err != nil || !x.Running {
			if done != nil {
				if b, err := readIn(root, dir+"/result.json", 64<<10); err == nil {
					if o, ok := parseResult(b, deadline); ok {
						done = &o
					}
				}
				if err != nil || x.ExitCode == nil || *x.ExitCode != 0 { // it did not end by itself, so it cleaned up nothing
					if err == nil { // and the result is not its own
						if done = &(Outcome{Kind: "supervisor_killed", Exit: -1, Detail: "wakron-exec did not finish"}); now.After(deadline) {
							done.Kind = "timeout"
						}
					}
					return d.cleanup(ctx, root, a, r, dir, *done, c0)
				}
				return d.collect(root, a, r, dir, *done)
			}
			if gone++; gone < 2 { // give the result file one more look
				inspectAt = now
				continue
			}
			c, err := d.C.Container(ctx, a.Container)
			if err != nil && !errors.Is(err, docker.ErrNotFound) {
				continue
			}
			if err != nil || restarted(c, c0) {
				return d.collect(root, a, r, dir, Outcome{Kind: "interrupted", Exit: -1})
			}
			if err == nil && x.Pid == 0 && x.ExitCode == nil && d.idle(ctx, execID) {
				root.RemoveAll(dir)
				return Outcome{Kind: "never_started"}
			}
			k := "supervisor_killed"
			if now.After(deadline) {
				k = "timeout"
			}
			return d.cleanup(ctx, root, a, r, dir, Outcome{Kind: k, Exit: -1, Detail: "wakron-exec ended without a result"}, c0)
		}
		if now.After(deadline.Add(killGrace + backstop)) {
			// Nothing can be killed in a paused container; once it goes on,
			// wakron-exec gets its chance to stop the run first.
			if c, err := d.C.Container(ctx, a.Container); err == nil && c.State.Paused {
				frozen = now
			}
			if now.Before(frozen.Add(killGrace + backstop)) {
				continue
			}
			if reaped++; reaped > 5 {
				return d.collect(root, a, r, dir, Outcome{Kind: "unkillable", Exit: -1})
			}
			d.reap(ctx, a, runID)
		}
	}
}

// restarted reports that nothing from the time of c0 can still be running.
func restarted(c, c0 docker.Container) bool {
	return !c.State.Running || c.State.StartedAt.After(c0.State.StartedAt) && !c0.State.StartedAt.IsZero()
}

// cleanup ends a run whose wakron-exec is gone. The slot is only given back once
// no process of the run is left; if that cannot be confirmed the run is unkillable.
func (d *Docker) cleanup(ctx context.Context, root *os.Root, a AgentCfg, r *store.Run, dir string, o Outcome, c0 docker.Container) Outcome {
	for tries := 0; ; {
		if d.reap(ctx, a, r.RunID) == nil {
			return d.collect(root, a, r, dir, o)
		}
		c, err := d.C.Container(ctx, a.Container)
		switch {
		case ctx.Err() != nil:
			return Outcome{Kind: "shutdown"}
		case errors.Is(err, docker.ErrNotFound) || err == nil && restarted(c, c0):
			return d.collect(root, a, r, dir, o)
		case err == nil && !c.State.Paused: // otherwise it says nothing about the processes
			tries++
		}
		if tries >= 5 {
			return d.collect(root, a, r, dir, Outcome{Kind: "unkillable", Exit: -1, Detail: "wakron-exec is gone, but its processes may still be running"})
		}
		select {
		case <-ctx.Done():
			return Outcome{Kind: "shutdown"}
		case <-time.After(time.Second):
		}
	}
}

// reap kills everything that carries this run's ID, including a frozen wakron-exec.
// It returns nil once nothing of it is left.
func (d *Docker) reap(ctx context.Context, a AgentCfg, runID string) error {
	id, err := d.C.CreateExec(ctx, a.Container, a.User, nil, []string{helper, "reap", runID})
	if err != nil {
		return err
	}
	if err := d.C.StartExec(ctx, id); err != nil {
		return err
	}
	for range 30 {
		x, err := d.C.InspectExec(ctx, id)
		if err != nil {
			return err
		}
		if !x.Running && x.ExitCode != nil {
			if *x.ExitCode != 0 {
				return fmt.Errorf("reap ended with %d", *x.ExitCode)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("reap did not end")
}

func (d *Docker) collect(root *os.Root, a AgentCfg, r *store.Run, dir string, o Outcome) Outcome {
	guard := r.Phase == "guard"
	last := func(name, tail string, n int) string {
		b, _ := readIn(root, dir+"/"+tail, shownOutput)
		if b == nil {
			b, _ = readIn(root, dir+"/"+name, a.Limits.MaxOutputBytes)
		}
		return strings.ToValidUTF8(string(b[max(0, len(b)-n):]), "\uFFFD")
	}
	o.Stdout, o.Stderr = last("stdout", "tail", shownOutput), last("stderr", "tail.err", 4096)
	if st, err := root.Lstat(dir + "/stdout"); err == nil && st.Size() > shownOutput { // there may be no result to tell
		o.Cut = true
	}
	if guard { // its output becomes input, so the start counts; it is no output of the run
		b, _ := readIn(root, dir+"/stdout", 64<<10)
		o.Stdout, o.Cut = strings.ToValidUTF8(string(b), "\uFFFD"), false
		return o
	}
	out := filepath.Join(d.Dir, "state", "outputs", a.ID)
	os.MkdirAll(out, 0o750)
	for _, n := range []string{"stdout", "stderr"} {
		if b, err := readIn(root, dir+"/"+n, a.Limits.MaxOutputBytes); err == nil && len(b) > 0 {
			os.WriteFile(filepath.Join(out, strings.ReplaceAll(strings.TrimPrefix(r.RunID, a.ID+"/"), "/", "_")+"."+n), b, 0o640)
		}
	}
	return o
}

func (d *Docker) Clean(agent, only string, keep map[string]bool) {
	root, err := d.root(agent)
	if err != nil {
		return
	}
	defer root.Close()
	if only != "" {
		root.RemoveAll(only)
		return
	}
	es, _ := os.ReadDir(filepath.Join(d.Dir, "agents", agent, "runs"))
	for _, e := range es {
		if !keep[e.Name()] {
			root.RemoveAll(e.Name())
		}
	}
}

func (d *Docker) Cancel(a AgentCfg, r *store.Run) error {
	root, err := d.root(a.ID)
	if err != nil {
		return err
	}
	defer root.Close()
	if r.Dir == "" {
		return errors.New("the run is still starting; try again")
	}
	if err := createIn(root, r.Dir+"/cancel", nil); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil // whatever stands there already: wakron-exec only looks for the name
}

func (d *Docker) Stalled(r *store.Run) bool {
	v, ok := d.seen.Load(r.RunID)
	return ok && time.Since(v.(time.Time)) > d.Stall(r.Agent)
}
