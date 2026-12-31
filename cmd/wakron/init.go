package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"

	"wakron/examples"
	"wakron/internal/api"
	"wakron/internal/docker"
	"wakron/internal/engine"
)

const initUsage = `usage: wakron init [options]

Sets up an agent: container, configuration, first schedule and a trial run.
It asks for what the options leave out. Run it again to add another agent, or
with the same name to continue a setup that was interrupted.

  --agent KIND   claude, codex, demo (no model) or custom (only prints settings)
  --name NAME    lowercase letters, digits and single dashes
  --at HH:MM     when to run every day
  --task TEXT    what the agent has to do
  --run          run the task once now, without asking
  --no-run       do not run it now
`

var (
	kinds    = []string{"claude", "codex", "demo", "custom"}
	initName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
)

type setup struct {
	dir, kind, name, at, task string // dir is WAKRON_DIR
	files                     string // Dockerfile, up.sh and what the agent keeps
	container                 string
	in                        *bufio.Reader
	tty                       bool
}

func runInit(dir string, args []string) error {
	s := &setup{dir: dir, in: bufio.NewReader(os.Stdin)}
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&s.kind, "agent", "", "")
	fs.StringVar(&s.name, "name", "", "")
	fs.StringVar(&s.at, "at", "", "")
	fs.StringVar(&s.task, "task", "", "")
	run, noRun := fs.Bool("run", false, ""), fs.Bool("no-run", false, "")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Print(initUsage)
		return nil
	} else if err != nil || fs.NArg() > 0 {
		return fmt.Errorf("unknown or incomplete option; see wakron init --help")
	}
	_, err := unix.IoctlGetTermios(0, unix.TCGETS)
	s.tty = err == nil
	if strings.ContainsAny(dir, "\",\n") {
		return fmt.Errorf("the data folder %s has a character that Docker mounts cannot use", dir)
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	bin = filepath.Dir(bin)
	for _, p := range []string{"wakron-exec", "wakron-check"} {
		if _, err := os.Stat(filepath.Join(bin, p)); err != nil {
			return fmt.Errorf("%s is missing next to wakron; install Wakron again", p)
		}
	}
	if err := s.ask(); err != nil {
		return err
	}
	if s.kind == "custom" {
		s.printCustom(bin)
		return nil
	}
	if err := checkDocker(); err != nil {
		return err
	}
	resumed, err := s.prepare(bin)
	if err != nil {
		return err
	}
	if resumed {
		fmt.Printf("Continuing the setup of %s.\n", s.name)
	}
	up := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", s.container)
	if out, err := up.Output(); err != nil || strings.TrimSpace(string(out)) != "true" {
		step("Building the image; the first time takes a few minutes")
		if err := s.script("build"); err != nil {
			return fmt.Errorf("the image was not built; correct the problem above and run wakron init again")
		}
	}
	step("Configuring the scheduler")
	if err := s.configure(); err != nil {
		return err
	}
	if err := s.scheduler(); err != nil {
		return err
	}
	if out, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", s.container).Output(); err != nil || strings.TrimSpace(string(out)) != "true" {
		step("Starting the container")
		if err := s.script("run"); err != nil {
			return fmt.Errorf("the container did not start")
		}
	}
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if _, err := docker.New(dockerSocket()).Container(ctx, s.container); err != nil {
		return fmt.Errorf("the scheduler does not see the container through %s (%v); set DOCKER_SOCKET for the scheduler if Docker listens elsewhere", dockerSocket(), err)
	}
	// The schedule comes last: it must not wake an agent that is not logged in.
	if ok, err := s.login(); err != nil || !ok {
		return err
	}
	if err := s.schedule(); err != nil {
		return err
	}
	if !*run && !*noRun && s.tty {
		a, err := s.line("Run the task once now?", "yes")
		if err != nil {
			return err
		}
		*run = strings.HasPrefix(strings.ToLower(a), "y")
	}
	if *run && !*noRun {
		if err := s.trial(); err != nil {
			return err
		}
	}
	return s.summary()
}

func step(s string) { fmt.Printf("\n==> %s\n", s) }

func dockerSocket() string {
	if s := os.Getenv("DOCKER_SOCKET"); s != "" {
		return s
	}
	return "/var/run/docker.sock"
}

// ---- questions --------------------------------------------------------------

func (s *setup) line(q, def string) (string, error) {
	if def != "" {
		q += " [" + def + "]"
	}
	fmt.Print(q + " ")
	l, err := s.in.ReadString('\n')
	if l = strings.TrimSpace(l); err != nil && l == "" {
		fmt.Println()
		return "", errors.New("stopped")
	}
	if l == "" {
		l = def
	}
	return l, nil
}

// want fills one value from its option or by asking until check accepts it.
func (s *setup) want(v *string, option, q, def string, check func(string) error) error {
	for asked := false; ; asked = true {
		if *v == "" || asked {
			if !s.tty {
				return fmt.Errorf("%s is needed when nobody can answer questions", option)
			}
			a, err := s.line(q, def)
			if err != nil {
				return err
			}
			*v = a
		}
		err := check(*v)
		if err == nil {
			return nil
		}
		if !s.tty {
			return fmt.Errorf("%s: %w", option, err)
		}
		fmt.Println(" ", err)
	}
}

func (s *setup) ask() error {
	if s.kind == "" && s.tty {
		fmt.Println("Which agent?\n  1) Claude Code\n  2) Codex\n  3) Demo: repeats its task, uses no model\n  4) My own container: only print the settings")
	}
	err := s.want(&s.kind, "--agent", "Number:", "1", func(v string) error {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= len(kinds) {
			s.kind = kinds[n-1]
			return nil
		}
		for _, k := range kinds {
			if k == v {
				return nil
			}
		}
		return errors.New("choose claude, codex, demo or custom")
	})
	if err != nil {
		return err
	}
	if err := s.want(&s.name, "--name", "Name for this agent:", s.kind, func(v string) error {
		if len(v) < 2 || len(v) > 40 || !initName.MatchString(v) {
			return errors.New("use 2 to 40 lowercase letters, digits and single dashes")
		}
		return nil
	}); err != nil {
		return err
	}
	s.files, s.container = filepath.Join(s.dir, "setup", s.name), "wakron-"+s.name
	if s.kind == "custom" || s.hasSchedule() {
		return nil
	}
	if err := s.want(&s.at, "--at", "When every day (HH:MM)?", "08:00", func(v string) error {
		if _, err := time.Parse("15:04", v); err != nil {
			return errors.New("use 24-hour time such as 08:00")
		}
		return nil
	}); err != nil {
		return err
	}
	return s.want(&s.task, "--task", "What should it do?", "", func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("describe the task")
		}
		return nil
	})
}

func (s *setup) hasSchedule() bool {
	_, err := os.Lstat(filepath.Join(s.dir, "agents", s.name, "schedule", "schedules.yaml"))
	return err == nil
}

// ---- files ------------------------------------------------------------------

func checkDocker() error {
	out, err := exec.Command("docker", "version", "--format", "{{.Server.APIVersion}}").CombinedOutput()
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("Docker is not installed; see https://docs.docker.com/engine/install/")
	}
	if err != nil {
		return fmt.Errorf("Docker cannot be used by this user:\n%s", strings.TrimSpace(string(out)))
	}
	var major, minor int
	if fmt.Sscanf(string(out), "%d.%d", &major, &minor); major < 1 || major == 1 && minor < 44 {
		return errors.New("Wakron needs Docker Engine 25 or later")
	}
	return nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// mounts are the folders every agent container needs.
func (s *setup) mounts(bin string) [][3]string {
	a := filepath.Join(s.dir, "agents", s.name)
	return [][3]string{{filepath.Join(a, "schedule"), "/schedule", ""}, {filepath.Join(a, "runs"), "/schedule-run", ""},
		{filepath.Join(a, "status"), "/schedule-status", ",readonly"}, {bin, "/schedule-bin", ",readonly"}}
}

// prepare writes the files of a new agent, or finds those of an earlier attempt.
func (s *setup) prepare(bin string) (resumed bool, err error) {
	up := filepath.Join(s.files, "up.sh")
	mark := "# wakron init: " + s.kind + "\n"
	if b, err := os.ReadFile(up); err == nil {
		if !strings.Contains(string(b), mark) {
			return false, fmt.Errorf("%s is already set up as another kind of agent; choose another name", s.name)
		}
		return true, nil
	}
	if exec.Command("docker", "container", "inspect", s.container).Run() == nil {
		return false, fmt.Errorf("a container named %s already exists; choose another name", s.container)
	}
	if c, err := engine.LoadConfig(s.config()); err == nil {
		for _, a := range c.Agents {
			if a.ID == s.name {
				return false, fmt.Errorf("agent %s is already in %s; choose another name", s.name, s.config())
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("%s: %w", s.config(), err)
	}
	for _, d := range []string{"login", "workspace"} {
		if err := os.MkdirAll(filepath.Join(s.files, d), 0o700); err != nil {
			return false, err
		}
	}
	put := func(name string, b []byte, mode os.FileMode) {
		if err == nil {
			err = os.WriteFile(filepath.Join(s.files, name), b, mode)
		}
	}
	for _, n := range []string{"Dockerfile", "agent-run"} {
		b, e := examples.FS.ReadFile(s.kind + "-agent/" + n)
		if e != nil {
			return false, e
		}
		put(n, b, 0o755)
	}
	rules, _ := examples.FS.ReadFile("claude-agent/CLAUDE.md")
	env := "# Read when the container is created; run ./up.sh after a change.\n"
	switch s.kind {
	case "claude":
		put("workspace/CLAUDE.md", rules, 0o644)
		env += "# Model, and most US dollars for one run\nAGENT_MODEL=haiku\nAGENT_MAX_USD=0.50\n"
	case "codex":
		put("workspace/AGENTS.md", rules, 0o644)
		env += "# Leave the model out to use the default of Codex\n#AGENT_MODEL=\n"
	}
	put("agent.env", []byte(env), 0o600)
	put(".dockerignore", []byte("*\n!agent-run\n"), 0o644) // above all, not the login
	uid := strconv.Itoa(os.Getuid())
	var m strings.Builder
	for _, x := range append(s.mounts(bin), [3]string{filepath.Join(s.files, "login"), "/home/agent/login", ""}, [3]string{filepath.Join(s.files, "workspace"), "/workspace", ""}) {
		fmt.Fprintf(&m, "  --mount %s \\\n", quote("type=bind,src="+x[0]+",dst="+x[1]+x[2]))
	}
	put("up.sh", []byte(`#!/bin/sh
# Build the image and create the container again. Run it after you change a file here.
# "./up.sh update" also fetches the newest version of the agent.
# It stops when something is at work in the container; "--force" as last word ends that.
`+mark+`set -e
cd "$(dirname "$0")"
force=; case "${1:-} ${2:-}" in *--force*) force=1 ;; esac
[ "${1:-}" != --force ] || shift
idle() {
  [ -z "$force" ] || return 0
  n=$(docker inspect -f '{{len .ExecIDs}}' `+s.container+` 2>/dev/null) || n=$(docker ps -aq --filter 'name=^/`+s.container+`$') || exit 1
  case $n in ''|0) return 0 ;; esac
  echo "A run or a person is at work in `+s.container+`. Try again later, or add --force to end it." >&2
  exit 1
}
[ "${1:-}" = build ] || idle
case ${1:-build} in build) o= ;; update) o="--pull --no-cache" ;; *) o=skip ;; esac
[ "$o" = skip ] || docker build $o -t `+s.container+` --build-arg AGENT_UID=`+uid+` .
[ "${1:-}" != build ] || exit 0
if [ -z "$force" ]; then # frozen, nothing new can start between the check and the end
  trap 'docker unpause `+s.container+` >/dev/null 2>&1 || :' EXIT; trap 'exit 1' HUP INT TERM
  docker pause `+s.container+` >/dev/null 2>&1 || :
  idle
fi
! docker container inspect `+s.container+` >/dev/null 2>&1 || docker rm -f `+s.container+` >/dev/null
trap - EXIT HUP INT TERM
docker run -d --init --restart unless-stopped --name `+s.container+` --user `+uid+` --env-file agent.env \
`+m.String()+`  `+s.container+` >/dev/null
`), 0o755)
	return false, err
}

func (s *setup) script(part string) error {
	c := exec.Command(filepath.Join(s.files, "up.sh"), part)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}

func (s *setup) config() string { return filepath.Join(s.dir, "config", "agents.yaml") }

func (s *setup) entry() string {
	return fmt.Sprintf(`id: %s
container: %s
user: "%d"
workdir: /workspace
command: [/usr/local/bin/agent-run]
timezone: %s
limits:
  max_runs_per_day: 12
  default_timeout: 10m
`, s.name, s.container, os.Getuid(), hostZone())
}

// configure adds the agent to agents.yaml and leaves the rest as it is.
func (s *setup) configure() error {
	p := s.config()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	old, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		old, err = nil, nil
	} else if err != nil {
		return err
	}
	if c, err := engine.LoadConfig(p); err == nil {
		for _, a := range c.Agents {
			if a.ID == s.name {
				return nil
			}
		}
	}
	text := old
	if len(bytes.TrimSpace(text)) == 0 {
		text = []byte("version: 2\nagents: []\n")
	}
	var doc, add yaml.Node
	if err := yaml.Unmarshal(text, &doc); err != nil {
		return err
	}
	yaml.Unmarshal([]byte(s.entry()), &add)
	list := (*yaml.Node)(nil)
	if len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		top := doc.Content[0]
		for i := 0; i+1 < len(top.Content); i += 2 {
			if top.Content[i].Value == "agents" {
				list = top.Content[i+1]
			}
		}
		if list == nil {
			list = &yaml.Node{}
			top.Content = append(top.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "agents"}, list)
		}
	}
	if list == nil {
		return fmt.Errorf("%s is not in the expected form", p)
	}
	if list.Kind != yaml.SequenceNode {
		*list = yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	}
	list.Style = 0
	list.Content = append(list.Content, add.Content[0])
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	tmp := p + ".new"
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, out.Bytes(), 0o644); err != nil {
		return err
	}
	if _, err := engine.LoadConfig(tmp); err != nil {
		return fmt.Errorf("%s was not changed: %w", p, err)
	}
	if old != nil {
		if err := os.WriteFile(p+".bak", old, 0o644); err != nil {
			return err
		}
	}
	return os.Rename(tmp, p)
}

func hostZone() string {
	link, _ := os.Readlink("/etc/localtime")
	_, link, _ = strings.Cut(link, "zoneinfo/")
	b, _ := os.ReadFile("/etc/timezone")
	for _, z := range []string{os.Getenv("TZ"), link, strings.TrimSpace(string(b))} {
		if z == "" || z == "Local" {
			continue
		}
		if _, err := time.LoadLocation(z); err == nil {
			return z
		}
	}
	return "UTC"
}

// ---- scheduler --------------------------------------------------------------

func (s *setup) call(method string, p engine.Params, out any) error {
	b, e, err := api.Call(filepath.Join(s.dir, "run", "wakron.sock"), method, p)
	if err != nil {
		return err
	}
	if e != nil {
		x, _ := json.Marshal(e)
		return fmt.Errorf("%s: %s", method, x)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (s *setup) reachable() bool { return s.call("agents.list", engine.Params{}, nil) == nil }

func quiet(name string, args ...string) bool { return exec.Command(name, args...).Run() == nil }

// scheduler makes the running scheduler read the configuration, or starts one.
func (s *setup) scheduler() error {
	if s.reachable() {
		return s.call("config.reload", engine.Params{}, nil)
	}
	exe, _ := os.Executable()
	hint := filepath.Join(s.dir, "wakron.log")
	if s.dir == defaultDir() && quiet("systemctl", "--user", "show-environment") {
		if !quiet("systemctl", "--user", "cat", "wakron.service") {
			base, err := os.UserConfigDir()
			if err != nil {
				return err
			}
			unit := filepath.Join(base, "systemd", "user", "wakron.service")
			if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(unit, []byte(fmt.Sprintf(`[Unit]
Description=Wakron agent scheduler
StartLimitIntervalSec=0

[Service]
Environment="WAKRON_DIR=%s"
ExecStart="%s" serve
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
`, s.dir, exe)), 0o644); err != nil {
				return err
			}
			quiet("systemctl", "--user", "daemon-reload")
		}
		if out, err := exec.Command("systemctl", "--user", "enable", "--now", "wakron").CombinedOutput(); err != nil {
			return fmt.Errorf("the service did not start: %s", out)
		}
		hint = "journalctl --user -u wakron"
		if out, _ := exec.Command("loginctl", "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value").Output(); strings.TrimSpace(string(out)) != "yes" {
			fmt.Println("The scheduler stops when you log out. To keep it running: loginctl enable-linger")
		}
	} else {
		f, err := os.OpenFile(hint, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		c := exec.Command(exe, "serve")
		c.Env = append(os.Environ(), "WAKRON_DIR="+s.dir)
		c.Stdout, c.Stderr = f, f
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := c.Start(); err != nil {
			return err
		}
		fmt.Printf("The scheduler runs in the background until the next reboot. To start it again:\n  WAKRON_DIR=%s wakron serve\n", quote(s.dir))
	}
	for range 50 {
		if s.reachable() {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("the scheduler does not answer for %s; see %s", s.dir, hint)
}

func (s *setup) schedule() error {
	if s.hasSchedule() {
		return nil
	}
	t, _ := time.Parse("15:04", s.at)
	task, _ := json.Marshal(s.task) // also valid as YAML
	return s.call("file.put", engine.Params{Agent: s.name, Content: fmt.Sprintf(`version: 2
schedules:
  - id: daily
    name: Daily job
    schedule: {cron: "%d %d * * *", catchup: latest, catchup_window: 6h}
    prompt: %s
`, t.Minute(), t.Hour(), task)}, nil)
}

// ---- login and trial --------------------------------------------------------

func (s *setup) login() (bool, error) {
	var check, in []string
	switch s.kind {
	case "claude":
		check, in = []string{"claude", "auth", "status"}, []string{"claude", "auth", "login"}
	case "codex":
		check, in = []string{"codex", "login", "status"}, []string{"codex", "login", "--device-auth"}
	default:
		return true, nil
	}
	ok := func() bool { return quiet("docker", append([]string{"exec", s.container}, check...)...) }
	if ok() {
		return true, nil
	}
	cmd := append([]string{"exec", "-it", s.container}, in...)
	answers := ""
	if !s.hasSchedule() { // nothing keeps these yet
		answers = " --at " + s.at + " --task " + quote(s.task)
	}
	again := fmt.Sprintf("  docker %s\nThen continue with:\n  %swakron init --agent %s --name %s%s\n", strings.Join(cmd, " "), s.env(), s.kind, s.name, answers)
	if !s.tty {
		fmt.Printf("\nThe agent still has to log in; until then it has no schedule. Run this in a terminal:\n%s", again)
		return false, nil
	}
	step("Log in; this login belongs to this agent only")
	c := exec.Command("docker", cmd...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.Run()
	if !ok() {
		return false, fmt.Errorf("the agent is not logged in yet. To try again:\n%s", again)
	}
	return true, nil
}

func (s *setup) first() (engine.SchedView, error) {
	var l struct {
		Schedules []engine.SchedView `json:"schedules"`
	}
	if err := s.call("schedules.list", engine.Params{Agent: s.name}, &l); err != nil {
		return engine.SchedView{}, err
	}
	if len(l.Schedules) == 0 {
		return engine.SchedView{}, fmt.Errorf("agent %s has no schedule", s.name)
	}
	return l.Schedules[0], nil
}

func (s *setup) trial() error {
	v, err := s.first()
	if err != nil {
		return err
	}
	step("Running " + v.ID + " once")
	var id struct {
		RunID string `json:"run_id"`
	}
	if err := s.call("run.now", engine.Params{Agent: s.name, Schedule: v.ID}, &id); err != nil {
		return err
	}
	var r struct{ Status, Reason, Output, Detail string }
	for {
		time.Sleep(300 * time.Millisecond)
		if err := s.call("runs.get", engine.Params{Agent: s.name, RunID: id.RunID}, &r); err != nil {
			return err
		}
		if r.Status != "queued" && r.Status != "running" {
			break
		}
	}
	if r.Output = strings.TrimSpace(r.Output); r.Output != "" {
		fmt.Println(r.Output)
	}
	if r.Status != "success" {
		return fmt.Errorf("the run ended as %s %s\n%s\nThe schedule stays active; to stop it: %swakron agent.pause agent_id=%s", r.Status, r.Reason, r.Detail, s.env(), s.name)
	}
	fmt.Println("\nIt works.")
	return nil
}

func (s *setup) summary() error {
	v, err := s.first()
	if err != nil {
		return err
	}
	next := "none (" + v.State + ")"
	if v.NextRun != nil {
		next = *v.NextRun
	}
	env := s.env()
	fmt.Printf(`
Ready. Next run of %s: %s

  Schedule   %s
  Limits     %s
  Container  %s
  Results    %swakron runs.list agent_id=%s
  Run now    %swakron run.now agent_id=%s schedule_id=%s
`, v.ID, next, filepath.Join(s.dir, "agents", s.name, "schedule", "schedules.yaml"), s.config(), s.files, env, s.name, env, s.name, v.ID)
	return nil
}

// env goes in front of commands when the data is not where wakron looks by itself.
func (s *setup) env() string {
	if s.dir == defaultDir() {
		return ""
	}
	return "WAKRON_DIR=" + quote(s.dir) + " "
}

func (s *setup) printCustom(bin string) {
	fmt.Printf("\nNothing was changed. Docker cannot add folders to an existing container, so create it again with:\n\n")
	for _, m := range s.mounts(bin) {
		fmt.Printf("  --mount %s\n", quote("type=bind,src="+m[0]+",dst="+m[1]+m[2]))
	}
	e := strings.ReplaceAll(s.entry(), "container: "+s.container, "container: YOUR-CONTAINER")
	e = strings.ReplaceAll(e, "[/usr/local/bin/agent-run]", "[your-command]  # task on stdin, report on stdout")
	fmt.Printf("\nBefore you create it, add this under agents: in %s and start or reload the\nscheduler, which makes the folders:\n\n  - %s\n", s.config(), strings.ReplaceAll(strings.TrimSpace(e), "\n", "\n    "))
	fmt.Println("\nThe exit code of the command tells the outcome: 0 done, 10 nothing to do, 20 a person is needed.")
}
