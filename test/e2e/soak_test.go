//go:build e2e

package e2e

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"wakebell/internal/engine"
)

// A quiet run is flagged but not killed; a frozen container is waited for.
func TestStalledAndFrozenContainer(t *testing.T) {
	e := setup(t, map[string]string{"stall_after": "2s"}, "alice", "bob")
	e.write("alice", job("quiet", in(now), "sleep 7; echo finally"))
	e.until(8*time.Second, "flagged as stalled", func() bool {
		b, _ := os.ReadFile(filepath.Join(e.dir, "agents", "alice", "status", "status.json"))
		return strings.Contains(string(b), `"stalled": true`)
	})
	e.write("bob", job("frozen", in(now), "sleep 4; echo thawed", "timeout: 1m"))
	e.until(5*time.Second, "running", func() bool { return len(e.runs("bob", "frozen", "running")) == 1 })
	time.Sleep(time.Second)
	exec.Command("docker", "pause", e.ctr("bob")).Run()
	time.Sleep(6 * time.Second)
	if len(e.runs("bob", "frozen", "running")) != 1 {
		t.Error("a frozen container is not a finished run")
	}
	exec.Command("docker", "unpause", e.ctr("bob")).Run()
	e.until(10*time.Second, "finished after thaw", func() bool { return len(e.runs("bob", "frozen", "success")) == 1 })
	e.until(5*time.Second, "quiet run finished normally", func() bool { return len(e.runs("alice", "quiet", "success")) == 1 })
}

func stat(pid int) (rssMB, fds, threads int) {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmRSS:") {
			fmt.Sscanf(l[6:], "%d", &rssMB)
			rssMB /= 1024
		}
		if strings.HasPrefix(l, "Threads:") {
			fmt.Sscanf(l[8:], "%d", &threads)
		}
	}
	d, _ := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	return rssMB, len(d), threads
}

// Mixed work with random trouble for SOAK=<duration>. Off by default.
func TestSoak(t *testing.T) {
	d, err := time.ParseDuration(os.Getenv("SOAK"))
	if err != nil {
		t.Skip("set SOAK=10m to run")
	}
	e := setup(t, map[string]string{"stall_after": "30s"}, "alice", "bob", "carol", "dave")
	mix := func(rev int) []string {
		return []string{
			job("patrol", "every: 5s", "echo $RUN_ID >> /tmp/ran", `guard: {command: ["sh", "-c", "[ $(($(date +%s) / 5 % 4)) = 0 ] || exit 10"]}`),
			job("short", "every: 3s", fmt.Sprintf("echo $RUN_ID >> /tmp/ran; : rev %d", rev)),
			job("long", "every: 1m", "echo $RUN_ID >> /tmp/ran; for i in $(seq 1 45); do echo step $i; sleep 1; done; echo END", "lane: long", "timeout: 5m"),
			job("hang", "every: 20s", "echo $RUN_ID >> /tmp/ran; trap '' TERM; sleep 9999 & while :; do sleep 1; done", "timeout: 2s", "lane: long"),
			job("mail", "on: mail, debounce: 1s", "echo $RUN_ID >> /tmp/ran; cat $INPUT >> /tmp/got"),
		}
	}
	for _, a := range e.agents {
		e.write(a, mix(0)...)
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	sent, crashes, restarts, edits := map[string]int{}, 0, 0, 0
	begin, note := time.Now(), time.Now()
	for time.Since(begin) < d {
		time.Sleep(time.Duration(500+rng.Intn(2500)) * time.Millisecond)
		a := e.agents[rng.Intn(len(e.agents))]
		switch x := rng.Intn(100); {
		case x < 5:
			e.kill([]syscall.Signal{syscall.SIGKILL, syscall.SIGTERM}[rng.Intn(2)])
			time.Sleep(time.Duration(rng.Intn(3000)) * time.Millisecond)
			e.start()
			crashes++
		case x < 7:
			exec.Command("docker", "restart", "-t", "0", e.ctr("dave")).Run()
			restarts++
		case x < 25:
			edits++
			e.write(a, mix(edits)...)
		default:
			if a != "dave" { // dave's container restarts, so its deliveries may be cut short
				if c := e.call("event.emit", engine.Params{Agent: a, Event: "mail", EventID: fmt.Sprint(time.Now().UnixNano()), Payload: []byte(`"MAIL."`)}, nil); c != "" {
					t.Error(c)
				}
				sent[a]++
			}
		}
		if time.Since(note) > d/10 {
			note = time.Now()
			m, f, th := stat(e.cmd.Process.Pid)
			t.Logf("%s memory=%dMB files=%d threads=%d", time.Since(begin).Round(time.Second), m, f, th)
		}
	}
	for _, a := range e.agents {
		e.until(15*time.Second, "events delivered to "+a, func() bool { return strings.Count(e.sh(a, "cat /tmp/got"), "MAIL.") >= sent[a] })
		e.write(a)
	}
	e.until(70*time.Second, "all settled", func() bool { return e.open() == 0 })
	t.Logf("scheduler crashes=%d container restarts=%d edits=%d", crashes, restarts, edits)
	for _, a := range e.agents {
		ran := strings.Fields(e.sh(a, "cat /tmp/ran"))
		if uniq(ran) != len(ran) {
			t.Errorf("%s: %d runs executed twice", a, len(ran)-uniq(ran))
		}
		if n := strings.Count(e.sh(a, "cat /tmp/got"), "MAIL."); a != "dave" && n != sent[a] {
			t.Errorf("%s: %d events sent, %d delivered", a, sent[a], n)
		}
		if l := e.left(a, "sleep"); strings.Count(l, "sleep") > 1 { // the container's own `sleep infinity`
			t.Errorf("%s: left behind %q", a, l)
		}
		if ds, _ := os.ReadDir(filepath.Join(e.dir, "agents", a, "runs")); len(ds) > 0 {
			t.Errorf("%s: %d run directories not cleaned", a, len(ds))
		}
		n := map[string]int{}
		for _, r := range e.runs(a, "", "") {
			n[r.Status]++
			if r.Schedule == "long" && r.Status == "success" && strings.Count(r.Output, "step ") != 45 {
				t.Errorf("%s: output cut", r.RunID)
			}
		}
		t.Logf("%s: executed=%d events=%d last-1000-records=%v", a, len(ran), sent[a], n)
	}
}
