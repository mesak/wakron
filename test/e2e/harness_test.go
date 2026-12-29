//go:build e2e

// Package e2e runs the real scheduler binary against real containers. The
// "agent" command is `sh`, so each prompt is a script and every behaviour of
// an agent, good or hostile, can be written down in the test itself.
package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"wakron/internal/api"
	"wakron/internal/engine"
	"wakron/internal/store"
)

type env struct {
	*testing.T
	dir, bin string
	cmd      *exec.Cmd
	log      *os.File
	limits   map[string]string
	agents   []string
}

// The fake agent saves everything it was told in $INPUT, then runs the prompt part.
const command = `["sh", "-c", "f=/tmp/in.$$; cat > $f; sed '/^--- /,$d' $f > $f.sh; INPUT=$f exec sh $f.sh"]`

const label = "wakron-e2e=1"

func TestMain(m *testing.M) {
	if out, err := exec.Command("../../build.sh").CombinedOutput(); err != nil { // never test an old build
		fmt.Printf("%s%v\n", out, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func setup(t *testing.T, limits map[string]string, agents ...string) *env {
	return setupImage(t, "alpine:3", limits, agents...)
}

func setupImage(t *testing.T, image string, limits map[string]string, agents ...string) *env {
	t.Helper()
	t.Parallel()
	bin, _ := filepath.Abs("../../bin")
	dir, err := os.MkdirTemp("", "wrtest")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{T: t, dir: dir, bin: bin, limits: limits}
	e.log, _ = os.Create(filepath.Join(dir, "wakron.log"))
	t.Cleanup(func() {
		e.kill(syscall.SIGTERM)
		for _, a := range e.agents {
			exec.Command("docker", "rm", "-f", e.ctr(a)).Run()
		}
		if t.Failed() {
			b, _ := os.ReadFile(e.log.Name())
			t.Logf("scheduler log:\n%s", b[max(0, len(b)-3000):])
		}
		os.RemoveAll(dir)
	})
	for _, a := range agents {
		e.addAgent(a, image)
	}
	e.config(nil)
	e.start()
	return e
}

func (e *env) ctr(a string) string { return filepath.Base(e.dir) + "-" + a }

func (e *env) addAgent(a, image string) {
	e.Helper()
	d := filepath.Join(e.dir, "agents", a)
	for _, s := range []string{"schedule", "status", "runs"} {
		os.MkdirAll(filepath.Join(d, s), 0o755)
	}
	out, err := exec.Command("docker", "run", "-d", "--init", "--name", e.ctr(a), "--label", label, "--network", "none", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-v", d+"/schedule:/schedule", "-v", d+"/status:/schedule-status:ro", "-v", d+"/runs:/schedule-run", "-v", e.bin+":/schedule-bin:ro",
		image, "sleep", "infinity").CombinedOutput()
	if err != nil {
		e.Fatalf("docker run: %s", out)
	}
	e.agents = append(e.agents, a)
}

func (e *env) config(over map[string]string) {
	l := map[string]string{"min_interval": "1s", "min_event_gap": "1s", "max_runs_per_day": "100000", "max_failures_per_day": "1000", "max_consecutive_failures": "1000", "max_schedules": "100"}
	for _, m := range []map[string]string{e.limits, over} {
		for k, v := range m {
			l[k] = v
		}
	}
	var b strings.Builder
	b.WriteString("version: 2\nmax_concurrent: 64\nagents:\n")
	for _, a := range e.agents {
		fmt.Fprintf(&b, "  - id: %s\n    container: %s\n    user: \"%d\"\n    command: %s\n    limits:\n", a, e.ctr(a), os.Getuid(), command)
		for k, v := range l {
			fmt.Fprintf(&b, "      %s: %s\n", k, v)
		}
	}
	os.MkdirAll(filepath.Join(e.dir, "config"), 0o755)
	os.WriteFile(filepath.Join(e.dir, "config", "agents.yaml"), []byte(b.String()), 0o644)
}

func (e *env) start() {
	e.Helper()
	e.cmd = exec.Command(filepath.Join(e.bin, "wakron"), "serve")
	e.cmd.Env = append(os.Environ(), "WAKRON_DIR="+e.dir, "GOGC=5") // collect garbage early, as a long run would
	e.cmd.Stdout, e.cmd.Stderr = e.log, e.log
	if err := e.cmd.Start(); err != nil {
		e.Fatal(err)
	}
	e.until(10*time.Second, "scheduler ready", func() bool {
		_, er, err := api.Call(e.sock(), "agents.list", engine.Params{})
		return err == nil && er == nil
	})
}

func (e *env) sock() string { return filepath.Join(e.dir, "run", "wakron.sock") }

func (e *env) kill(s syscall.Signal) {
	if e.cmd != nil {
		e.cmd.Process.Signal(s)
		e.cmd.Wait()
		e.cmd = nil
	}
}

// until waits for f. The limit is what an idle machine needs; a busy one gets more
// time, which costs nothing when f is true early.
func (e *env) until(d time.Duration, what string, f func() bool) {
	e.Helper()
	d *= 4
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if f() {
			return
		}
	}
	e.Fatalf("timed out after %s waiting for: %s", d, what)
}

// sh runs a script inside the agent container, as the agent.
func (e *env) sh(a, script string) string {
	out, _ := exec.Command("docker", "exec", e.ctr(a), "sh", "-c", script).CombinedOutput()
	return strings.TrimSpace(string(out))
}

// left lists processes whose command line contains pat.
func (e *env) left(a, pat string) string {
	return e.sh(a, `for p in /proc/[0-9]*; do c=$(tr "\\0" " " < $p/cmdline) 2>/dev/null; case "$c" in "`+pat+`"*) echo "$c";; esac; done 2>/dev/null`)
}

func (e *env) call(method string, p engine.Params, out any) string {
	e.Helper()
	raw, er, err := api.Call(e.sock(), method, p)
	if err != nil {
		e.Fatalf("%s: %v", method, err)
	}
	if er != nil {
		return er.Code
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			e.Fatal(err)
		}
	}
	return ""
}

func (e *env) runs(a, sched, status string) []store.Run {
	var r []store.Run
	e.call("runs.list", engine.Params{Agent: a, Schedule: sched, Status: status, Limit: 1000}, &r)
	return r
}

// open counts unfinished runs. Queued is read first: a run may move on to running.
func (e *env) open() (n int) {
	for _, a := range e.agents {
		n += len(e.runs(a, "", "queued"))
		n += len(e.runs(a, "", "running"))
	}
	return
}

type status struct {
	Applied     bool   `json:"applied"`
	File        string `json:"file_sha256"`
	Active      string `json:"active_sha256"`
	AgentPaused bool   `json:"agent_paused"`
	PauseReason string `json:"pause_reason"`
	Errors      []struct{ Code string }
	Schedules   []engine.SchedView
}

func (e *env) status(a string) (s status) {
	b, _ := os.ReadFile(filepath.Join(e.dir, "agents", a, "status", "status.json"))
	json.Unmarshal(b, &s)
	return
}

func (e *env) state(a, sched string) string {
	for _, s := range e.status(a).Schedules {
		if s.ID == sched {
			return s.State
		}
	}
	return ""
}

func (e *env) file(a string) string {
	return filepath.Join(e.dir, "agents", a, "schedule", "schedules.yaml")
}

// write saves the YAML and waits until it is live.
func (e *env) write(a string, jobs ...string) {
	e.Helper()
	y := "version: 2\nschedules:\n" + strings.Join(jobs, "")
	if len(jobs) == 0 {
		y = "version: 2\nschedules: []\n"
	}
	tmp := e.file(a) + ".tmp"
	os.WriteFile(tmp, []byte(y), 0o644)
	os.Rename(tmp, e.file(a))
	sum := sha(y)
	e.until(10*time.Second, "file applied", func() bool {
		s := e.status(a)
		if s.File == sum && len(s.Errors) > 0 && !s.Applied {
			e.Fatalf("rejected: %v\n%s", s.Errors, y)
		}
		return s.File == sum && s.Applied
	})
}

// job builds one schedule; extra lines are "key: value".
func job(id, trigger, script string, extra ...string) string {
	b, _ := json.Marshal(script)
	s := fmt.Sprintf("  - id: %s\n    name: %s\n    schedule: {%s}\n    prompt: %s\n", id, id, trigger, b)
	for _, x := range extra {
		s += "    " + x + "\n"
	}
	return s
}

func in(d time.Duration) string { return fmt.Sprintf("at: %q", time.Now().Add(d).Format(time.RFC3339)) }

const now = -5 * time.Second // within the grace period: run at once
