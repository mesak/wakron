package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"wakron/internal/api"
	"wakron/internal/docker"
	"wakron/internal/engine"
	"wakron/internal/store"
)

const usage = `usage:
  wakron init                       set up an agent, step by step
  wakron serve                      run the scheduler
  wakron METHOD [key=value ...]     call a running scheduler

  WAKRON_DIR sets the data directory. Default: ./data if it holds a
  configuration, else ~/.local/share/wakron/data.
  Example: wakron run.now agent_id=alice schedule_id=daily-backup
           wakron file.put agent_id=alice expected_sha256=... content=@new.yaml
`

func main() {
	dir := os.Getenv("WAKRON_DIR")
	if dir == "" {
		dir = "data"
		if _, err := os.Stat(filepath.Join(dir, "config", "agents.yaml")); err != nil {
			dir = defaultDir()
		}
	}
	dir, _ = filepath.Abs(dir)
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Print(usage)
		os.Exit(2)
	}
	if os.Args[1] == "init" {
		if err := runInit(dir, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "\nwakron init:", err)
			os.Exit(1)
		}
		return
	}
	if os.Args[1] != "serve" {
		client(dir, os.Args[1], os.Args[2:])
		return
	}
	if err := serve(dir); err != nil {
		log.Fatal(err)
	}
}

// defaultDir is where install.sh and the packages keep the data of the service.
func defaultDir() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "wakron", "data")
}

func client(dir, method string, args []string) {
	m := map[string]any{}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok {
			fmt.Fprintf(os.Stderr, "expected key=value, got %q\n", a)
			os.Exit(2)
		}
		if strings.HasPrefix(v, "@") {
			b, err := os.ReadFile(v[1:])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			v = string(b)
		}
		m[k] = v
		if k == "limit" {
			m[k], _ = strconv.Atoi(v)
		}
		if (k == "payload" || k == "after") && json.Valid([]byte(v)) {
			m[k] = json.RawMessage(v)
		}
	}
	b, _ := json.Marshal(m)
	var p engine.Params
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	res, e, err := api.Call(filepath.Join(dir, "run", "wakron.sock"), method, p)
	if err != nil {
		fmt.Fprintln(os.Stderr, "scheduler is not reachable:", err)
		os.Exit(3)
	}
	var out bytes.Buffer
	if e != nil {
		b, _ := json.Marshal(e)
		json.Indent(&out, b, "", "  ")
		fmt.Fprintln(os.Stderr, out.String())
		os.Exit(1)
	}
	json.Indent(&out, res, "", "  ")
	fmt.Println(out.String())
}

func serve(dir string) error {
	for _, d := range []string{"state", "run", "agents"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
			return err
		}
	}
	lock, err := os.OpenFile(filepath.Join(dir, "state", "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close() // also keeps it from being garbage collected, which would drop the lock
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return fmt.Errorf("another scheduler already uses %s", dir)
	}
	load := func() (*engine.Config, error) {
		return engine.LoadConfig(filepath.Join(dir, "config", "agents.yaml"))
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(dir, "state", "wakron.sqlite"))
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ex := &engine.Docker{C: docker.New(dockerSocket()), Dir: dir}
	e, err := engine.New(ctx, db, ex, dir, cfg)
	if err != nil {
		return err
	}
	ex.Stall = e.StallAfter
	if err := e.Recover(); err != nil {
		return err
	}
	l, err := api.Listen(filepath.Join(dir, "run", "wakron.sock"))
	if err != nil {
		return err
	}
	go api.Serve(l, e, load)
	log.Printf("ready agents=%d", len(cfg.Agents))
	t := time.NewTicker(200 * time.Millisecond)
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			l.Close()
			e.Wait() // stops watching; the runs themselves continue
			log.Print("stopped")
			return nil
		case <-t.C:
			e.Tick()
			if n%10 == 0 {
				e.MarkStalled()
			}
		}
	}
}
