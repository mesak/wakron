package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"wakebell/internal/docker"
	"wakebell/internal/spec"
	"wakebell/internal/store"
)

const (
	helper    = "/schedule-bin/wakebell-exec"
	runMount  = "/schedule-run"
	killGrace = 5 * time.Second
	backstop  = 5 * time.Second // on top of killGrace, before reaping from outside
)

// Docker runs wakebell-exec in the container and follows it through files in the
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

func (d *Docker) Do(ctx context.Context, a AgentCfg, r *store.Run, cmd []string, input string, deadline time.Time, set func(string, string)) Outcome {
	c, err := d.C.Container(ctx, a.Container)
	if err != nil {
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
		err = root.WriteFile(dir+"/spec.json", sp, 0o644)
	}
	if err == nil {
		err = root.WriteFile(dir+"/input", []byte(input), 0o644)
	}
	if err != nil {
		return Outcome{Kind: "unavailable", Detail: "run directory: " + err.Error()}
	}
	id, err := d.C.CreateExec(ctx, a.Container, a.User, env, []string{helper, "run", runMount + "/" + dir})
	if err != nil {
		root.RemoveAll(dir)
		return Outcome{Kind: "unavailable", Detail: err.Error()}
	}
	set(id, dir)
	if err := d.C.StartExec(ctx, id); err != nil && ctx.Err() == nil {
		if x, e2 := d.C.InspectExec(ctx, id); e2 != nil || (!x.Running && x.Pid == 0) {
			root.RemoveAll(dir)
			return Outcome{Kind: "unavailable", Detail: err.Error()}
		}
	}
	return d.wait(ctx, root, a, r.RunID, id, dir, deadline, c)
}

func (d *Docker) Resume(ctx context.Context, a AgentCfg, r *store.Run) Outcome {
	root, err := d.root(a.ID)
	if err != nil {
		return Outcome{Kind: "interrupted", Detail: err.Error()}
	}
	defer root.Close()
	if x, err := d.C.InspectExec(ctx, r.ExecID); err == nil && !x.Running && x.Pid == 0 && x.ExitCode == nil {
		time.Sleep(2 * time.Second) // the start request may still be in flight
		if x, err = d.C.InspectExec(ctx, r.ExecID); err == nil && !x.Running && x.Pid == 0 && x.ExitCode == nil {
			root.RemoveAll(r.Dir)
			return Outcome{Kind: "never_started"}
		}
	}
	var c docker.Container
	c.State.StartedAt = time.UnixMilli(r.Started) // any later start means a restart
	return d.wait(ctx, root, a, r.RunID, r.ExecID, r.Dir, time.UnixMilli(r.Deadline), c)
}

func (d *Docker) wait(ctx context.Context, root *os.Root, a AgentCfg, runID, execID, dir string, deadline time.Time, c0 docker.Container) Outcome {
	defer d.seen.Delete(runID)
	delay, inspectAt, reaped, gone := 50*time.Millisecond, time.Now().Add(time.Second), 0, 0
	d.seen.Store(runID, time.Now())
	for {
		select {
		case <-ctx.Done():
			return Outcome{Kind: "shutdown"}
		case <-time.After(delay):
		}
		delay = min(delay*5/4, time.Second)
		if b, err := readIn(root, dir+"/result.json", 64<<10); err == nil {
			var res spec.RunResult
			if json.Unmarshal(b, &res) == nil {
				o := Outcome{Kind: res.Outcome, Exit: res.ExitCode, Detail: res.Error}
				switch o.Kind { // written inside the container: accept known values only
				case "exited", "timeout", "cancelled", "start_failed":
				default:
					o = Outcome{Kind: "supervisor_killed", Exit: -1, Detail: "invalid result"}
				}
				if o.Kind == "exited" && time.Now().After(deadline.Add(killGrace+backstop)) && res.EndedAt.After(deadline.Add(killGrace+backstop)) {
					o.Kind = "timeout"
				}
				return d.collect(root, a, runID, dir, o)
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
		x, err := d.C.InspectExec(ctx, execID)
		if err != nil && !errors.Is(err, docker.ErrNotFound) {
			continue // Docker is unreachable: the run may well be fine
		}
		if err != nil || !x.Running {
			if gone++; gone < 2 { // give the result file one more look
				inspectAt = now
				continue
			}
			c, err := d.C.Container(ctx, a.Container)
			if err != nil && !errors.Is(err, docker.ErrNotFound) {
				continue
			}
			if err != nil || !c.State.Running || c.State.StartedAt.After(c0.State.StartedAt) && !c0.State.StartedAt.IsZero() {
				return d.collect(root, a, runID, dir, Outcome{Kind: "interrupted", Exit: -1})
			}
			d.reap(ctx, a, runID)
			k := "supervisor_killed"
			if now.After(deadline) {
				k = "timeout"
			}
			return d.collect(root, a, runID, dir, Outcome{Kind: k, Exit: -1, Detail: "wakebell-exec ended without a result"})
		}
		if now.After(deadline.Add(killGrace + backstop)) {
			if reaped++; reaped > 5 {
				return d.collect(root, a, runID, dir, Outcome{Kind: "unkillable", Exit: -1})
			}
			d.reap(ctx, a, runID)
		}
	}
}

// reap kills everything that carries this run's ID, including a frozen wakebell-exec.
func (d *Docker) reap(ctx context.Context, a AgentCfg, runID string) {
	if id, err := d.C.CreateExec(ctx, a.Container, a.User, nil, []string{helper, "reap", runID}); err == nil {
		d.C.StartExec(ctx, id)
	}
}

func (d *Docker) collect(root *os.Root, a AgentCfg, runID, dir string, o Outcome) Outcome {
	tail, _ := readIn(root, dir+"/tail", 64<<10)
	if tail == nil {
		if tail, _ = readIn(root, dir+"/stdout", a.Limits.MaxOutputBytes); len(tail) > 64<<10 {
			tail = tail[len(tail)-64<<10:]
		}
	}
	o.Stdout = strings.ToValidUTF8(string(tail), "\uFFFD")
	if b, _ := readIn(root, dir+"/stderr", a.Limits.MaxOutputBytes); len(b) > 0 {
		o.Stderr = strings.ToValidUTF8(string(b[max(0, len(b)-4096):]), "\uFFFD")
	}
	out := filepath.Join(d.Dir, "state", "outputs", a.ID)
	os.MkdirAll(out, 0o750)
	for _, n := range []string{"stdout", "stderr"} {
		if b, err := readIn(root, dir+"/"+n, a.Limits.MaxOutputBytes); err == nil && len(b) > 0 {
			os.WriteFile(filepath.Join(out, strings.ReplaceAll(strings.TrimPrefix(runID, a.ID+"/"), "/", "_")+"."+n), b, 0o640)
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
	return root.WriteFile(r.Dir+"/cancel", nil, 0o644)
}

func (d *Docker) Stalled(r *store.Run) bool {
	v, ok := d.seen.Load(r.RunID)
	return ok && time.Since(v.(time.Time)) > d.Stall(r.Agent)
}
