//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"wakron/internal/engine"
	"wakron/internal/store"
)

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// ---- how agents will use it --------------------------------------------------

// Inbox patrol: look often, wake the model only when there is mail.
func TestInboxPatrol(t *testing.T) {
	e := setup(t, nil, "alice")
	e.write("alice", job("inbox", "every: 1s", `tail -n 1 $INPUT >> /tmp/handled; rm /tmp/mail; echo done`,
		`guard: {command: ["sh", "-c", "[ -s /tmp/mail ] || exit 10; cat /tmp/mail"]}`))
	time.Sleep(5 * time.Second)
	if w, s := len(e.runs("alice", "inbox", "success")), e.runs("alice", "inbox", "skipped"); w != 0 || len(s) < 3 || s[0].Reason != "guard_false" {
		t.Fatalf("quiet inbox: woke=%d skipped=%d", w, len(s))
	}
	e.sh("alice", "echo hello-1 > /tmp/mail")
	e.until(5*time.Second, "mail handled", func() bool { return e.sh("alice", "cat /tmp/handled") == "hello-1" })
	time.Sleep(3 * time.Second)
	if n := len(e.runs("alice", "inbox", "success")); n != 1 {
		t.Fatalf("one mail must wake the agent once, got %d", n)
	}
}

// The agent edits its own schedule: overwrite, replace, a mistake, a restart.
func TestAgentEditsOwnSchedule(t *testing.T) {
	e := setup(t, nil, "alice")
	put := func(how, y string) {
		cmd := exec.Command("docker", "exec", "-i", e.ctr("alice"), "sh", "-c", how)
		cmd.Stdin = strings.NewReader(y)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %s", how, out)
		}
	}
	y := func(id string) string { return "version: 2\nschedules:\n" + job(id, "every: 1s", "echo "+id) }
	begin := time.Now()
	put("cat > /schedule/schedules.yaml", y("first"))
	e.until(5*time.Second, "overwrite applied", func() bool { return e.status("alice").Active == sha(y("first")) })
	t.Logf("applied after %s", time.Since(begin).Round(time.Millisecond))
	put("cat > /schedule/.draft.yaml && /schedule-bin/wakron-check /schedule/.draft.yaml >/tmp/check && mv /schedule/.draft.yaml /schedule/schedules.yaml", y("second"))
	e.until(5*time.Second, "replace applied", func() bool { return e.status("alice").Active == sha(y("second")) })
	if out := e.sh("alice", "cat /tmp/check"); !strings.Contains(out, `"removed": [`) || !strings.Contains(out, `"first"`) {
		t.Errorf("the checker must show the removed schedule: %s", out)
	}
	put("cat > /schedule/schedules.yaml", y("third")+"  - id: broken\n")
	e.until(5*time.Second, "error visible inside the container", func() bool {
		return strings.Contains(e.sh("alice", "cat /schedule-status/status.json"), "FIELD_INVALID")
	})
	e.kill(syscall.SIGKILL)
	e.start()
	n := len(e.runs("alice", "second", "success"))
	e.until(6*time.Second, "old version keeps running after restart", func() bool { return len(e.runs("alice", "second", "success")) >= n+2 })
	if len(e.runs("alice", "third", "")) != 0 {
		t.Error("a rejected file must not run")
	}
	e.sh("alice", "rm /schedule/schedules.yaml")
	time.Sleep(2 * time.Second)
	if e.state("alice", "second") != "active" {
		t.Error("deleting the file must not clear the schedules")
	}
}

// While working, the agent decides to look again later and books its own wake-up.
func TestAgentBooksFollowUp(t *testing.T) {
	e := setup(t, nil, "alice")
	script := `
at=$(date -u -d "@$(($(date +%s)+4))" +%Y-%m-%dT%H:%M:%SZ)
cp /schedule/schedules.yaml /schedule/.d.yaml
cat >> /schedule/.d.yaml <<Y
  - id: follow-up
    name: follow up
    schedule: {at: "$at"}
    prompt: echo followed up on order 42
Y
/schedule-bin/wakron-check /schedule/.d.yaml > /dev/null && mv /schedule/.d.yaml /schedule/schedules.yaml && echo booked`
	e.write("alice", job("start", in(now), script))
	e.until(15*time.Second, "follow-up ran", func() bool { return len(e.runs("alice", "follow-up", "success")) == 1 })
	r := e.runs("alice", "follow-up", "success")[0]
	if !strings.Contains(r.Output, "order 42") {
		t.Errorf("output %q", r.Output)
	}
	if d := r.Started - r.ScheduledFor; d < 0 || d > 1500 {
		t.Errorf("woken %dms after the booked time", d)
	}
	time.Sleep(2 * time.Second)
	if e.state("alice", "follow-up") != "completed" || len(e.runs("alice", "start", "")) != 1 {
		t.Error("one-time schedules must run once even though the file was edited")
	}
}

// Events from outside: a burst becomes few runs, nothing is lost or repeated.
func TestEventWakeUp(t *testing.T) {
	e := setup(t, nil, "alice")
	e.write("alice", job("on-mail", "on: new-mail, debounce: 1s", `cat $INPUT >> /tmp/got; echo ok`))
	emit := func(i int) (r struct{ Duplicate bool }) {
		if c := e.call("event.emit", engine.Params{Agent: "alice", Event: "new-mail", EventID: fmt.Sprint("m", i), Payload: json.RawMessage(fmt.Sprintf(`{"n":"id%03d."}`, i))}, &r); c != "" {
			t.Fatal(c)
		}
		return
	}
	for i := range 40 {
		emit(i)
	}
	if !emit(7).Duplicate {
		t.Error("the same event_id must be reported as a duplicate")
	}
	got := func() int { return strings.Count(e.sh("alice", "cat /tmp/got"), "id0") }
	e.until(10*time.Second, "all events delivered", func() bool { return got() == 40 })
	if n := len(e.runs("alice", "on-mail", "success")); n > 2 {
		t.Errorf("a burst of 40 caused %d runs", n)
	}
	e.call("agent.pause", engine.Params{Agent: "alice"}, nil)
	emit(41)
	e.kill(syscall.SIGKILL) // pending events must survive a crash
	e.start()
	time.Sleep(3 * time.Second)
	if got() != 40 {
		t.Error("a paused agent was woken")
	}
	e.call("agent.resume", engine.Params{Agent: "alice"}, nil)
	e.until(8*time.Second, "held event delivered after resume", func() bool { return got() == 41 })
	if c := e.call("event.emit", engine.Params{Agent: "alice", Event: "nobody", EventID: "x"}, nil); c != "NO_SUBSCRIBER" {
		t.Error(c)
	}
}

// A long job must not hold up short ones, and must survive a scheduler crash.
func TestLongJobAndRestart(t *testing.T) {
	e := setup(t, nil, "alice")
	e.write("alice",
		job("long", in(now), `echo $RUN_ID >> /tmp/long; for i in $(seq 1 24); do echo "step $i"; sleep 1; done; echo FINAL REPORT`, "lane: long", "timeout: 2h"),
		job("short", "every: 2s", "echo hi"))
	e.until(5*time.Second, "long job running", func() bool { return e.sh("alice", "cat /tmp/long") != "" })
	time.Sleep(4 * time.Second)
	e.kill(syscall.SIGKILL)
	time.Sleep(3 * time.Second)
	e.start()
	time.Sleep(3 * time.Second)
	e.kill(syscall.SIGTERM) // a clean stop must not end the job either
	time.Sleep(time.Second)
	e.start()
	e.until(40*time.Second, "long job finished", func() bool { return len(e.runs("alice", "long", "success")) == 1 })
	o := e.runs("alice", "long", "success")[0].Output
	if strings.Count(o, "step ") != 24 || !strings.HasSuffix(strings.TrimSpace(o), "FINAL REPORT") {
		t.Errorf("output incomplete after two restarts: %q", o)
	}
	if n := len(strings.Fields(e.sh("alice", "cat /tmp/long"))); n != 1 {
		t.Errorf("long job started %d times", n)
	}
	if n := len(e.runs("alice", "short", "success")); n < 7 {
		t.Errorf("short jobs were held up: %d", n)
	}
}

// Exit codes become states; "blocked" stops until a human resumes it.
func TestResultStates(t *testing.T) {
	e := setup(t, nil, "alice")
	e.write("alice", job("good", "every: 2s", "echo result; exit 0"), job("nothing", "every: 2s", "exit 10"),
		job("human", "every: 1s", "echo need approval; exit 20"), job("broken", "every: 2s", "echo why >&2; exit 3"))
	e.until(12*time.Second, "all states seen", func() bool {
		return len(e.runs("alice", "good", "success")) > 0 && len(e.runs("alice", "nothing", "no_op")) > 0 && len(e.runs("alice", "broken", "failure")) > 0 && e.state("alice", "human") == "paused"
	})
	time.Sleep(3 * time.Second)
	if n := len(e.runs("alice", "human", "blocked")); n != 1 {
		t.Errorf("blocked schedule ran %d times", n)
	}
	if r := e.runs("alice", "broken", "failure")[0]; r.ExitCode != 3 || !strings.Contains(r.Detail, "why") {
		t.Errorf("failure detail missing: %+v", r)
	}
	e.call("schedule.resume", engine.Params{Agent: "alice", Schedule: "human"}, nil)
	e.until(5*time.Second, "runs again after resume", func() bool { return len(e.runs("alice", "human", "blocked")) == 2 })
}

// What a UI does through the socket.
func TestControlSocket(t *testing.T) {
	e := setup(t, nil, "alice")
	e.write("alice", job("daily", `cron: "0 3 * * *"`, "sleep 2; echo manual"), job("slow", `cron: "0 3 * * *"`, "sleep 60"))
	p := engine.Params{Agent: "alice", Schedule: "daily"}
	if c := e.call("run.now", p, nil); c != "" {
		t.Fatal(c)
	}
	var fin struct {
		Runs []store.Run
		Next int64
	}
	if c := e.call("runs.finished", engine.Params{}, &fin); c != "" || len(fin.Runs) != 0 {
		t.Errorf("position: %q %+v", c, fin)
	}
	from := fin.Next
	if c := e.call("run.now", p, nil); c != "ALREADY_ACTIVE" {
		t.Errorf("second run.now: %q", c)
	}
	e.until(8*time.Second, "manual run done", func() bool { return len(e.runs("alice", "daily", "success")) == 1 })
	if c := e.call("runs.finished", engine.Params{After: &from}, &fin); c != "" || len(fin.Runs) != 1 || strings.TrimSpace(fin.Runs[0].Output) != "manual" || fin.Runs[0].Truncated {
		t.Errorf("finished: %q %+v", c, fin)
	}
	var r struct {
		RunID string `json:"run_id"`
	}
	e.call("run.now", engine.Params{Agent: "alice", Schedule: "slow"}, &r)
	e.until(8*time.Second, "cancel accepted", func() bool { return e.call("run.cancel", engine.Params{Agent: "alice", RunID: r.RunID}, nil) == "" })
	e.until(8*time.Second, "cancelled", func() bool { return len(e.runs("alice", "slow", "cancelled")) == 1 })
	if s := e.left("alice", "sleep 60"); s != "" {
		t.Errorf("cancelled process still alive: %s", s)
	}
	var f struct{ Content, SHA256 string }
	e.call("file.get", engine.Params{Agent: "alice"}, &f)
	next := "version: 2\nschedules: []\n"
	if c := e.call("file.put", engine.Params{Agent: "alice", Expected: "stale", Content: next}, nil); c != "CONFLICT" {
		t.Error(c)
	}
	if c := e.call("file.put", engine.Params{Agent: "alice", Expected: f.SHA256, Content: "version: 2\nschedules: [{}]\n"}, nil); c != "VALIDATION_FAILED" {
		t.Error(c)
	}
	if c := e.call("file.put", engine.Params{Agent: "alice", Expected: f.SHA256, Content: next}, nil); c != "" {
		t.Error(c)
	}
	var h []struct{ YAML, SHA256 string }
	e.call("file.history", engine.Params{Agent: "alice"}, &h)
	if len(h) != 2 {
		t.Fatalf("history has %d versions", len(h))
	}
	if c := e.call("file.put", engine.Params{Agent: "alice", Expected: sha(next), Content: h[1].YAML}, nil); c != "" || h[1].YAML != f.Content {
		t.Error("restore from history failed: " + c)
	}
}

// ---- failures ----------------------------------------------------------------

func testTimeout(t *testing.T, image string) {
	e := setupImage(t, image, nil, "alice")
	// A stubborn child, a detached daemon, and a parent that ignores TERM.
	script := `trap "" TERM; (trap "" TERM; sleep 9991) & setsid sh -c 'sleep 9992 & sleep 9993' & echo started; while :; do sleep 1; done`
	e.write("alice", job("stuck", in(now), script, "timeout: 3s"), job("next", "every: 2s", "echo ok"))
	e.until(5*time.Second, "all three children visible", func() bool { return strings.Count(e.left("alice", "sleep 999"), "sleep") == 3 })
	e.until(20*time.Second, "timeout recorded", func() bool { return len(e.runs("alice", "stuck", "timeout")) == 1 })
	r := e.runs("alice", "stuck", "timeout")[0]
	if d := time.Duration(r.Ended-r.Started) * time.Millisecond; d < 3*time.Second || d > 11*time.Second {
		t.Errorf("stopped after %s", d)
	}
	if s := e.left("alice", "sleep 999"); s != "" {
		t.Errorf("processes left behind: %s", s)
	}
	if !strings.Contains(r.Output, "started") {
		t.Error("output before the timeout was lost")
	}
	e.until(6*time.Second, "next schedule runs", func() bool { return len(e.runs("alice", "next", "success")) > 0 })
}

func TestTimeoutAlpine(t *testing.T) { testTimeout(t, "alpine:3") }
func TestTimeoutDebian(t *testing.T) { testTimeout(t, "debian:stable-slim") }

// A finished run must not leave background processes behind.
func TestLeftovers(t *testing.T) {
	e := setup(t, nil, "alice")
	e.write("alice", job("background", in(now), `setsid sleep 9994 & sleep 9995 & echo bye`))
	e.until(10*time.Second, "run done", func() bool { return len(e.runs("alice", "background", "success")) == 1 })
	if s := e.left("alice", "sleep 999"); s != "" {
		t.Errorf("left behind: %s", s)
	}
}

// The agent attacks its supervisor.
func TestSupervisorKilledOrFrozen(t *testing.T) {
	e := setup(t, nil, "alice", "bob")
	e.write("alice", job("murder", in(now), `sleep 9996 & kill -9 $PPID; sleep 9997`))
	e.write("bob", job("freeze", in(now), `kill -STOP $PPID; sleep 9998`, "timeout: 2s"), job("after", "every: 2s", "echo ok"))
	e.until(15*time.Second, "killed supervisor noticed", func() bool { return len(e.runs("alice", "murder", "failure")) == 1 })
	e.until(25*time.Second, "frozen supervisor reaped", func() bool { return len(e.runs("bob", "freeze", "timeout")) == 1 })
	for _, a := range []string{"alice", "bob"} {
		e.until(4*time.Second, a+" clean", func() bool { return e.left(a, "sleep 999") == "" })
	}
	e.until(6*time.Second, "slot released", func() bool { return len(e.runs("bob", "after", "success")) > 0 })
}

// The agent controls its folder, so it may point the scheduler anywhere.
func TestHostileFiles(t *testing.T) {
	e := setup(t, nil, "alice", "bob")
	e.write("alice", job("live", "every: 1s", "echo ok"))
	secret := filepath.Join(e.dir, "secret")
	os.WriteFile(secret, []byte("version: 2\nTOPSECRET: 1\n"), 0o600)
	bad := map[string]string{
		"symlink":   "ln -s " + secret + " F",
		"relative":  "ln -s ../../../secret F",
		"fifo":      "mkfifo F",
		"directory": "mkdir F",
		"huge":      "dd if=/dev/zero of=F bs=1M count=50 2>/dev/null",
		"bomb":      `printf 'a: &a [x,x,x]\nb: &b [*a,*a,*a]\nc: &c [*b,*b,*b]\nversion: 2\n' > F`,
		"binary":    "head -c 100000 /dev/urandom > F",
	}
	for name, cmd := range bad {
		e.sh("alice", "cd /schedule; rm -rf F schedules.yaml; "+cmd+"; mv F schedules.yaml")
		time.Sleep(1500 * time.Millisecond)
		s := e.status("alice")
		if s.Applied || len(s.Errors) == 0 {
			t.Errorf("%s: accepted", name)
		}
		if b := e.sh("alice", "cat /schedule-status/*"); strings.Contains(b, "TOPSECRET") {
			t.Errorf("%s: host file leaked", name)
		}
	}
	n := len(e.runs("alice", "live", "success"))
	e.until(4*time.Second, "old schedule still live", func() bool { return len(e.runs("alice", "live", "success")) > n })
	// Swap the run directory for a link while running, then forge a result and
	// stop the supervisor before it can write the real one.
	e.write("bob", job("swap", in(now), `cd /schedule-run; d=$(ls); mv "$d" /schedule/x; ln -s /schedule/../../../ "$d"; exit 0`), job("forge", "every: 2s", `cd /schedule-run/*/; echo '{"exit_code":0,"outcome":"owner"}' > result.json; ln -sf `+secret+` tail; kill -9 $PPID; sleep 3`))
	e.until(20*time.Second, "both handled", func() bool {
		return len(e.runs("bob", "swap", "failure"))+len(e.runs("bob", "swap", "timeout")) == 1 && len(e.runs("bob", "forge", "failure")) > 0
	})
	b, _ := json.Marshal(e.runs("bob", "", ""))
	if strings.Contains(string(b), "TOPSECRET") {
		t.Error("host file leaked through the run directory")
	}
	if _, err := os.Stat(secret); err != nil {
		t.Error("host file was removed")
	}
}

// A task cannot keep its real result from being recorded, and finished
// background processes do not pile up while it runs.
func TestBlockedResult(t *testing.T) {
	e := setup(t, nil, "alice")
	block := `cd /schedule-run/*/ && echo '{"exit_code":0,"outcome":"exited"}' > result.json && mkdir .result.json; `
	e.write("alice", job("fails", in(now), block+"exit 3"),
		job("hangs", in(now), block+"rm result.json; mkdir -p result.json/x; sleep 60", "timeout: 3s", "lane: long"))
	e.until(20*time.Second, "both recorded", func() bool {
		return len(e.runs("alice", "fails", "failure")) == 1 && len(e.runs("alice", "hangs", "timeout")) == 1
	})
	e.write("alice", job("orphans", in(now), "for i in 1 2 3 4 5; do (sleep 0.1 &); done; sleep 8; grep -l '^State:.Z' /proc/[0-9]*/status | wc -l"))
	e.until(20*time.Second, "orphans done", func() bool { return len(e.runs("alice", "orphans", "success")) == 1 })
	b, _ := json.Marshal(e.runs("alice", "orphans", ""))
	if !strings.Contains(string(b), `"output":"0\n"`) {
		t.Errorf("zombies left: %s", b)
	}
}

func TestIsolation(t *testing.T) {
	e := setup(t, nil, "alice", "bob")
	for _, c := range []string{"echo x > /schedule-status/status.json", "echo x > /schedule-bin/wakron-exec", "ls /var/run/docker.sock"} {
		if out := e.sh("alice", c+" && echo WORKED"); strings.Contains(out, "WORKED") {
			t.Errorf("%s succeeded", c)
		}
	}
	if out := e.sh("alice", "find / -name wakron.sock -o -name wakron.sqlite -o -name agents.yaml 2>/dev/null; cat /schedule-status/*.json"); strings.Contains(out, "wakron.s") || strings.Contains(out, "bob") {
		t.Errorf("alice can see too much: %s", out)
	}
	if fi, _ := os.Stat(e.sock()); fi.Mode().Perm() != 0o660 {
		t.Errorf("socket mode %o", fi.Mode().Perm())
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	cmd := exec.CommandContext(ctx, filepath.Join(e.bin, "wakron"), "serve")
	cmd.Env = append(os.Environ(), "WAKRON_DIR="+e.dir)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "another scheduler") {
		t.Errorf("a second scheduler started: %s", out)
	}
}

func TestContainerStopsAndReturns(t *testing.T) {
	e := setup(t, map[string]string{"max_failures_per_day": "3"}, "alice", "bob")
	e.write("alice", job("work", in(now), "sleep 30"), job("tick", "every: 1s", "echo ok", "lane: long"))
	e.write("bob", job("tick", "every: 1s", "echo ok"))
	e.until(5*time.Second, "work running", func() bool { return len(e.runs("alice", "work", "running")) == 1 })
	exec.Command("docker", "kill", e.ctr("alice")).Run()
	e.until(10*time.Second, "interrupted", func() bool { return len(e.runs("alice", "work", "interrupted")) == 1 })
	n := len(e.runs("bob", "tick", "success"))
	e.until(12*time.Second, "outage recorded", func() bool { return len(e.runs("alice", "tick", "failure")) >= 5 })
	if len(e.runs("bob", "tick", "success")) < n+3 {
		t.Error("bob was affected")
	}
	if e.status("alice").AgentPaused {
		t.Error("an outage must not trip the agent's breaker")
	}
	exec.Command("docker", "start", e.ctr("alice")).Run()
	ok := len(e.runs("alice", "tick", "success"))
	e.until(8*time.Second, "alice works again without help", func() bool { return len(e.runs("alice", "tick", "success")) > ok })
	if len(e.runs("alice", "work", "")) != 1 {
		t.Error("an interrupted job must not be repeated on its own")
	}
}

// Events that arrive while the container is down are delivered once it is back,
// and the outage does not use up the daily limit.
func TestEventDuringOutage(t *testing.T) {
	e := setup(t, map[string]string{"max_runs_per_day": "2"}, "alice")
	e.write("alice", job("order", "on: new-order", `cat $INPUT >> /tmp/got; echo ok`), job("tick", "every: 1s", "echo ok"))
	e.until(8*time.Second, "limit used", func() bool { return len(e.runs("alice", "tick", "success")) == 2 })
	e.config(map[string]string{"max_runs_per_day": "4"})
	exec.Command("docker", "stop", "-t", "0", e.ctr("alice")).Run()
	e.write("alice", job("order", "on: new-order", `cat $INPUT >> /tmp/got; echo ok`))
	e.call("config.reload", engine.Params{}, nil)
	e.call("event.emit", engine.Params{Agent: "alice", Event: "new-order", EventID: "o1", Payload: json.RawMessage(`"first"`)}, nil)
	e.until(5*time.Second, "outage recorded", func() bool { return len(e.runs("alice", "order", "failure")) > 0 })
	e.call("event.emit", engine.Params{Agent: "alice", Event: "new-order", EventID: "o2", Payload: json.RawMessage(`"second"`)}, nil)
	e.kill(syscall.SIGKILL)
	exec.Command("docker", "start", e.ctr("alice")).Run()
	e.start()
	e.until(25*time.Second, "delivered", func() bool { return len(e.runs("alice", "order", "success")) > 0 })
	time.Sleep(2 * time.Second)
	got := e.sh("alice", "cat /tmp/got")
	if strings.Count(got, "first") != 1 || strings.Count(got, "second") != 1 {
		t.Errorf("delivered: %q", got)
	}
	n := 0
	for _, r := range e.runs("alice", "", "") {
		if r.Woke {
			n++
		}
	}
	if n < 3 || n > 4 {
		t.Errorf("%d wake-ups counted", n)
	}
}

// A daily job whose container is down at that moment is made up for, once.
func TestCatchUpAfterOutage(t *testing.T) {
	e := setup(t, nil, "alice")
	exec.Command("docker", "stop", "-t", "0", e.ctr("alice")).Run()
	at := in(2 * time.Second)
	e.write("alice", job("report", at+", catchup: latest", "echo x >> /tmp/report"), job("plain", at, "echo x >> /tmp/plain"))
	e.until(8*time.Second, "outage recorded", func() bool {
		return len(e.runs("alice", "report", "failure")) > 0 && len(e.runs("alice", "plain", "failure")) > 0
	})
	e.kill(syscall.SIGKILL)
	exec.Command("docker", "start", e.ctr("alice")).Run()
	e.start()
	e.until(25*time.Second, "caught up", func() bool { return len(e.runs("alice", "report", "success")) > 0 })
	time.Sleep(12 * time.Second) // longer than the pause before the first retry
	if got := e.sh("alice", "cat /tmp/report; ls /tmp/plain"); strings.Count(got, "x") != 1 || !strings.Contains(got, "No such file") {
		t.Errorf("ran: %q", got)
	}
}

// Cancelled after the guard has ended, but before the scheduler has noticed.
func TestCancelRightAfterTheGuard(t *testing.T) {
	e := setup(t, nil, "alice")
	for try := range 8 {
		id := fmt.Sprintf("job%d", try)
		old, _ := filepath.Glob(filepath.Join(e.dir, "agents", "alice", "runs", "*", "result.json"))
		e.write("alice", job(id, in(now), "touch /tmp/"+id, `guard: {command: ["sleep", "3"]}`))
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if f, _ := filepath.Glob(filepath.Join(e.dir, "agents", "alice", "runs", "*", "result.json")); len(f) > len(old) {
				break
			} else if time.Now().After(end) {
				t.Fatal("the guard did not end")
			}
		}
		rs := e.runs("alice", id, "running")
		if len(rs) != 1 || rs[0].Woke {
			continue // the scheduler was faster
		}
		if code := e.call("run.cancel", engine.Params{Agent: "alice", RunID: rs[0].RunID}, nil); code != "" {
			t.Fatal(code)
		}
		e.until(5*time.Second, "over", func() bool { return e.open() == 0 })
		r := e.runs("alice", id, "")[0]
		if r.Woke && r.Status == "cancelled" {
			continue // it had just been started, and was stopped
		}
		if r.Status != "cancelled" || e.sh("alice", "ls /tmp/"+id) == "/tmp/"+id {
			t.Errorf("status %s, and the agent ran", r.Status)
		}
		return
	}
	t.Error("never hit the moment")
}

// `docker pause` for longer than the timeout: the run ends after the thaw and
// the agent keeps working.
func TestPausedPastDeadline(t *testing.T) {
	e := setup(t, nil, "alice")
	e.write("alice", job("nap", in(now), "sleep 9999", "timeout: 3s"), job("tick", "every: 2s", "echo ok", "lane: long"))
	e.until(5*time.Second, "running", func() bool { return e.left("alice", "sleep 9999") != "" })
	exec.Command("docker", "pause", e.ctr("alice")).Run()
	time.Sleep(28 * time.Second)
	exec.Command("docker", "unpause", e.ctr("alice")).Run()
	e.until(12*time.Second, "timeout recorded", func() bool { return len(e.runs("alice", "nap", "timeout")) == 1 })
	if e.status("alice").AgentPaused {
		t.Error("the agent was paused: " + e.status("alice").PauseReason)
	}
	ok := len(e.runs("alice", "tick", "success"))
	e.until(8*time.Second, "works again", func() bool { return len(e.runs("alice", "tick", "success")) > ok })
	if s := e.left("alice", "sleep 9999"); s != "" {
		t.Errorf("left behind: %s", s)
	}
}

// Asking to cancel must not hang on what the agent put in the way.
func TestHostileCancel(t *testing.T) {
	e := setup(t, nil, "alice", "bob")
	e.write("bob", job("tick", "every: 1s", "echo ok"))
	e.write("alice", job("trap", in(now), `cd /schedule-run/*/ && kill -STOP $PPID && mkfifo cancel && echo ready > /tmp/ready; sleep 9999`, "timeout: 8s"))
	e.until(6*time.Second, "trap set", func() bool { return e.sh("alice", "cat /tmp/ready") == "ready" })
	r := e.runs("alice", "trap", "running")[0]
	begin := time.Now()
	e.call("run.cancel", engine.Params{Agent: "alice", RunID: r.RunID}, nil)
	n := len(e.runs("bob", "tick", "success"))
	e.until(4*time.Second, "bob goes on", func() bool { return len(e.runs("bob", "tick", "success")) > n })
	if d := time.Since(begin); d > 15*time.Second {
		t.Errorf("took %s", d)
	}
	e.until(30*time.Second, "trap reaped", func() bool { return len(e.runs("alice", "trap", "running")) == 0 })
}

func TestBreakersAndPolicy(t *testing.T) {
	e := setup(t, map[string]string{"max_consecutive_failures": "3", "max_failures_per_day": "7"}, "alice")
	good := job("good", "every: 5s", "echo ok")
	e.write("alice", good, job("bad", "every: 1s", "exit 1"))
	e.until(12*time.Second, "schedule tripped", func() bool { return e.state("alice", "bad") == "tripped" })
	e.write("alice", good, job("bad", "every: 1s", "exit 1 # edited"))
	e.until(12*time.Second, "tripped again", func() bool { return e.state("alice", "bad") == "tripped" })
	e.write("alice", good, job("renamed", "every: 1s", "exit 1"))
	e.until(12*time.Second, "whole agent paused", func() bool { return e.status("alice").AgentPaused })
	if n := len(e.runs("alice", "", "failure")); n != 7 {
		t.Errorf("failures=%d want 7", n)
	}
	e.write("alice", good)
	e.call("agent.resume", engine.Params{Agent: "alice"}, nil)
	n := len(e.runs("alice", "good", "success"))
	e.until(8*time.Second, "running after resume", func() bool { return len(e.runs("alice", "good", "success")) > n })
	e.config(map[string]string{"min_interval": "1m"})
	if c := e.call("config.reload", engine.Params{}, nil); c != "" {
		t.Fatal(c)
	}
	e.until(3*time.Second, "blocked by the new limit", func() bool { return e.state("alice", "good") == "policy_blocked" })
	e.config(nil)
	e.call("config.reload", engine.Params{}, nil)
	n = len(e.runs("alice", "good", "success"))
	e.until(8*time.Second, "back after loosening", func() bool { return len(e.runs("alice", "good", "success")) > n })
}

// ---- volume ------------------------------------------------------------------

func TestHugeOutput(t *testing.T) {
	e := setup(t, map[string]string{"max_output_bytes": "1048576"}, "alice")
	e.write("alice", job("flood", in(now), `yes 0123456789012345678901234567890123456789012345678901234567890 | head -c 500000000; echo; echo THE END`, "timeout: 5m"))
	peak := 0
	pid := e.cmd.Process.Pid
	e.until(50*time.Second, "500 MB written", func() bool {
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if i := strings.Index(string(b), "VmRSS:"); i > 0 {
			var kb int
			fmt.Sscanf(string(b)[i+6:], "%d", &kb)
			peak = max(peak, kb/1024)
		}
		return len(e.runs("alice", "flood", "success")) == 1
	})
	if r := e.runs("alice", "flood", "success")[0]; !strings.HasSuffix(strings.TrimSpace(r.Output), "THE END") || !r.Truncated {
		t.Error("the end of the output was lost")
	}
	t.Logf("scheduler peak memory %d MB", peak)
	if peak > 150 {
		t.Error("memory grew with the output")
	}
}

// Many agents at once: how late do they start, and is any slot lost?
func TestManyAgents(t *testing.T) {
	names := []string{}
	for i := range 20 {
		names = append(names, fmt.Sprintf("agent%02d", i))
	}
	e := setupImage(t, "debian:stable-slim", map[string]string{"lanes": "{default: {slots: 10, max_timeout: 1m}}"}, names...)
	var jobs []string
	for j := range 10 {
		jobs = append(jobs, job(fmt.Sprintf("job%d", j), "every: 5s", "date +%s%3N; echo $RUN_ID >> /tmp/ran"))
	}
	for _, a := range names {
		e.write(a, jobs...)
	}
	time.Sleep(25 * time.Second)
	for _, a := range names {
		e.call("agent.pause", engine.Params{Agent: a}, nil)
	}
	time.Sleep(3 * time.Second)
	var late []int
	total, bad, busy := 0, 0, 0
	for _, a := range names {
		by := map[string][]int64{}
		for _, r := range e.runs(a, "", "") {
			if r.Status == "skipped" && r.Reason == "paused" { // still waiting when the test paused it
				by[r.Schedule] = append(by[r.Schedule], r.ScheduledFor)
				continue
			}
			total++
			if r.Reason == "overlap" { // the machine is too slow, but the slot was not lost
				busy++
				by[r.Schedule] = append(by[r.Schedule], r.ScheduledFor)
				continue
			}
			if r.Status != "success" {
				bad++
				t.Logf("%s %s %s %s", r.RunID, r.Status, r.Reason, r.Detail)
				continue
			}
			var began int64 // the clock inside the container, when the agent really runs
			fmt.Sscan(r.Output, &began)
			late = append(late, int(began-r.ScheduledFor))
			by[r.Schedule] = append(by[r.Schedule], r.ScheduledFor)
		}
		for s, x := range by {
			sort.Slice(x, func(i, j int) bool { return x[i] < x[j] })
			for i := 1; i < len(x); i++ {
				if x[i]-x[i-1] != 5000 {
					t.Errorf("%s/%s: gap of %dms", a, s, x[i]-x[i-1])
				}
			}
		}
		ran := strings.Fields(e.sh(a, "cat /tmp/ran"))
		if u := uniq(ran); u != len(ran) {
			t.Errorf("%s: %d duplicate runs", a, len(ran)-u)
		}
	}
	sort.Ints(late)
	t.Logf("runs=%d failed=%d overlap=%d start delay p50=%dms p99=%dms max=%dms", total, bad, busy, late[len(late)/2], late[len(late)*99/100], late[len(late)-1])
	allowed := total / 20
	var load float64
	if b, _ := os.ReadFile("/proc/loadavg"); len(b) > 0 {
		fmt.Sscan(string(b), &load)
	}
	if load > float64(runtime.NumCPU()) { // too busy to judge the speed
		allowed = total / 2
	}
	if bad > 0 || total < 700 || busy > allowed {
		t.Error("runs lost or failed")
	}
}

func uniq(x []string) int {
	m := map[string]bool{}
	for _, s := range x {
		m[s] = true
	}
	return len(m)
}

// Kill the scheduler again and again while work is running.
func TestCrashStorm(t *testing.T) {
	e := setup(t, nil, "alice", "bob")
	jobs := []string{job("fast", "every: 1s", "echo $RUN_ID >> /tmp/ran"), job("mid", "every: 3s", "echo $RUN_ID >> /tmp/ran; sleep 1", "lane: long"),
		job("guarded", "every: 2s", "echo $RUN_ID >> /tmp/ran", `guard: {command: ["true"]}`)}
	e.write("alice", jobs...)
	e.write("bob", jobs...)
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	for range 20 {
		time.Sleep(time.Duration(300+rng.Intn(1700)) * time.Millisecond)
		e.kill(syscall.SIGKILL)
		e.start()
	}
	for _, a := range e.agents {
		e.write(a)
	}
	e.until(15*time.Second, "all runs settled", func() bool {
		return e.open() == 0
	})
	for _, a := range e.agents {
		ran := strings.Fields(e.sh(a, "cat /tmp/ran"))
		if u := uniq(ran); u != len(ran) {
			t.Errorf("%s: %d runs executed twice", a, len(ran)-u)
		}
		did := map[string]bool{}
		for _, r := range ran {
			did[r] = true
		}
		n := map[string]int{}
		for _, r := range e.runs(a, "", "") {
			n[strings.TrimSuffix(r.Status+"/"+r.Reason, "/")]++
			if d := r.Ended - r.Created; d > 6000 {
				t.Logf("slow: %s %s/%s created=%d started=+%d ended=+%d %s", r.RunID, r.Status, r.Reason, r.Created, r.Started-r.Created, d, r.Detail)
			}
			if (r.Status == "success") != did[r.RunID] {
				t.Errorf("%s recorded as %s/%s but executed=%v", r.RunID, r.Status, r.Reason, did[r.RunID])
			}
		}
		t.Logf("%s: 20 crashes, executed=%d records=%v", a, len(ran), n)
	}
}

// A thousand edits, a third of them broken.
func TestEditStorm(t *testing.T) {
	e := setup(t, nil, "alice")
	last := ""
	for i := range 1000 {
		y := "version: 2\nschedules:\n" + job(fmt.Sprintf("job-%d", i), `cron: "0 3 * * *"`, "echo")
		if i%3 == 1 {
			y += "  - {id: BROKEN}\n"
		} else {
			last = y
		}
		if i%2 == 0 {
			os.WriteFile(e.file("alice"), []byte(y), 0o644)
		} else {
			os.WriteFile(e.file("alice")+".t", []byte(y), 0o644)
			os.Rename(e.file("alice")+".t", e.file("alice"))
		}
		time.Sleep(time.Duration(i%7) * 3 * time.Millisecond)
	}
	os.WriteFile(e.file("alice"), []byte(last), 0o644)
	e.until(5*time.Second, "last good edit applied", func() bool { return e.status("alice").Active == sha(last) })
	var h []struct{ YAML string }
	e.call("file.history", engine.Params{Agent: "alice"}, &h)
	for _, v := range h {
		if strings.Contains(v.YAML, "BROKEN") {
			t.Error("a broken version became active")
		}
	}
}

// The checker in the container and the scheduler must agree on every file.
func TestCheckerAgreesWithScheduler(t *testing.T) {
	e := setup(t, map[string]string{"min_interval": "5m", "max_schedules": "30"}, "alice")
	e.write("alice")
	fs, _ := filepath.Glob("../corpus/*.yaml")
	for _, f := range fs {
		want, _, _ := strings.Cut(strings.TrimSuffix(filepath.Base(f), ".yaml"), ".")
		b, _ := os.ReadFile(f)
		b = append(b, []byte("# "+filepath.Base(f)+"\n")...)
		os.WriteFile(e.file("alice"), b, 0o644)
		var c struct {
			Valid  bool
			Errors []struct{ Code string }
		}
		json.Unmarshal([]byte(e.sh("alice", "/schedule-bin/wakron-check /schedule/schedules.yaml")), &c)
		e.until(5*time.Second, "judged "+f, func() bool { return e.status("alice").File == sha(string(b)) })
		s := e.status("alice")
		a, z := "OK", "OK"
		if len(c.Errors) > 0 {
			a = c.Errors[0].Code
		}
		if len(s.Errors) > 0 {
			z = s.Errors[0].Code
		}
		if a != want || z != want || c.Valid != s.Applied {
			t.Errorf("%s: checker=%s scheduler=%s", filepath.Base(f), a, z)
		}
	}
	t.Logf("%d files judged the same", len(fs))
}
