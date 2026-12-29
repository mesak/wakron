// wakron-exec supervises one run inside the agent container.
//
// Docker cannot stop an exec'd process from outside, and an attached stream
// dies with the scheduler. So this helper owns the deadline, kills the whole
// process tree, and leaves output and result in files that survive a
// scheduler restart.
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"wakron/internal/spec"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "reap" {
		reap(os.Args[2])
		return
	}
	if len(os.Args) != 3 || os.Args[1] != "run" {
		os.Stderr.WriteString("usage: wakron-exec run DIR | reap RUN_ID\n")
		os.Exit(2)
	}
	os.Exit(run(os.Args[2]))
}

// capped keeps reading after the limit so the child never blocks on a full pipe.
type capped struct {
	f     *os.File
	limit int64
	n     atomic.Int64
	last  *atomic.Int64
	mu    sync.Mutex
	tail  []byte
}

const tailBytes = 64 << 10

func (c *capped) Write(b []byte) (int, error) {
	room := c.limit - c.n.Load()
	if room > 0 {
		c.f.Write(b[:min(int64(len(b)), room)])
	}
	c.n.Add(int64(len(b)))
	c.mu.Lock()
	if c.tail = append(c.tail, b...); len(c.tail) > 4*tailBytes {
		c.tail = append([]byte(nil), c.tail[len(c.tail)-tailBytes:]...)
	}
	c.mu.Unlock()
	c.last.Store(time.Now().UnixMilli())
	return len(b), nil
}

func run(dir string) int {
	var rs spec.RunSpec
	b, err := os.ReadFile(filepath.Join(dir, "spec.json"))
	if err == nil {
		err = json.Unmarshal(b, &rs)
	}
	if err != nil || len(rs.Command) == 0 {
		os.Stderr.WriteString("wakron-exec: bad spec\n")
		return 125
	}
	res := spec.RunResult{StartedAt: time.Now(), Outcome: "exited"}
	unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) // orphans come back to us

	in, _ := os.Open(filepath.Join(dir, "input"))
	var last atomic.Int64
	last.Store(time.Now().UnixMilli())
	open := func(n string) *capped {
		f, _ := os.OpenFile(filepath.Join(dir, n), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		return &capped{f: f, limit: rs.MaxOutput, last: &last}
	}
	so, se := open("stdout"), open("stderr")

	cmd := exec.Command(rs.Command[0], rs.Command[1:]...)
	cmd.Stdin, cmd.Dir = in, rs.Workdir
	cmd.Env = append(os.Environ(), rs.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pr1, pw1, _ := os.Pipe()
	pr2, pw2, _ := os.Pipe()
	cmd.Stdout, cmd.Stderr = pw1, pw2
	copied := make(chan struct{}, 2)
	go func() { io.Copy(so, pr1); copied <- struct{}{} }()
	go func() { io.Copy(se, pr2); copied <- struct{}{} }()

	sig := make(chan os.Signal, 4)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	exited := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		res.Outcome, res.Error, res.ExitCode = "start_failed", err.Error(), 127
		pw1.Close()
		pw2.Close()
	} else {
		pw1.Close()
		pw2.Close()
		go func() { exited <- cmd.Wait() }()
		deadline := time.NewTimer(time.Until(time.UnixMilli(rs.Deadline)))
		tick := time.NewTicker(500 * time.Millisecond)
		grace := time.Duration(rs.GraceMS) * time.Millisecond
		stop := func(outcome string) {
			res.Outcome = outcome
			signalTree(syscall.SIGTERM)
			select {
			case <-exited:
			case <-time.After(grace):
				killTree()
				<-exited
			}
		}
	loop:
		for n := 1; ; n++ {
			select {
			case <-exited:
				break loop
			case <-deadline.C:
				stop("timeout")
				break loop
			case <-sig:
				stop("cancelled")
				break loop
			case <-tick.C:
				if _, err := os.Lstat(filepath.Join(dir, "cancel")); err == nil {
					stop("cancelled")
					break loop
				}
				if n%10 == 0 {
					reapOrphans(cmd.Process.Pid)
				}
				writeJSON(dir, "progress.json", spec.Progress{LastOutput: time.UnixMilli(last.Load()), Bytes: so.n.Load() + se.n.Load()})
			}
		}
		res.ExitCode = cmd.ProcessState.ExitCode()
		res.Killed = killTree() // nothing may outlive the run
	}
	for range 2 {
		select {
		case <-copied:
		case <-time.After(3 * time.Second): // an escaped process still holds the pipe
		}
	}
	res.EndedAt = time.Now()
	res.StdoutBytes, res.StderrBytes = so.n.Load(), se.n.Load()
	res.Truncated = res.StdoutBytes > rs.MaxOutput || res.StderrBytes > rs.MaxOutput
	// The end of the output matters most, so keep it even when the head filled the file.
	for n, c := range map[string]*capped{"tail": so, "tail.err": se} {
		c.mu.Lock()
		os.WriteFile(filepath.Join(dir, n), c.tail[max(0, len(c.tail)-tailBytes):], 0o644)
		c.mu.Unlock()
	}
	so.f.Close()
	se.f.Close()
	if writeJSON(dir, "result.json", res) != nil {
		return 125 // whatever stands there now is not ours
	}
	return 0
}

// writeJSON replaces whatever the task may have put in its way.
func writeJSON(dir, name string, v any) error {
	b, _ := json.Marshal(v)
	tmp, dst := filepath.Join(dir, "."+name), filepath.Join(dir, name)
	os.RemoveAll(tmp)
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if os.Rename(tmp, dst) == nil {
		return nil
	}
	os.RemoveAll(dst)
	return os.Rename(tmp, dst)
}

// reapOrphans collects finished processes that came back to us, except the task
// itself: cmd.Wait needs that one.
func reapOrphans(task int) {
	es, _ := os.ReadDir("/proc")
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == task {
			continue
		}
		b, _ := os.ReadFile("/proc/" + e.Name() + "/stat")
		f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
		if len(f) > 1 && f[0] == "Z" && f[1] == strconv.Itoa(os.Getpid()) {
			syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
		}
	}
}

// descendants walks /proc for every live process below this one.
func descendants() []int {
	kids := map[int][]int{}
	es, _ := os.ReadDir("/proc")
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
		if len(f) > 1 && f[0] != "Z" {
			pp, _ := strconv.Atoi(f[1])
			kids[pp] = append(kids[pp], pid)
		} else if len(f) > 1 {
			pp, _ := strconv.Atoi(f[1])
			kids[pp] = append(kids[pp], -pid) // zombie: walk through, do not signal
		}
	}
	var out, todo []int
	todo = append(todo, os.Getpid())
	for len(todo) > 0 {
		p := todo[0]
		todo = todo[1:]
		for _, k := range kids[p] {
			if k > 0 {
				out = append(out, k)
				todo = append(todo, k)
			} else {
				todo = append(todo, -k)
			}
		}
	}
	return out
}

func signalTree(s syscall.Signal) int {
	d := descendants()
	for _, p := range d {
		syscall.Kill(p, s)
	}
	return len(d)
}

func killTree() int {
	seen := map[int]bool{}
	for range 50 { // repeat: a process may fork while being killed
		d := descendants()
		if len(d) == 0 {
			break
		}
		for _, p := range d {
			seen[p] = true
			syscall.Kill(p, syscall.SIGKILL)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return len(seen)
}

// reap is the fallback when wakron-exec itself was killed or frozen.
func reap(id string) {
	want := []byte(spec.RunEnv + "=" + id)
	for range 10 {
		n := 0
		es, _ := os.ReadDir("/proc")
		for _, e := range es {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == os.Getpid() || pid == 1 {
				continue
			}
			b, _ := os.ReadFile("/proc/" + e.Name() + "/environ")
			for _, kv := range bytes.Split(b, []byte{0}) {
				if bytes.Equal(kv, want) {
					syscall.Kill(pid, syscall.SIGKILL)
					n++
				}
			}
		}
		if n == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	os.Exit(1) // something is still there
}
