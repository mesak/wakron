// wakron-check runs inside the agent container before a file is saved.
// Exit codes: 0 valid, 1 invalid, 2 could not check.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
	_ "time/tzdata"

	"wakron/internal/spec"
)

func main() {
	status := "/schedule-status"
	if v := os.Getenv("SCHEDULE_STATUS_DIR"); v != "" {
		status = v
	}
	if len(os.Args) != 2 {
		fail("usage: wakron-check FILE")
	}
	// The scheduler reads regular files only, up to the same size.
	if st, err := os.Lstat(os.Args[1]); err != nil {
		fail(err.Error())
	} else if !st.Mode().IsRegular() {
		fail("not a regular file")
	} else if st.Size() > spec.MaxFileBytes {
		fail(fmt.Sprintf("file exceeds %d bytes", spec.MaxFileBytes))
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		fail(err.Error())
	}
	var lim spec.Limits
	b, err := os.ReadFile(filepath.Join(status, "limits.json"))
	if err != nil {
		fail("cannot read limits.json: " + err.Error())
	}
	if err := json.Unmarshal(b, &lim); err != nil {
		fail("limits.json: " + err.Error())
	}
	var active *spec.File
	if b, err := os.ReadFile(filepath.Join(status, "active.yaml")); err == nil {
		active, _ = spec.ParseStored(b, lim)
	}
	now := time.Now()
	f, issues := spec.Parse(data, lim, active, now)
	out := map[string]any{"valid": len(issues) == 0, "sha256": spec.SHA(data)}
	if len(issues) > 0 {
		out["errors"] = issues
	} else {
		next := map[string][]string{}
		for _, s := range f.Schedules {
			t := now
			if s.On != "" || !s.Enabled {
				continue
			}
			if !s.At.IsZero() {
				t = now.Add(-spec.AtGrace) // just passed still runs
			}
			loc, _ := time.LoadLocation(s.Timezone)
			for i := 0; i < 3; i++ {
				if t = s.Next(t, now); t.IsZero() {
					break
				}
				next[s.ID] = append(next[s.ID], t.In(loc).Format(time.RFC3339))
			}
		}
		out["diff"], out["next_runs"] = spec.Compare(active, f), next
	}
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	e.Encode(out)
	if len(issues) > 0 {
		os.Exit(1)
	}
}

func fail(m string) { fmt.Fprintln(os.Stderr, m); os.Exit(2) }
